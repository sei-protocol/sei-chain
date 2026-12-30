package seqlake

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"

	"github.com/sei-protocol/sei-chain/sei-db/db_engine/seqlake/lakecommon"
)

// batchFileReader reads the values of one batch file in key order, from a starting key. Not goroutine safe.
type batchFileReader struct {
	// The store's part of the bucket.
	storeBucket *storeBucket

	// The store's configuration.
	config DataLakeConfig

	// The batch the batch file holds.
	batch BatchDescriptor

	// The key of the next value Next() returns.
	nextKey uint64

	// The open read of the batch file, positioned at valueOffset, or nil when none is open.
	stream io.ReadCloser

	// The size of the whole batch file.
	fileSize uint64

	// The batch file's header.
	header batchHeader

	// The offset in the batch file of the value of nextKey.
	valueOffset uint64

	// True if the batch file may be rewritten while it is read.
	mayBeRewritten bool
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
	storeBucket *storeBucket,
	config DataLakeConfig,
	batch BatchDescriptor,
	startKey uint64,
	// True if the batch file may be rewritten while it is read. See mayBeRewritten().
	mayBeRewritten bool,
) (*batchFileReader, bool, error) {
	r := &batchFileReader{
		storeBucket:    storeBucket,
		config:         config,
		batch:          batch,
		nextKey:        startKey,
		valueOffset:    batchHeaderSize,
		mayBeRewritten: mayBeRewritten,
	}
	found, err := r.open(ctx)
	if err != nil {
		_ = r.Close()
		return nil, false, fmt.Errorf("open batch %s: %w", batch.FileName(), err)
	}
	return r, found, nil
}

// open reads the batch file's header and size, and finds where the value of nextKey starts. It leaves reading that
// value to Next().
func (r *batchFileReader) open(ctx context.Context) (
	// False if the batch file does not exist.
	found bool,
	err error,
) {
	if r.nextKey == r.batch.First {
		return r.readHeader(ctx)
	}
	for {
		found, settled, err := r.openAtValue(ctx)
		if err != nil || !found || settled {
			return found, err
		}
	}
}

// openAtValue finds where the value of nextKey starts and opens a read of the batch file there. When the batch file may
// be rewritten, the read is on the version it located.
func (r *batchFileReader) openAtValue(ctx context.Context) (
	// False if the batch file does not exist.
	found bool,
	// False if a rewrite replaced the batch file during the attempt, which must then be made again.
	settled bool,
	err error,
) {
	location, found, replaced, err := locateValue(ctx, r.storeBucket, r.batch, r.nextKey)
	if err != nil {
		return false, false, fmt.Errorf("locate the value of key %d: %w", r.nextKey, err)
	}
	if !found {
		return false, false, nil
	}
	if replaced {
		if !r.mayBeRewritten {
			return false, false, errors.New("the batch file's size changed while its index was read")
		}
		return true, false, nil
	}
	r.fileSize = location.fileSize
	r.header = location.header
	r.valueOffset = location.start
	stream, size, found, err := r.storeBucket.OpenBatch(ctx, r.batch, r.valueOffset)
	if err != nil {
		return false, false, fmt.Errorf("open at offset %d: %w", r.valueOffset, err)
	}
	if !found {
		return false, false, nil
	}
	if size != r.fileSize {
		_ = stream.Close()
		if !r.mayBeRewritten {
			return false, false, fmt.Errorf("the batch file's size changed from %d to %d while it was read",
				r.fileSize, size)
		}
		return true, false, nil
	}
	if !r.mayBeRewritten {
		r.stream = stream
		return true, true, nil
	}
	// Since this file is capable of being rewritten (i.e. it is a partial file), we must do a final nonce check
	// just in case a writer rewrote the file since the start of this function.
	nonce, found, err := readBatchNonce(ctx, r.storeBucket, r.batch)
	if err != nil {
		_ = stream.Close()
		return false, false, fmt.Errorf("check the nonce: %w", err)
	}
	if !found {
		_ = stream.Close()
		return false, false, nil
	}
	if nonce != r.header.nonce {
		_ = stream.Close()
		return true, false, nil
	}
	// The read opened between two reads of one version of the batch file, and an open read stays on the version it
	// opened.
	r.stream = stream
	return true, true, nil
}

// readHeader opens a read of the batch file at its start and reads its header, leaving the read at the first value.
func (r *batchFileReader) readHeader(ctx context.Context) (
	// False if the batch file does not exist.
	found bool,
	err error,
) {
	stream, size, found, err := r.storeBucket.OpenBatch(ctx, r.batch, 0)
	if err != nil || !found {
		return false, err
	}
	r.stream = stream
	r.fileSize = size
	header := make([]byte, batchHeaderSize)
	if _, err := io.ReadFull(stream, header); err != nil {
		return false, fmt.Errorf("read the header: %w", err)
	}
	r.header, err = parseBatchHeader(header)
	if err != nil {
		return false, fmt.Errorf("parse the header: %w", err)
	}
	return true, nil
}

// NextKey returns the key of the value Next() returns next.
func (r *batchFileReader) NextKey() uint64 {
	return r.nextKey
}

// Compression returns the compression of the batch file's values.
func (r *batchFileReader) Compression() lakecommon.CompressionSchema {
	return r.header.compression
}

// Next returns the next value, still compressed with Compression(), and false once every value of the batch from the
// starting key has been returned.
func (r *batchFileReader) Next(ctx context.Context) (
	key uint64,
	stored []byte,
	ok bool,
	err error,
) {
	if r.nextKey > r.batch.Last {
		return 0, nil, false, nil
	}
	stored, err = r.readNextValue()
	if err != nil {
		_ = r.Close()
		return 0, nil, false, fmt.Errorf("read batch %s: %w", r.batch.FileName(), err)
	}
	r.valueOffset += lengthPrefixSize + uint64(len(stored))
	indexSize := r.batch.Len() * indexEntrySize
	if r.nextKey == r.batch.Last && r.fileSize-r.valueOffset != indexSize {
		// Only the index may follow the batch's last value; anything else means the batch file is corrupt.
		return 0, nil, false, fmt.Errorf("read batch %s: the batch file holds %d bytes after its last value, "+
			"not the %d of its index", r.batch.FileName(), r.fileSize-r.valueOffset, indexSize)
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

// readNextValue reads the value at valueOffset, still compressed, from the open read of the batch file. It does not
// move past the value.
func (r *batchFileReader) readNextValue() ([]byte, error) {
	// The values end where the index starts.
	indexSize := r.batch.Len() * indexEntrySize
	if r.fileSize < indexSize || r.fileSize-indexSize < r.valueOffset ||
		r.fileSize-indexSize-r.valueOffset < lengthPrefixSize {
		return nil, fmt.Errorf("the batch file is %d bytes, too few to hold the value of key %d "+
			"at offset %d and its index", r.fileSize, r.nextKey, r.valueOffset)
	}
	available := r.fileSize - indexSize - r.valueOffset - lengthPrefixSize
	lengthBytes := make([]byte, lengthPrefixSize)
	if _, err := io.ReadFull(r.stream, lengthBytes); err != nil {
		return nil, fmt.Errorf("read the stored length of the value at offset %d: %w",
			r.valueOffset, err)
	}
	length := binary.BigEndian.Uint64(lengthBytes)
	if err := checkValueSize(length, lakecommon.MaxStoredValueSize(r.config.MaxValueSize)); err != nil {
		return nil, fmt.Errorf("the value at offset %d: %w", r.valueOffset, err)
	}
	if length > available {
		return nil, fmt.Errorf("the value at offset %d holds %d bytes, past the start of the "+
			"batch file's index", r.valueOffset, length)
	}
	stored := make([]byte, length)
	if _, err := io.ReadFull(r.stream, stored); err != nil {
		return nil, fmt.Errorf("read the value at offset %d: %w", r.valueOffset, err)
	}
	return stored, nil
}

// Reads the header of the batch file holding the provided batch and the index entries that bound the value of the
// provided key, which must lie in the batch.
func locateValue(
	ctx context.Context,
	storeBucket *storeBucket,
	batch BatchDescriptor,
	key uint64,
) (
	location valueLocation,
	// False if the batch file does not exist.
	found bool,
	// True if the batch file's size changed between the reads, as when a rewrite replaced it. The location is then
	// unset.
	replaced bool,
	err error,
) {
	position := key - batch.First
	header, size, found, err := storeBucket.ReadBatchRange(ctx, batch, 0, batchHeaderSize)
	if err != nil {
		return valueLocation{}, false, false, fmt.Errorf("read the header: %w", err)
	}
	if !found {
		return valueLocation{}, false, false, nil
	}
	if len(header) < batchHeaderSize {
		return valueLocation{}, false, false, fmt.Errorf(
			"the batch file is %d bytes, too few to hold its header", size)
	}
	parsed, err := parseBatchHeader(header)
	if err != nil {
		return valueLocation{}, false, false, fmt.Errorf("parse the header: %w", err)
	}
	offset, length, err := locateIndexEntries(size, batch.Len(), position)
	if err != nil {
		return valueLocation{}, false, false, fmt.Errorf("find the index entries: %w", err)
	}
	entries, entriesFileSize, found, err := storeBucket.ReadBatchRange(ctx, batch, offset, length)
	if err != nil {
		return valueLocation{}, false, false, fmt.Errorf("read the index entries: %w", err)
	}
	if !found {
		return valueLocation{}, false, false, nil
	}
	if entriesFileSize != size {
		return valueLocation{}, true, true, nil
	}
	start, end, err := parseValueBounds(entries, size, batch.Len(), position)
	if err != nil {
		return valueLocation{}, false, false, fmt.Errorf("parse the index entries: %w", err)
	}
	return valueLocation{header: parsed, fileSize: size, start: start, end: end}, true, false, nil
}

// Reads the nonce from the header of the batch file holding the provided batch.
func readBatchNonce(
	ctx context.Context,
	storeBucket *storeBucket,
	batch BatchDescriptor,
) (
	nonce uint32,
	// False if the batch file does not exist.
	found bool,
	err error,
) {
	header, size, found, err := storeBucket.ReadBatchRange(ctx, batch, 0, batchHeaderSize)
	if err != nil {
		return 0, false, fmt.Errorf("read the header: %w", err)
	}
	if !found {
		return 0, false, nil
	}
	if len(header) < batchHeaderSize {
		return 0, false, fmt.Errorf("the batch file is %d bytes, too few to hold its header", size)
	}
	parsed, err := parseBatchHeader(header)
	if err != nil {
		return 0, false, fmt.Errorf("parse the header: %w", err)
	}
	return parsed.nonce, true, nil
}

// Reports whether the batch file of the provided batch may be rewritten while a reader whose view ends at the provided
// durable watermark reads it: true for the batch the view ends inside, whose batch file is the only one the writer may
// rewrite.
func mayBeRewritten(batch BatchDescriptor, durableWatermark uint64) bool {
	return batch.First < durableWatermark && durableWatermark <= batch.Last
}

// Reads the store's current metadata to explain why the batch file holding the provided key, which a read expected to
// find, is missing.
func explainMissingBatchFile(
	ctx context.Context,
	storeBucket *storeBucket,
	key uint64,
	// The sequence number of the metadata the read started from. Current metadata with a lower one means the
	// store's metadata went backwards.
	minSequenceNumber uint64,
) (
	// True if the key has been pruned since the read started.
	pruned bool,
	// Why the batch file is missing: the key was pruned or rolled back, or the store may be corrupt. Never nil.
	err error,
) {
	metadata, _, err := loadStoreMetadata(ctx, storeBucket)
	if err != nil {
		return false, fmt.Errorf("read the metadata to explain the missing batch file of key %d: %w", key, err)
	}
	if metadata.SequenceNumber() < minSequenceNumber {
		return false, fmt.Errorf("the store's metadata went backwards, from write %d to write %d, while "+
			"explaining the missing batch file of key %d", minSequenceNumber, metadata.SequenceNumber(),
			key)
	}
	if key >= metadata.DurableWatermark() {
		return false, fmt.Errorf("key %d has been rolled back: the store's durable keys now end below key %d",
			key, metadata.DurableWatermark())
	}
	if key < metadata.ScheduledDeletionWatermark() {
		return true, fmt.Errorf("key %d has been pruned: the store now starts at key %d",
			key, metadata.ScheduledDeletionWatermark())
	}
	return false, fmt.Errorf("possible data corruption: the batch file holding key %d is missing, although the "+
		"store's metadata says keys %d up to %d are readable",
		key, metadata.ScheduledDeletionWatermark(), metadata.DurableWatermark())
}
