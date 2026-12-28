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

// batchFileReader reads the values of one batch file in key order, from a starting key. A read of the batch file that
// fails partway resumes with a new read from the start of the value it was in. Not goroutine safe.
type batchFileReader struct {
	// Opens the batch file.
	reader *bucketReader

	// Decompresses the batch file's zstd values.
	decoder *zstd.Decoder

	// The store's configuration.
	config DataLakeConfig

	// The batch the batch file holds.
	batch BatchDescriptor

	// The key of the next value Next() or NextStored() returns.
	nextKey uint64

	// The open read of the batch file, positioned at valueOffset, or nil when none is open.
	stream io.ReadCloser

	// The size of the whole batch file.
	fileSize uint64

	// The batch file's header.
	header batchHeader

	// The offset in the batch file of the value of nextKey.
	valueOffset uint64
}

// valueLocation is where a batch file holds the value of one key.
type valueLocation struct {
	// The batch file's header.
	header batchHeader

	// The size of the whole batch file.
	fileSize uint64

	// The offset in the batch file of the value's first byte.
	start uint64

	// The offset in the batch file one past the value's last byte.
	end uint64
}

// Opens a reader of the batch file holding the provided batch whose first value is the one at startKey, which must lie
// in the batch. Returns false if the batch file does not exist.
func openBatchFileReader(
	ctx context.Context,
	reader *bucketReader,
	decoder *zstd.Decoder,
	config DataLakeConfig,
	batch BatchDescriptor,
	startKey uint64,
) (*batchFileReader, bool, error) {
	r := &batchFileReader{
		reader:      reader,
		decoder:     decoder,
		config:      config,
		batch:       batch,
		nextKey:     startKey,
		valueOffset: batchHeaderSize,
	}
	for retries := 0; ; retries++ {
		found, resumable, err := r.open(ctx)
		if err == nil {
			return r, found, nil
		}
		_ = r.Close()
		if !resumable || !r.mayResume(ctx, err, retries) {
			return nil, false, fmt.Errorf("open batch %s: %w", batch.FileName(), err)
		}
	}
}

// open reads what the reader needs before the value of nextKey. From the batch's first key, it opens a read of the
// batch file at its start and reads its header. From a later key, it finds the key's value through the batch file's
// index, leaving the read of the value to the first value read.
func (r *batchFileReader) open(ctx context.Context) (
	// False if the batch file does not exist.
	found bool,
	// True if a failed read may succeed when attempted again.
	resumable bool,
	err error,
) {
	if r.nextKey == r.batch.First {
		return r.readHeader(ctx)
	}
	location, found, err := locateValue(ctx, r.reader, r.config, r.batch, r.nextKey)
	if err != nil {
		return false, false, fmt.Errorf("locate the value of key %d: %w", r.nextKey, err)
	}
	if !found {
		return false, false, nil
	}
	r.fileSize = location.fileSize
	r.header = location.header
	r.valueOffset = location.start
	return true, false, nil
}

// readHeader opens a read of the batch file at its start and reads its header, leaving the read at the first value.
func (r *batchFileReader) readHeader(ctx context.Context) (
	// False if the batch file does not exist.
	found bool,
	// True if a failed read may succeed when attempted again.
	resumable bool,
	err error,
) {
	stream, size, found, err := r.reader.OpenBatch(ctx, r.batch, 0)
	if err != nil || !found {
		return false, false, err
	}
	r.stream = stream
	r.fileSize = size
	header := make([]byte, batchHeaderSize)
	if _, err := io.ReadFull(stream, header); err != nil {
		return false, size >= batchHeaderSize, fmt.Errorf("read the header: %w", err)
	}
	r.header, err = parseBatchHeader(header)
	if err != nil {
		return false, false, err
	}
	return true, false, nil
}

// NextKey returns the key of the value Next() or NextStored() returns next.
func (r *batchFileReader) NextKey() uint64 {
	return r.nextKey
}

// Compression returns the compression of the batch file's values.
func (r *batchFileReader) Compression() lakecommon.CompressionSchema {
	return r.header.compression
}

// Nonce returns the nonce of the batch file's header.
func (r *batchFileReader) Nonce() uint32 {
	return r.header.nonce
}

// Next returns the next value, and false once every value of the batch from the starting key has been returned.
func (r *batchFileReader) Next(ctx context.Context) (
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
		return 0, nil, false, fmt.Errorf("decode the value of key %d of batch %s: %w",
			key, r.batch.FileName(), err)
	}
	return key, value, true, nil
}

// NextStored returns the next value as stored with the batch file's compression, and false once every value of the
// batch from the starting key has been returned.
func (r *batchFileReader) NextStored(ctx context.Context) (
	key uint64,
	stored []byte,
	ok bool,
	err error,
) {
	if r.nextKey > r.batch.Last {
		return 0, nil, false, nil
	}
	stored, err = r.readNextStored(ctx)
	if err != nil {
		return 0, nil, false, fmt.Errorf("read batch %s: %w", r.batch.FileName(), err)
	}
	key = r.nextKey
	r.nextKey++
	return key, stored, true, nil
}

// Close closes the read of the batch file, if one is open.
func (r *batchFileReader) Close() error {
	if r.stream == nil {
		return nil
	}
	err := r.stream.Close()
	r.stream = nil
	if err != nil {
		return fmt.Errorf("close batch %s: %w", r.batch.FileName(), err)
	}
	return nil
}

// readNextStored reads the value of nextKey, moves past it, and returns its stored value, retrying a read that fails
// partway from the value's start.
func (r *batchFileReader) readNextStored(ctx context.Context) ([]byte, error) {
	for retries := 0; ; retries++ {
		stored, resumable, err := r.readStoredValue(ctx)
		if err == nil {
			return r.passValue(stored)
		}
		_ = r.Close()
		if !resumable || !r.mayResume(ctx, err, retries) {
			return nil, err
		}
	}
}

// readStoredValue reads the stored value of nextKey, opening a read of the batch file at the value if none
// is open.
func (r *batchFileReader) readStoredValue(ctx context.Context) (
	stored []byte,
	// True if the read may succeed when attempted again, false if the batch file is corrupt.
	resumable bool,
	err error,
) {
	// The values end where the index starts.
	indexSize := r.batch.Len() * indexEntrySize
	if r.fileSize < indexSize || r.fileSize-indexSize < r.valueOffset ||
		r.fileSize-indexSize-r.valueOffset < lengthPrefixSize {
		return nil, false, fmt.Errorf("the batch file is %d bytes, too few to hold the value of key %d "+
			"at offset %d and its index", r.fileSize, r.nextKey, r.valueOffset)
	}
	available := r.fileSize - indexSize - r.valueOffset - lengthPrefixSize
	if r.stream == nil {
		stream, size, found, err := r.reader.OpenBatch(ctx, r.batch, r.valueOffset)
		if err != nil {
			return nil, false, fmt.Errorf("reopen at offset %d: %w", r.valueOffset, err)
		}
		if !found {
			return nil, false, errors.New("the batch file disappeared while it was read")
		}
		if size != r.fileSize {
			_ = stream.Close()
			return nil, false, fmt.Errorf("the batch file's size changed from %d to %d while it was read",
				r.fileSize, size)
		}
		r.stream = stream
	}
	lengthBytes := make([]byte, lengthPrefixSize)
	if _, err := io.ReadFull(r.stream, lengthBytes); err != nil {
		return nil, true, fmt.Errorf("read the stored length of the value at offset %d: %w",
			r.valueOffset, err)
	}
	length := binary.BigEndian.Uint64(lengthBytes)
	if err := checkValueSize(length, lakecommon.MaxStoredValueSize(r.config.MaxValueSize)); err != nil {
		return nil, false, fmt.Errorf("the value at offset %d: %w", r.valueOffset, err)
	}
	if length > available {
		return nil, false, fmt.Errorf("the value at offset %d holds %d bytes, past the start of the "+
			"batch file's index", r.valueOffset, length)
	}
	stored = make([]byte, length)
	if _, err := io.ReadFull(r.stream, stored); err != nil {
		return nil, true, fmt.Errorf("read the value at offset %d: %w", r.valueOffset, err)
	}
	return stored, false, nil
}

// passValue moves past the value of nextKey, whose stored value was read whole, and returns the stored value.
func (r *batchFileReader) passValue(stored []byte) ([]byte, error) {
	r.valueOffset += lengthPrefixSize + uint64(len(stored))
	indexSize := r.batch.Len() * indexEntrySize
	if r.nextKey == r.batch.Last && r.fileSize-r.valueOffset != indexSize {
		return nil, fmt.Errorf("the batch file holds %d bytes after its last value, not the %d of its index",
			r.fileSize-r.valueOffset, indexSize)
	}
	return stored, nil
}

// mayResume reports whether a read that failed partway with err may be attempted again, sleeping the backoff first if
// so.
func (r *batchFileReader) mayResume(ctx context.Context, err error, retries int) bool {
	if ctx.Err() != nil || !r.config.mayRetry(retries) {
		return false
	}
	logger.Warn("resuming a failed read of a batch file",
		"batch", r.batch.FileName(), "offset", r.valueOffset, "retry", retries+1, "err", err)
	return lakecommon.SleepBackoff(ctx, r.config.RetryBackoff)
}

// Returns the value for the provided key, reading only the header of the batch file holding it, the index entries that
// bound its value, and the value.
func readBatchValue(ctx context.Context, view readView, key uint64) (
	value []byte,
	// True if the key's batch file is missing because the key has been pruned, in which case err describes it.
	pruned bool,
	err error,
) {
	batch, ok := view.history.BatchOf(key)
	if !ok {
		return nil, false, fmt.Errorf("no batch holds key %d", key)
	}
	location, found, err := locateValue(ctx, view.reader, view.config, batch, key)
	if err != nil {
		return nil, false, fmt.Errorf("locate key %d in batch %s: %w", key, batch.FileName(), err)
	}
	var lengthAndValue []byte
	if found {
		// A continuation that replaced the batch file since keeps the value where it was.
		length := location.end - location.start
		lengthAndValue, _, found, err = view.reader.ReadBatchRange(ctx, batch, location.start, length)
		if err != nil {
			return nil, false, fmt.Errorf("read the value of key %d: %w", key, err)
		}
	}
	if !found {
		pruned, err := explainMissingBatchFile(ctx, view.reader, key, view.minSequenceNumber)
		return nil, pruned, fmt.Errorf("read key %d: %w", key, err)
	}
	stored, err := parseValue(lengthAndValue, lakecommon.MaxStoredValueSize(view.config.MaxValueSize))
	if err != nil {
		return nil, false, fmt.Errorf("parse the value of key %d at offset %d of batch %s: %w",
			key, location.start, batch.FileName(), err)
	}
	value, err = decompressValue(view.decoder, location.header.compression, stored)
	if err != nil {
		return nil, false, fmt.Errorf("decode the value of key %d at offset %d of batch %s: %w",
			key, location.start, batch.FileName(), err)
	}
	return value, false, nil
}

// Reads the header of the batch file holding the provided batch and the index entries that bound the value of the
// provided key, which must lie in the batch. Returns false if the batch file does not exist.
func locateValue(
	ctx context.Context,
	reader *bucketReader,
	config DataLakeConfig,
	batch BatchDescriptor,
	key uint64,
) (valueLocation, bool, error) {
	position := key - batch.First
	for attempts := 0; ; attempts++ {
		header, size, found, err := reader.ReadBatchRange(ctx, batch, 0, batchHeaderSize)
		if err != nil {
			return valueLocation{}, false, fmt.Errorf("read the header: %w", err)
		}
		if !found {
			return valueLocation{}, false, nil
		}
		if len(header) < batchHeaderSize {
			return valueLocation{}, false, fmt.Errorf(
				"the batch file is %d bytes, too few to hold its header", size)
		}
		parsed, err := parseBatchHeader(header)
		if err != nil {
			return valueLocation{}, false, fmt.Errorf("parse the header: %w", err)
		}
		offset, length, err := locateIndexEntries(size, batch.Len(), position)
		if err != nil {
			return valueLocation{}, false, fmt.Errorf("find the index entries: %w", err)
		}
		entries, entriesFileSize, found, err := reader.ReadBatchRange(ctx, batch, offset, length)
		if err != nil {
			return valueLocation{}, false, fmt.Errorf("read the index entries: %w", err)
		}
		if !found {
			return valueLocation{}, false, nil
		}
		if entriesFileSize != size {
			// A rewrite of the partial batch replaced the batch file between the reads, moving its index.
			if !config.mayRetry(attempts) {
				return valueLocation{}, false, errors.New(
					"the batch file kept changing size while its index was read")
			}
			continue
		}
		start, end, err := parseValueBounds(entries, size, batch.Len(), position)
		if err != nil {
			return valueLocation{}, false, fmt.Errorf("parse the index entries: %w", err)
		}
		return valueLocation{header: parsed, fileSize: size, start: start, end: end}, true, nil
	}
}
