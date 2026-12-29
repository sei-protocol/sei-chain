package seqlake

import (
	"encoding/binary"
	"fmt"

	"github.com/klauspost/compress/zstd"
	"github.com/sei-protocol/sei-chain/sei-db/db_engine/seqlake/lakecommon"
)

// Batch file layout. Every integer is big-endian. Values are numbered from 0 to N.
//
//   size  field
//   ----  -------------------------------------------------------------------
//                                                                -- header --
//   4     version (batchFormatVersion)
//   4     nonce
//   4     compression
//                                                                -- values --
//   8     length of value 0
//   *     value 0, compressed with the header's compression
//   8     length of value 1
//   *     value 1
//   ...   ...
//   8     length of value N-1
//   *     value N-1
//   8     length of value N
//   *     value N
//                                                                 -- index --
//   8     end offset of value 0
//   8     end offset of value 1
//   ...   ...
//   8     end offset of value N
//
// A value's end offset is the offset just past the value.
// A partial batch file has the same layout, but the values of its last keys are missing, and their end offsets in
// the index are 0.

// batchFormatVersion is the version field of the header.
const batchFormatVersion uint32 = 1

// batchHeaderSize is the number of bytes in the header: the version, nonce and compression fields.
const batchHeaderSize = 4 + 4 + 4

// lengthPrefixSize is the number of bytes in front of each value, which hold that value's length.
const lengthPrefixSize = 8

// indexEntrySize is the number of bytes in each index entry, which holds one value's end offset.
const indexEntrySize = 8

// batchHeader is the header fields after the version.
type batchHeader struct {
	// Incremented each time the batch file is rewritten under the same name.
	nonce uint32

	// The compression applied to every value in the batch file.
	compression lakecommon.CompressionSchema
}

// Returns the bytes of the provided header, version first.
func serializeBatchHeader(header batchHeader) []byte {
	data := make([]byte, batchHeaderSize)
	binary.BigEndian.PutUint32(data[0:4], batchFormatVersion)
	binary.BigEndian.PutUint32(data[4:8], header.nonce)
	binary.BigEndian.PutUint32(data[8:12], uint32(header.compression))
	return data
}

// Parses the header at the start of a batch file. Returns an error if the version or the compression is one this code
// cannot read.
func parseBatchHeader(
	// The start of the batch file: at least batchHeaderSize bytes.
	data []byte,
) (batchHeader, error) {
	version := binary.BigEndian.Uint32(data[0:4])
	if version != batchFormatVersion {
		return batchHeader{}, fmt.Errorf("unsupported batch file version %d", version)
	}
	header := batchHeader{
		nonce:       binary.BigEndian.Uint32(data[4:8]),
		compression: lakecommon.CompressionSchema(binary.BigEndian.Uint32(data[8:12])),
	}
	if err := header.compression.Validate(); err != nil {
		return batchHeader{}, fmt.Errorf("invalid compression: %w", err)
	}
	return header, nil
}

// Returns the index of a batch file, with an end offset of 0 for each key of the batch past the last value.
func serializeBatchIndex(
	// The end offset of each value, in key order.
	valueEnds []uint64,
	// The number of keys in the batch, at least len(valueEnds).
	keyCount uint64,
) []byte {
	index := make([]byte, keyCount*indexEntrySize)
	for i, end := range valueEnds {
		binary.BigEndian.PutUint64(index[i*indexEntrySize:], end)
	}
	return index
}

// Returns where, in a batch file of the provided size, the index entries of the value at the provided position and of
// the value before it lie. Passing those bytes to parseValueBounds() gives the position's value bounds. Returns an
// error if the batch file is too small to hold the header and the index.
func locateIndexEntries(
	fileSize uint64,
	// The number of keys in the batch.
	keyCount uint64,
	// The value's position in the batch file, 0 for the batch's first key. Must be below keyCount.
	position uint64,
) (offset uint64, length uint64, err error) {
	if fileSize < batchHeaderSize || (fileSize-batchHeaderSize)/indexEntrySize < keyCount {
		return 0, 0, fmt.Errorf(
			"the batch file is %d bytes, too few to hold the header and an index of %d entries",
			fileSize, keyCount)
	}
	indexStart := fileSize - keyCount*indexEntrySize
	if position == 0 {
		return indexStart, indexEntrySize, nil
	}
	return indexStart + (position-1)*indexEntrySize, 2 * indexEntrySize, nil
}

// Returns the bounds of the length and bytes of the value at the provided position, in a batch file of the provided
// size. Returns an error if the batch file holds no value at the position, or if the index entries point outside the
// values section.
func parseValueBounds(
	// The bytes at the location locateIndexEntries() returns.
	entries []byte,
	fileSize uint64,
	// The number of keys in the batch.
	keyCount uint64,
	// The value's position in the batch file, 0 for the batch's first key.
	position uint64,
) (start uint64, end uint64, err error) {
	start = batchHeaderSize
	end = binary.BigEndian.Uint64(entries[0:indexEntrySize])
	if position > 0 {
		start = end
		end = binary.BigEndian.Uint64(entries[indexEntrySize : 2*indexEntrySize])
	}
	if end == 0 {
		return 0, 0, fmt.Errorf("the batch file holds no value at position %d", position)
	}
	indexStart := fileSize - keyCount*indexEntrySize
	if start < batchHeaderSize || end < start || end-start < lengthPrefixSize || end > indexStart {
		return 0, 0, fmt.Errorf("the index gives the value at position %d the bounds [%d, %d), which do not "+
			"fit the first %d bytes of the batch file", position, start, end, indexStart)
	}
	return start, end, nil
}

// Returns the stored value from the provided bytes. Returns an error if the value's length disagrees with the number of
// bytes that follow it, or exceeds maxStoredSize.
func parseValue(
	// A value's length followed by the value, as parseValueBounds() bounds them.
	lengthAndValue []byte,
	// The most bytes a value may take as stored, or 0 for no limit.
	maxStoredSize uint64,
) ([]byte, error) {
	if len(lengthAndValue) < lengthPrefixSize {
		return nil, fmt.Errorf("%d bytes are too few to hold a value's stored length", len(lengthAndValue))
	}
	length := binary.BigEndian.Uint64(lengthAndValue[:lengthPrefixSize])
	extent := uint64(len(lengthAndValue)) - lengthPrefixSize
	if length != extent {
		return nil, fmt.Errorf("the value's stored length is %d, but the index gives it %d bytes",
			length, extent)
	}
	if err := checkValueSize(length, maxStoredSize); err != nil {
		return nil, fmt.Errorf("check the value's stored length: %w", err)
	}
	return lengthAndValue[lengthPrefixSize:], nil
}

// Returns the value stored as the provided bytes with the provided compression. Returns an error if the compression is
// unsupported, the bytes do not decompress, or the value is larger than maxValueSize.
func decompressValue(
	// Decompresses zstd values.
	decoder *zstd.Decoder,
	compression lakecommon.CompressionSchema,
	stored []byte,
	// The largest value, in bytes, accepted. 0 accepts any size.
	maxValueSize uint64,
) ([]byte, error) {
	var value []byte
	switch compression {
	case lakecommon.CompressionNone:
		value = stored
	case lakecommon.CompressionZstd:
		var err error
		value, err = decoder.DecodeAll(stored, nil)
		if err != nil {
			return nil, fmt.Errorf("decompress value: %w", err)
		}
	default:
		return nil, fmt.Errorf("unsupported compression %d", compression)
	}
	if err := lakecommon.CheckValueSize(uint64(len(value)), maxValueSize); err != nil {
		return nil, fmt.Errorf("check the decoded value: %w", err)
	}
	return value, nil
}

// Returns an error if a value of the provided length, as stored, exceeds maxStoredSize. A maxStoredSize of 0 allows any
// length.
func checkValueSize(length uint64, maxStoredSize uint64) error {
	if maxStoredSize != 0 && length > maxStoredSize {
		return fmt.Errorf("the stored value is %d bytes, larger than the limit of %d", length, maxStoredSize)
	}
	return nil
}
