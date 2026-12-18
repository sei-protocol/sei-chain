package seqlake

import (
	"fmt"
	"math"

	"github.com/klauspost/compress/zstd"

	"github.com/sei-protocol/sei-chain/sei-db/common/threading"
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

// valueCodec compresses and decompresses the values of batch objects on a pool. It is goroutine safe.
type valueCodec struct {
	// The compression of the values the store writes.
	compression CompressionSchema

	// The largest value the codec decompresses, or 0 for no limit.
	maxValueSize uint64

	// Runs each compression and decompression.
	pool threading.Pool

	// Compresses values.
	encoder *zstd.Encoder

	// Decompresses values, refusing one larger than maxValueSize.
	decoder *zstd.Decoder
}

// CompressionSchema is the compression applied to the values of a batch object.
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

// Returns a codec that compresses and decompresses values as the provided config specifies.
func newValueCodec(
	config DataLakeConfig,
	// Runs the codec's compression and decompression. Must stay open while the codec is in use.
	pool threading.Pool,
) (*valueCodec, error) {
	concurrency := config.Zstd.Concurrency
	encoder, err := zstd.NewWriter(nil, config.Zstd.encoderOptions(concurrency)...)
	if err != nil {
		return nil, fmt.Errorf("create the zstd encoder: %w", err)
	}
	decoder, err := zstd.NewReader(nil, config.Zstd.decoderOptions(concurrency, config.MaxValueSize)...)
	if err != nil {
		return nil, fmt.Errorf("create the zstd decoder: %w", err)
	}
	return &valueCodec{
		compression:  config.Compression,
		maxValueSize: config.MaxValueSize,
		pool:         pool,
		encoder:      encoder,
		decoder:      decoder,
	}, nil
}

// Compression returns the compression of the values the store writes.
func (c *valueCodec) Compression() CompressionSchema {
	return c.compression
}

// MaxStoredValueSize returns the most bytes a stored value may take, or 0 for no limit.
func (c *valueCodec) MaxStoredValueSize() uint64 {
	return maxStoredValueSize(c.maxValueSize)
}

// Returns the provided value as stored with the provided compression.
func (c *valueCodec) Compress(compression CompressionSchema, value []byte) []byte {
	if compression == CompressionNone {
		return value
	}
	var stored []byte
	done := make(chan struct{})
	c.pool.Submit(func() {
		defer close(done)
		stored = c.encoder.EncodeAll(value, make([]byte, 0, len(value)/2))
	})
	<-done
	return stored
}

// Returns the value stored as the provided bytes with the provided compression.
func (c *valueCodec) Decompress(compression CompressionSchema, stored []byte) ([]byte, error) {
	value := stored
	if compression == CompressionZstd {
		var err error
		done := make(chan struct{})
		c.pool.Submit(func() {
			defer close(done)
			value, err = c.decoder.DecodeAll(stored, nil)
		})
		<-done
		if err != nil {
			return nil, fmt.Errorf("decompress value: %w", err)
		}
	}
	if err := checkValueSize(uint64(len(value)), c.maxValueSize); err != nil {
		return nil, fmt.Errorf("decompress value: %w", err)
	}
	return value, nil
}

// Returns an error if a value of the provided size is larger than maxValueSize. A maxValueSize of 0 allows any size.
func checkValueSize(size uint64, maxValueSize uint64) error {
	if maxValueSize != 0 && size > maxValueSize {
		return fmt.Errorf("value is %d bytes, larger than the limit of %d", size, maxValueSize)
	}
	return nil
}

// maxStoredValueSize returns the most bytes a value of at most maxValueSize bytes takes stored, whatever its
// compression. It returns 0, meaning no limit, when maxValueSize is 0.
func maxStoredValueSize(maxValueSize uint64) uint64 {
	if maxValueSize == 0 {
		return 0
	}
	// The zstd encoders this package makes write each value as one zstd frame, store a block raw unless compressing
	// it saves space, and fill every block but the last, and a block is never smaller than the smallest zstd
	// window. So each block adds at most its header.
	blocks := maxValueSize/zstd.MinWindowSize + 1
	overhead := zstdMaxFrameOverhead + blocks*zstdBlockHeaderSize
	if maxValueSize > math.MaxUint64-overhead {
		return math.MaxUint64
	}
	return maxValueSize + overhead
}
