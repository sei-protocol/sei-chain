package cdkdatalake

import (
	"encoding/binary"
	"fmt"
	"io"
	"math"

	"github.com/klauspost/compress/zstd"
)

// DataSerializationSchema is the serialization schema of a data object.
type DataSerializationSchema uint32

// CurrentDataSerializationSchema is the serialization schema of the data objects this code writes.
const CurrentDataSerializationSchema DataSerializationSchema = 1

// CompressionSchema is the compression applied to the value a data object holds.
type CompressionSchema uint32

// CompressionNone is the compression schema of a value stored as is.
const CompressionNone CompressionSchema = 0

// CompressionZstd is the compression schema of a value stored as a zstd stream.
const CompressionZstd CompressionSchema = 1

// DataObjectHeaderSize is the length of a data object's header: the serialization schema followed by the compression
// schema.
const DataObjectHeaderSize = 4 + 4

// zstdMaxFrameOverhead is the most bytes a zstd frame adds besides its blocks: the largest frame header and a
// checksum.
const zstdMaxFrameOverhead = 18 + 4

// zstdBlockHeaderSize is the length of a zstd block header.
const zstdBlockHeaderSize = 3

// Validate returns an error unless this version reads and writes values compressed with the schema.
func (c CompressionSchema) Validate() error {
	switch c {
	case CompressionNone, CompressionZstd:
		return nil
	default:
		return fmt.Errorf("unsupported compression schema %d", c)
	}
}

// readDataObjectHeader reads and checks the header at the start of a data object, leaving reader at the first byte
// of the stored value. It returns the compression of the value.
func readDataObjectHeader(reader io.Reader) (CompressionSchema, error) {
	header := make([]byte, DataObjectHeaderSize)
	if _, err := io.ReadFull(reader, header); err != nil {
		return 0, fmt.Errorf("read data object header: %w", err)
	}
	compression, err := parseDataObjectHeader(header)
	if err != nil {
		return 0, fmt.Errorf("invalid data object header: %w", err)
	}
	return compression, nil
}

// serializeDataObjectHeader returns the header of a data object written by this version whose value is compressed
// with compression.
func serializeDataObjectHeader(compression CompressionSchema) []byte {
	header := make([]byte, DataObjectHeaderSize)
	binary.BigEndian.PutUint32(header[0:4], uint32(CurrentDataSerializationSchema))
	binary.BigEndian.PutUint32(header[4:8], uint32(compression))
	return header
}

// parseDataObjectHeader returns the compression of the value held by a data object with header, or an error unless
// this version can read the object.
func parseDataObjectHeader(header []byte) (CompressionSchema, error) {
	schema := DataSerializationSchema(binary.BigEndian.Uint32(header[0:4]))
	if schema != CurrentDataSerializationSchema {
		return 0, fmt.Errorf("unsupported data serialization schema %d", schema)
	}
	compression := CompressionSchema(binary.BigEndian.Uint32(header[4:8]))
	if err := compression.Validate(); err != nil {
		return 0, fmt.Errorf("invalid compression: %w", err)
	}
	return compression, nil
}

// checkValueSize returns an error if a value of size bytes is larger than maxValueSize. A maxValueSize of 0 allows any
// size.
func checkValueSize(size uint64, maxValueSize uint64) error {
	if maxValueSize != 0 && size > maxValueSize {
		return fmt.Errorf("value is %d bytes, larger than the limit of %d", size, maxValueSize)
	}
	return nil
}

// maxStoredValueSize returns the most bytes a data object written by this package uses to store a value of at most
// maxValueSize bytes, whatever its compression. It returns 0, meaning no limit, when maxValueSize is 0.
func maxStoredValueSize(maxValueSize uint64) uint64 {
	if maxValueSize == 0 {
		return 0
	}
	// The zstd encoders this package makes write each value as one frame, store a block raw unless compressing it
	// saves space, and fill every block but the last, and a block is never smaller than the smallest zstd window.
	// So each block adds at most its header.
	blocks := maxValueSize/zstd.MinWindowSize + 1
	overhead := zstdMaxFrameOverhead + blocks*zstdBlockHeaderSize
	if maxValueSize > math.MaxUint64-overhead {
		return math.MaxUint64
	}
	return maxValueSize + overhead
}

// maxDataObjectSize returns the most bytes a data object written by this package uses to hold a value of at most
// maxValueSize bytes. It returns 0, meaning no limit, when maxValueSize is 0.
func maxDataObjectSize(maxValueSize uint64) uint64 {
	stored := maxStoredValueSize(maxValueSize)
	if stored == 0 {
		return 0
	}
	if stored > math.MaxUint64-DataObjectHeaderSize {
		return math.MaxUint64
	}
	return DataObjectHeaderSize + stored
}
