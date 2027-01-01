package seqlake

import (
	"context"
	"encoding/binary"
	"fmt"
	"io"

	"github.com/sei-protocol/sei-chain/sei-db/db_engine/seqlake/lakecommon"
)

// batchFileReader reads the values of one batch file in key order, from a starting key. Not goroutine safe.
type batchFileReader struct {
	// The store's configuration.
	config DataLakeConfig

	// The batch the batch file holds.
	batch BatchDescriptor

	// The key of the next value Next() returns.
	nextKey uint64

	// The open read of the batch file, positioned at valueOffset, or nil once closed.
	stream io.ReadCloser

	// The size of the whole batch file.
	fileSize uint64

	// The compression of the batch file's values.
	compression lakecommon.CompressionSchema

	// The offset in the batch file of the value of nextKey.
	valueOffset uint64
}

// Opens a reader of the batch file holding the provided batch whose first value is the one at startKey, which must lie
// in the batch. Returns false if the batch file does not exist.
//
// The reader reads the batch file in a single read from its start, skipping the values below startKey. A single read
// sees one version of the batch file, so the writer rewriting a partial batch file cannot mix two versions into it.
func openBatchFileReader(
	ctx context.Context,
	storeBucket *storeBucket,
	config DataLakeConfig,
	batch BatchDescriptor,
	startKey uint64,
) (*batchFileReader, bool, error) {
	stream, size, found, err := storeBucket.OpenBatch(ctx, batch)
	if err != nil {
		return nil, false, fmt.Errorf("open batch %s: %w", batch.FileName(), err)
	}
	if !found {
		return nil, false, nil
	}
	r := &batchFileReader{
		config:      config,
		batch:       batch,
		nextKey:     batch.First,
		stream:      stream,
		fileSize:    size,
		valueOffset: batchHeaderSize,
	}
	if err := r.readHeader(); err != nil {
		_ = r.Close()
		return nil, false, fmt.Errorf("open batch %s: %w", batch.FileName(), err)
	}
	if err := r.skipTo(startKey); err != nil {
		_ = r.Close()
		return nil, false, fmt.Errorf("open batch %s: %w", batch.FileName(), err)
	}
	return r, true, nil
}

// readHeader reads the batch file's header, leaving the read at the first value.
func (r *batchFileReader) readHeader() error {
	header := make([]byte, batchHeaderSize)
	if _, err := io.ReadFull(r.stream, header); err != nil {
		return fmt.Errorf("read the header: %w", err)
	}
	compression, err := parseBatchHeader(header)
	if err != nil {
		return fmt.Errorf("parse the header: %w", err)
	}
	r.compression = compression
	return nil
}

// skipTo moves the read past the values of the keys below the provided key without keeping them.
func (r *batchFileReader) skipTo(key uint64) error {
	for r.nextKey < key {
		length, err := r.readValueLength()
		if err != nil {
			return fmt.Errorf("skip key %d: %w", r.nextKey, err)
		}
		//nolint:gosec // readValueLength() bounds length by the batch file's size
		if _, err := io.CopyN(io.Discard, r.stream, int64(length)); err != nil {
			return fmt.Errorf("skip the value of key %d at offset %d: %w", r.nextKey, r.valueOffset, err)
		}
		r.valueOffset += lengthPrefixSize + length
		r.nextKey++
	}
	return nil
}

// NextKey returns the key of the value Next() returns next.
func (r *batchFileReader) NextKey() uint64 {
	return r.nextKey
}

// Compression returns the compression of the batch file's values.
func (r *batchFileReader) Compression() lakecommon.CompressionSchema {
	return r.compression
}

// Next returns the next value, still compressed with Compression(), and false once every value of the batch from the
// starting key has been returned.
func (r *batchFileReader) Next(context.Context) (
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
	if r.nextKey == r.batch.Last && r.valueOffset != r.fileSize {
		// The batch's last value ends the batch file; anything after it means the batch file is corrupt.
		return 0, nil, false, fmt.Errorf("read batch %s: the batch file holds %d bytes after its last value",
			r.batch.FileName(), r.fileSize-r.valueOffset)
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
// advance valueOffset.
func (r *batchFileReader) readNextValue() ([]byte, error) {
	length, err := r.readValueLength()
	if err != nil {
		return nil, fmt.Errorf("read key %d: %w", r.nextKey, err)
	}
	stored := make([]byte, length)
	if _, err := io.ReadFull(r.stream, stored); err != nil {
		return nil, fmt.Errorf("read the value at offset %d: %w", r.valueOffset, err)
	}
	return stored, nil
}

// readValueLength reads the stored length in front of the value at valueOffset. Returns an error if the length exceeds
// the configured limit or runs past the end of the batch file.
func (r *batchFileReader) readValueLength() (uint64, error) {
	if r.fileSize < r.valueOffset || r.fileSize-r.valueOffset < lengthPrefixSize {
		return 0, fmt.Errorf("the batch file is %d bytes, too few to hold a value at offset %d",
			r.fileSize, r.valueOffset)
	}
	available := r.fileSize - r.valueOffset - lengthPrefixSize
	lengthBytes := make([]byte, lengthPrefixSize)
	if _, err := io.ReadFull(r.stream, lengthBytes); err != nil {
		return 0, fmt.Errorf("read the stored length of the value at offset %d: %w", r.valueOffset, err)
	}
	length := binary.BigEndian.Uint64(lengthBytes)
	if err := checkValueSize(length, lakecommon.MaxStoredValueSize(r.config.MaxValueSize)); err != nil {
		return 0, fmt.Errorf("the value at offset %d: %w", r.valueOffset, err)
	}
	if length > available {
		return 0, fmt.Errorf("the value at offset %d holds %d bytes, past the end of the batch file",
			r.valueOffset, length)
	}
	return length, nil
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
