package seqlake

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"

	"github.com/klauspost/compress/zstd"
	"github.com/sei-protocol/sei-chain/sei-db/db_engine/seqlake/lakecommon"
)

// batchObjectReader reads the values of one batch object in key order, from a starting key. A read of the object that
// fails partway resumes with a new read from the start of the record it was in. Not goroutine safe.
type batchObjectReader struct {
	// Opens the object.
	reader *bucketReader

	// Decompresses the object's zstd values.
	decoder *zstd.Decoder

	// The store's configuration.
	config DataLakeConfig

	// The batch the object holds.
	batch batchRange

	// The key of the next value Next() or NextStored() returns.
	nextKey uint64

	// The open read of the object, positioned at recordOffset, or nil when none is open.
	object io.ReadCloser

	// The size of the whole object.
	objectSize uint64

	// The object's header.
	header batchObjectHeader

	// The offset in the object of the record of nextKey.
	recordOffset uint64
}

// recordLocation is where a batch object holds the record of one key.
type recordLocation struct {
	// The object's header.
	header batchObjectHeader

	// The size of the whole object.
	objectSize uint64

	// The offset in the object of the record's first byte.
	start uint64

	// The offset in the object one past the record's last byte.
	end uint64
}

// Opens a reader of the object holding the provided batch whose first value is the one at startKey, which must lie in
// the batch. Returns false if the object does not exist.
func openBatchObjectReader(
	ctx context.Context,
	reader *bucketReader,
	decoder *zstd.Decoder,
	config DataLakeConfig,
	batch batchRange,
	startKey uint64,
) (*batchObjectReader, bool, error) {
	r := &batchObjectReader{
		reader:       reader,
		decoder:      decoder,
		config:       config,
		batch:        batch,
		nextKey:      startKey,
		recordOffset: batchObjectHeaderSize,
	}
	for retries := 0; ; retries++ {
		found, resumable, err := r.open(ctx)
		if err == nil {
			return r, found, nil
		}
		_ = r.Close()
		if !resumable || !r.mayResume(ctx, err, retries) {
			return nil, false, fmt.Errorf("open batch %s: %w", batch.ObjectName(), err)
		}
	}
}

// open reads what the reader needs before the record of nextKey. From the batch's first key, it opens a read of the
// object at its start and reads its header. From a later key, it finds the key's record through the object's index,
// leaving the read of the record to the first record read.
func (r *batchObjectReader) open(ctx context.Context) (
	// False if the object does not exist.
	found bool,
	// True if a failed read may succeed when attempted again.
	resumable bool,
	err error,
) {
	if r.nextKey == r.batch.First {
		return r.readHeader(ctx)
	}
	location, found, err := locateRecord(ctx, r.reader, r.config, r.batch, r.nextKey)
	if err != nil {
		return false, false, fmt.Errorf("locate the record of key %d: %w", r.nextKey, err)
	}
	if !found {
		return false, false, nil
	}
	r.objectSize = location.objectSize
	r.header = location.header
	r.recordOffset = location.start
	return true, false, nil
}

// readHeader opens a read of the object at its start and reads its header, leaving the read at the first record.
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
	r.header, err = parseBatchObjectHeader(header)
	if err != nil {
		return false, false, err
	}
	return true, false, nil
}

// Batch returns the batch the object holds.
func (r *batchObjectReader) Batch() batchRange {
	return r.batch
}

// NextKey returns the key of the value Next() or NextStored() returns next.
func (r *batchObjectReader) NextKey() uint64 {
	return r.nextKey
}

// Compression returns the compression of the object's values.
func (r *batchObjectReader) Compression() lakecommon.CompressionSchema {
	return r.header.compression
}

// Nonce returns the nonce of the object's header.
func (r *batchObjectReader) Nonce() uint32 {
	return r.header.nonce
}

// Next returns the next value, and false once every value of the batch from the starting key has been returned.
func (r *batchObjectReader) Next(ctx context.Context) (
	key uint64,
	value []byte,
	ok bool,
	err error,
) {
	key, stored, ok, err := r.NextStored(ctx)
	if err != nil || !ok {
		return 0, nil, ok, err
	}
	value, err = decompressValue(r.decoder, r.header.compression, stored)
	if err != nil {
		return 0, nil, false, fmt.Errorf("decode the record of key %d of batch %s: %w",
			key, r.batch.ObjectName(), err)
	}
	return key, value, true, nil
}

// NextStored returns the next value as stored with the object's compression, and false once every value of the batch
// from the starting key has been returned.
func (r *batchObjectReader) NextStored(ctx context.Context) (
	key uint64,
	stored []byte,
	ok bool,
	err error,
) {
	if r.nextKey > r.batch.Last {
		return 0, nil, false, nil
	}
	stored, err = r.readRecord(ctx)
	if err != nil {
		return 0, nil, false, fmt.Errorf("read batch %s: %w", r.batch.ObjectName(), err)
	}
	key = r.nextKey
	r.nextKey++
	return key, stored, true, nil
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

// readRecord reads the record of nextKey, moves past it, and returns its stored value, retrying a read that fails
// partway from the record's start.
func (r *batchObjectReader) readRecord(ctx context.Context) ([]byte, error) {
	for retries := 0; ; retries++ {
		stored, resumable, err := r.readStoredValue(ctx)
		if err == nil {
			return r.passRecord(stored)
		}
		_ = r.Close()
		if !resumable || !r.mayResume(ctx, err, retries) {
			return nil, err
		}
	}
}

// readStoredValue reads the stored value of the record of nextKey, opening a read of the object at the record if none
// is open.
func (r *batchObjectReader) readStoredValue(ctx context.Context) (
	stored []byte,
	// True if the read may succeed when attempted again, false if the object is corrupt.
	resumable bool,
	err error,
) {
	// The records end before the index entries of the records up to this one.
	indexSize := (r.nextKey - r.batch.First + 1) * indexEntrySize
	if r.objectSize < indexSize || r.objectSize-indexSize < r.recordOffset ||
		r.objectSize-indexSize-r.recordOffset < recordLengthSize {
		return nil, false, fmt.Errorf("the object is %d bytes, too few to hold the record of key %d at offset "+
			"%d and its index", r.objectSize, r.nextKey, r.recordOffset)
	}
	available := r.objectSize - indexSize - r.recordOffset - recordLengthSize
	if r.object == nil {
		object, size, found, err := r.reader.OpenBatch(ctx, r.batch, r.recordOffset)
		if err != nil {
			return nil, false, fmt.Errorf("reopen at offset %d: %w", r.recordOffset, err)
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
	lengthBytes := make([]byte, recordLengthSize)
	if _, err := io.ReadFull(r.object, lengthBytes); err != nil {
		return nil, true, fmt.Errorf("read the stored length of the record at offset %d: %w",
			r.recordOffset, err)
	}
	length := binary.BigEndian.Uint64(lengthBytes)
	if err := checkStoredLength(length, lakecommon.MaxStoredValueSize(r.config.MaxValueSize)); err != nil {
		return nil, false, fmt.Errorf("the record at offset %d: %w", r.recordOffset, err)
	}
	if length > available {
		return nil, false, fmt.Errorf("the record at offset %d holds %d bytes, past the start of the object's "+
			"index", r.recordOffset, length)
	}
	stored = make([]byte, length)
	if _, err := io.ReadFull(r.object, stored); err != nil {
		return nil, true, fmt.Errorf("read the record at offset %d: %w", r.recordOffset, err)
	}
	return stored, false, nil
}

// passRecord moves past the record of nextKey, whose stored value was read whole, and returns the stored value.
func (r *batchObjectReader) passRecord(stored []byte) ([]byte, error) {
	r.recordOffset += recordLengthSize + uint64(len(stored))
	indexSize := r.batch.Len() * indexEntrySize
	if r.nextKey == r.batch.Last && r.objectSize-r.recordOffset != indexSize {
		return nil, fmt.Errorf("the object holds %d bytes after its last record, not the %d of its index",
			r.objectSize-r.recordOffset, indexSize)
	}
	return stored, nil
}

// mayResume reports whether a read that failed partway with err may be attempted again, sleeping the backoff first if
// so.
func (r *batchObjectReader) mayResume(ctx context.Context, err error, retries int) bool {
	if ctx.Err() != nil || !r.config.mayRetry(retries) {
		return false
	}
	logger.Warn("resuming a failed read of a batch object",
		"batch", r.batch.ObjectName(), "offset", r.recordOffset, "retry", retries+1, "err", err)
	return lakecommon.SleepBackoff(ctx, r.config.RetryBackoff)
}

// Returns the value for the provided key, reading only the header of the object holding it, the index entries that
// bound its record, and the record.
func readBatchValue(ctx context.Context, view readView, key uint64) (
	value []byte,
	// True if the key's object is missing because the key has been pruned, in which case err describes it.
	pruned bool,
	err error,
) {
	batch, ok := view.history.BatchOf(key)
	if !ok {
		return nil, false, fmt.Errorf("no batch holds key %d", key)
	}
	location, found, err := locateRecord(ctx, view.reader, view.config, batch, key)
	if err != nil {
		return nil, false, fmt.Errorf("locate key %d in batch %s: %w", key, batch.ObjectName(), err)
	}
	var record []byte
	if found {
		// A continuation that replaced the object since keeps the record where it was.
		length := location.end - location.start
		record, _, found, err = view.reader.ReadBatchRange(ctx, batch, location.start, length)
		if err != nil {
			return nil, false, fmt.Errorf("read the record of key %d: %w", key, err)
		}
	}
	if !found {
		pruned, err := explainMissingObject(ctx, view.reader, key, view.minSequenceNumber)
		return nil, pruned, fmt.Errorf("read key %d: %w", key, err)
	}
	stored, err := parseRecord(record, lakecommon.MaxStoredValueSize(view.config.MaxValueSize))
	if err != nil {
		return nil, false, fmt.Errorf("parse the record of key %d at offset %d of batch %s: %w",
			key, location.start, batch.ObjectName(), err)
	}
	value, err = decompressValue(view.decoder, location.header.compression, stored)
	if err != nil {
		return nil, false, fmt.Errorf("decode the record of key %d at offset %d of batch %s: %w",
			key, location.start, batch.ObjectName(), err)
	}
	return value, false, nil
}

// Reads the header of the object holding the provided batch and the index entries that bound the record of the
// provided key, which must lie in the batch. Returns false if the object does not exist.
func locateRecord(
	ctx context.Context,
	reader *bucketReader,
	config DataLakeConfig,
	batch batchRange,
	key uint64,
) (recordLocation, bool, error) {
	position := key - batch.First
	for attempts := 0; ; attempts++ {
		header, size, found, err := reader.ReadBatchRange(ctx, batch, 0, batchObjectHeaderSize)
		if err != nil {
			return recordLocation{}, false, fmt.Errorf("read the header: %w", err)
		}
		if !found {
			return recordLocation{}, false, nil
		}
		if len(header) < batchObjectHeaderSize {
			return recordLocation{}, false, fmt.Errorf("the object is %d bytes, too few to hold its header",
				size)
		}
		parsed, err := parseBatchObjectHeader(header)
		if err != nil {
			return recordLocation{}, false, fmt.Errorf("parse the header: %w", err)
		}
		offset, length, err := recordBoundsRange(size, position)
		if err != nil {
			return recordLocation{}, false, fmt.Errorf("find the index entries: %w", err)
		}
		entries, entriesObjectSize, found, err := reader.ReadBatchRange(ctx, batch, offset, length)
		if err != nil {
			return recordLocation{}, false, fmt.Errorf("read the index entries: %w", err)
		}
		if !found {
			return recordLocation{}, false, nil
		}
		if entriesObjectSize != size {
			// A rewrite of the partial batch replaced the object between the reads, moving its index.
			if !config.mayRetry(attempts) {
				return recordLocation{}, false, errors.New(
					"the object kept changing size while its index was read")
			}
			continue
		}
		start, end, err := parseRecordBounds(entries, size, position)
		if err != nil {
			return recordLocation{}, false, fmt.Errorf("parse the index entries: %w", err)
		}
		return recordLocation{header: parsed, objectSize: size, start: start, end: end}, true, nil
	}
}
