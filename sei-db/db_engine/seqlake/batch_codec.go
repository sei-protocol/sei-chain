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
//   4     compression
//                                                                -- values --
//   8     length of value 0
//   *     value 0, compressed with the header's compression
//   8     length of value 1
//   *     value 1
//   ...   ...
//   8     length of value N
//   *     value N
//
// The last value ends at the end of the batch file. A partial batch file has the same layout, holding the values of
// the batch's first keys only.

// batchFormatVersion is the version field of the header.
const batchFormatVersion uint32 = 1

// batchHeaderSize is the number of bytes in the header: the version and compression fields.
const batchHeaderSize = 4 + 4

// lengthPrefixSize is the number of bytes in front of each value, which hold that value's length.
const lengthPrefixSize = 8

// Returns the header of a batch file whose values are stored with the provided compression, version first.
func serializeBatchHeader(compression lakecommon.CompressionSchema) []byte {
	data := make([]byte, batchHeaderSize)
	binary.BigEndian.PutUint32(data[0:4], batchFormatVersion)
	binary.BigEndian.PutUint32(data[4:8], uint32(compression))
	return data
}

// Parses the header at the start of a batch file and returns the compression of its values. Returns an error if the
// version or the compression is one this code cannot read.
func parseBatchHeader(
	// The start of the batch file: at least batchHeaderSize bytes.
	data []byte,
) (lakecommon.CompressionSchema, error) {
	version := binary.BigEndian.Uint32(data[0:4])
	if version != batchFormatVersion {
		return 0, fmt.Errorf("unsupported batch file version %d", version)
	}
	compression := lakecommon.CompressionSchema(binary.BigEndian.Uint32(data[4:8]))
	if err := compression.Validate(); err != nil {
		return 0, fmt.Errorf("invalid compression: %w", err)
	}
	return compression, nil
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
