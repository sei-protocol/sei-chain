// Package lakecommon holds the code shared by the sequential and sparse data lake stores.
package lakecommon

import (
	"fmt"
	"math"

	"github.com/klauspost/compress/zstd"
)

// CompressionNone is the compression schema of values stored as is.
const CompressionNone CompressionSchema = 0

// CompressionZstd is the compression schema of values each stored as one zstd frame.
const CompressionZstd CompressionSchema = 1

// zstdMaxFrameOverhead is the most bytes a zstd frame adds besides its blocks: the largest frame header and a
// checksum.
const zstdMaxFrameOverhead = 18 + 4

// zstdBlockHeaderSize is the length of a zstd block header.
const zstdBlockHeaderSize = 3

// CompressionSchema is the compression applied to a stored value.
type CompressionSchema uint32

// Validate returns an error unless this version reads and writes values compressed with the schema.
func (c CompressionSchema) Validate() error {
	switch c {
	case CompressionNone, CompressionZstd:
		return nil
	default:
		return fmt.Errorf("unsupported compression schema %d", c)
	}
}

// CheckValueSize returns an error if a value of the provided size is larger than maxValueSize. A maxValueSize of 0
// allows any size.
func CheckValueSize(size uint64, maxValueSize uint64) error {
	if maxValueSize != 0 && size > maxValueSize {
		return fmt.Errorf("value is %d bytes, larger than the limit of %d", size, maxValueSize)
	}
	return nil
}

// MaxStoredValueSize returns the most bytes a value of at most maxValueSize bytes takes stored, whatever its
// compression. It returns 0, meaning no limit, when maxValueSize is 0.
func MaxStoredValueSize(maxValueSize uint64) uint64 {
	if maxValueSize == 0 {
		return 0
	}
	// Encoders made with ZstdConfig.EncoderOptions() write each value as one zstd frame, store a block raw unless
	// compressing it saves space, and fill every block but the last, and a block is never smaller than the smallest
	// zstd window. So each block adds at most its header.
	blocks := maxValueSize/zstd.MinWindowSize + 1
	overhead := zstdMaxFrameOverhead + blocks*zstdBlockHeaderSize
	if maxValueSize > math.MaxUint64-overhead {
		return math.MaxUint64
	}
	return maxValueSize + overhead
}
