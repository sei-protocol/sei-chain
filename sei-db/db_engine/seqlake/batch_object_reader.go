package seqlake

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
)

// batchObjectReader reads the values of one batch object in key order, from a starting key. A read of the object that
// fails partway resumes with a new read from the start of the frame it was in. Not goroutine safe.
type batchObjectReader struct {
	// Opens the object.
	reader *bucketReader

	// Decompresses the object's frames.
	codec *frameCodec

	// The store's configuration.
	config DataLakeConfig

	// The batch the object holds.
	batch batchRange

	// The next key Next() returns.
	nextKey uint64

	// The open read of the object, positioned at frameOffset, or nil when none is open.
	object io.ReadCloser

	// The size of the whole object.
	objectSize uint64

	// The compression of the object's frames.
	compression CompressionSchema

	// The offset in the object of the next frame to read.
	frameOffset uint64

	// The key of the first value of the next frame to read.
	frameKey uint64

	// The values of the frame read last, the first of them at valuesKey.
	values [][]byte

	// The key of values[0].
	valuesKey uint64
}

// Opens a reader of the object holding the provided batch whose first value is the one at startKey, which must lie in
// the batch. Returns false if the object does not exist.
func openBatchObjectReader(
	ctx context.Context,
	reader *bucketReader,
	codec *frameCodec,
	config DataLakeConfig,
	batch batchRange,
	startKey uint64,
) (*batchObjectReader, bool, error) {
	r := &batchObjectReader{
		reader:      reader,
		codec:       codec,
		config:      config,
		batch:       batch,
		nextKey:     startKey,
		frameOffset: batchObjectHeaderSize,
		frameKey:    batch.First,
	}
	for retries := 0; ; retries++ {
		found, resumable, err := r.readHeader(ctx)
		if err == nil {
			return r, found, nil
		}
		_ = r.Close()
		if !resumable || !r.mayResume(ctx, err, retries) {
			return nil, false, fmt.Errorf("open batch %s: %w", batch.ObjectName(), err)
		}
	}
}

// readHeader opens a read of the object at its start and reads its header, leaving the read at the first frame.
func (r *batchObjectReader) readHeader(ctx context.Context) (
	// False if the object does not exist.
	found bool,
	// True if a failed read may succeed when attempted again.
	resumable bool,
	err error,
) {
	object, size, found, err := r.reader.OpenBatch(ctx, r.batch, 0)
	if err != nil || !found {
		return false, false, err
	}
	r.object = object
	r.objectSize = size
	header := make([]byte, batchObjectHeaderSize)
	if _, err := io.ReadFull(object, header); err != nil {
		return false, size >= batchObjectHeaderSize, fmt.Errorf("read the header: %w", err)
	}
	r.compression, err = parseBatchObjectHeader(header)
	if err != nil {
		return false, false, err
	}
	return true, false, nil
}

// Batch returns the batch the object holds.
func (r *batchObjectReader) Batch() batchRange {
	return r.batch
}

// NextKey returns the key of the value Next() returns next.
func (r *batchObjectReader) NextKey() uint64 {
	return r.nextKey
}

// Next returns the next value, and false once every value of the batch from the starting key has been returned.
func (r *batchObjectReader) Next(ctx context.Context) (
	key uint64,
	value []byte,
	ok bool,
	err error,
) {
	if r.nextKey > r.batch.Last {
		return 0, nil, false, nil
	}
	for r.nextKey >= r.valuesKey+uint64(len(r.values)) {
		if err := r.readFrame(ctx); err != nil {
			return 0, nil, false, fmt.Errorf("read batch %s: %w", r.batch.ObjectName(), err)
		}
	}
	key = r.nextKey
	value = r.values[key-r.valuesKey]
	r.nextKey++
	return key, value, true, nil
}

// Close closes the read of the object, if one is open.
func (r *batchObjectReader) Close() error {
	if r.object == nil {
		return nil
	}
	err := r.object.Close()
	r.object = nil
	if err != nil {
		return fmt.Errorf("close batch %s: %w", r.batch.ObjectName(), err)
	}
	return nil
}

// readFrame reads and decompresses the next frame, retrying a read that fails partway from the frame's start.
func (r *batchObjectReader) readFrame(ctx context.Context) error {
	if r.frameKey > r.batch.Last {
		return fmt.Errorf("the object holds more values than its %d keys", r.batch.Len())
	}
	if r.frameOffset >= r.objectSize {
		return fmt.Errorf("the object holds values only up to key %d, below its last key %d",
			r.frameKey-1, r.batch.Last)
	}
	for retries := 0; ; retries++ {
		stored, resumable, err := r.readStoredFrame(ctx)
		if err == nil {
			return r.decodeFrame(stored)
		}
		_ = r.Close()
		if !resumable || !r.mayResume(ctx, err, retries) {
			return err
		}
	}
}

// readStoredFrame reads the next frame's stored bytes, opening a read of the object at the frame if none is open.
func (r *batchObjectReader) readStoredFrame(ctx context.Context) (
	stored []byte,
	// True if the read may succeed when attempted again, false if the object is corrupt.
	resumable bool,
	err error,
) {
	if r.objectSize-r.frameOffset < frameLengthSize {
		return nil, false, fmt.Errorf("the object ends inside the length of the frame at offset %d",
			r.frameOffset)
	}
	if r.object == nil {
		object, size, found, err := r.reader.OpenBatch(ctx, r.batch, r.frameOffset)
		if err != nil {
			return nil, false, fmt.Errorf("reopen at offset %d: %w", r.frameOffset, err)
		}
		if !found {
			return nil, false, errors.New("the object disappeared while it was read")
		}
		if size != r.objectSize {
			_ = object.Close()
			return nil, false, fmt.Errorf("the object's size changed from %d to %d while it was read",
				r.objectSize, size)
		}
		r.object = object
	}
	lengthBytes := make([]byte, frameLengthSize)
	if _, err := io.ReadFull(r.object, lengthBytes); err != nil {
		return nil, true, fmt.Errorf("read the length of the frame at offset %d: %w", r.frameOffset, err)
	}
	length := binary.BigEndian.Uint64(lengthBytes)
	if limit := r.codec.MaxStoredFrameSize(); limit != 0 && length > limit {
		return nil, false, fmt.Errorf("the frame at offset %d is %d bytes, larger than the limit of %d",
			r.frameOffset, length, limit)
	}
	if length > r.objectSize-r.frameOffset-frameLengthSize {
		return nil, false, fmt.Errorf("the frame at offset %d is %d bytes, past the object's end",
			r.frameOffset, length)
	}
	stored = make([]byte, length)
	if _, err := io.ReadFull(r.object, stored); err != nil {
		return nil, true, fmt.Errorf("read the frame at offset %d: %w", r.frameOffset, err)
	}
	return stored, false, nil
}

// decodeFrame decompresses a frame read whole and moves past it.
func (r *batchObjectReader) decodeFrame(stored []byte) error {
	values, err := r.codec.Decompress(r.compression, stored)
	if err != nil {
		return fmt.Errorf("decode the frame at offset %d: %w", r.frameOffset, err)
	}
	if uint64(len(values)) > r.batch.End()-r.frameKey {
		return fmt.Errorf("the frame at offset %d holds %d values, past the batch's last key %d",
			r.frameOffset, len(values), r.batch.Last)
	}
	r.values = values
	r.valuesKey = r.frameKey
	r.frameKey += uint64(len(values))
	r.frameOffset += frameLengthSize + uint64(len(stored))
	if r.frameKey > r.batch.Last && r.frameOffset != r.objectSize {
		return fmt.Errorf("the object holds %d bytes past its last value", r.objectSize-r.frameOffset)
	}
	return nil
}

// mayResume reports whether a frame read that failed partway with err may be attempted again, sleeping the backoff
// first if so.
func (r *batchObjectReader) mayResume(ctx context.Context, err error, retries int) bool {
	if ctx.Err() != nil || !r.config.mayRetry(retries) {
		return false
	}
	logger.Warn("resuming a failed read of a batch object",
		"batch", r.batch.ObjectName(), "offset", r.frameOffset, "retry", retries+1, "err", err)
	return sleepBackoff(ctx, r.config)
}
