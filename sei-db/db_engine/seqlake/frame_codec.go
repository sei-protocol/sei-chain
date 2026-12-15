package seqlake

import (
	"encoding/binary"
	"fmt"
	"math"

	"github.com/klauspost/compress/zstd"

	"github.com/sei-protocol/sei-chain/sei-db/common/threading"
)

// CompressionNone is the compression schema of frames stored as is.
const CompressionNone CompressionSchema = 0

// CompressionZstd is the compression schema of frames each stored as one zstd frame.
const CompressionZstd CompressionSchema = 1

// frameLengthSize is the length of the stored length that precedes each frame in a batch object.
const frameLengthSize = 8

// entryLengthSize is the length of the value length that precedes each value in a frame.
const entryLengthSize = 8

// zstdMaxFrameOverhead is the most bytes a zstd frame adds besides its blocks: the largest frame header and a
// checksum.
const zstdMaxFrameOverhead = 18 + 4

// zstdBlockHeaderSize is the length of a zstd block header.
const zstdBlockHeaderSize = 3

// frameCodec compresses and decompresses the frames of batch objects on a pool. It is goroutine safe.
type frameCodec struct {
	// The compression of the frames the store writes.
	compression CompressionSchema

	// The most uncompressed bytes a frame may hold, or 0 for no limit.
	maxFrameSize uint64

	// The largest value a frame may hold, or 0 for no limit.
	maxValueSize uint64

	// Runs each compression and decompression.
	pool threading.Pool

	// Compresses frames.
	encoder *zstd.Encoder

	// Decompresses frames, refusing one larger than maxFrameSize.
	decoder *zstd.Decoder
}

// CompressionSchema is the compression applied to the frames of a batch object.
type CompressionSchema uint32

// Validate returns an error unless this version reads and writes frames compressed with the schema.
func (c CompressionSchema) Validate() error {
	switch c {
	case CompressionNone, CompressionZstd:
		return nil
	default:
		return fmt.Errorf("unsupported compression schema %d", c)
	}
}

// Returns a codec that compresses and decompresses frames as the provided config specifies.
func newFrameCodec(
	config DataLakeConfig,
	// Runs the codec's compression and decompression. Must stay open while the codec is in use.
	pool threading.Pool,
) (*frameCodec, error) {
	concurrency := config.Zstd.Concurrency
	encoder, err := zstd.NewWriter(nil, config.Zstd.encoderOptions(concurrency)...)
	if err != nil {
		return nil, fmt.Errorf("create the zstd encoder: %w", err)
	}
	frameLimit := maxFrameSize(config)
	decoder, err := zstd.NewReader(nil, config.Zstd.decoderOptions(concurrency, frameLimit)...)
	if err != nil {
		return nil, fmt.Errorf("create the zstd decoder: %w", err)
	}
	return &frameCodec{
		compression:  config.Compression,
		maxFrameSize: frameLimit,
		maxValueSize: config.MaxValueSize,
		pool:         pool,
		encoder:      encoder,
		decoder:      decoder,
	}, nil
}

// Compression returns the compression of the frames the store writes.
func (c *frameCodec) Compression() CompressionSchema {
	return c.compression
}

// MaxStoredFrameSize returns the most bytes a stored frame may take, or 0 for no limit.
func (c *frameCodec) MaxStoredFrameSize() uint64 {
	return maxStoredFrameSize(c.maxFrameSize)
}

// Returns the provided frame, a frame's uncompressed entries, as stored with the provided compression.
func (c *frameCodec) Compress(compression CompressionSchema, frame []byte) []byte {
	if compression == CompressionNone {
		return frame
	}
	var stored []byte
	done := make(chan struct{})
	c.pool.Submit(func() {
		defer close(done)
		stored = c.encoder.EncodeAll(frame, make([]byte, 0, len(frame)/2))
	})
	<-done
	return stored
}

// Returns, in order, the values of a frame stored as the provided bytes with the provided compression.
func (c *frameCodec) Decompress(compression CompressionSchema, stored []byte) ([][]byte, error) {
	frame := stored
	if compression == CompressionZstd {
		var err error
		done := make(chan struct{})
		c.pool.Submit(func() {
			defer close(done)
			frame, err = c.decoder.DecodeAll(stored, nil)
		})
		<-done
		if err != nil {
			return nil, fmt.Errorf("decompress frame: %w", err)
		}
	}
	if c.maxFrameSize != 0 && uint64(len(frame)) > c.maxFrameSize {
		return nil, fmt.Errorf("frame is %d bytes, larger than the limit of %d", len(frame), c.maxFrameSize)
	}
	values, err := parseFrameValues(frame, c.maxValueSize)
	if err != nil {
		return nil, fmt.Errorf("parse frame: %w", err)
	}
	return values, nil
}

// parseFrameValues returns the values a frame's uncompressed entries hold, each sharing frame's memory. A frame holds
// at least one value.
func parseFrameValues(frame []byte, maxValueSize uint64) ([][]byte, error) {
	var values [][]byte
	for offset := uint64(0); offset < uint64(len(frame)); {
		if uint64(len(frame))-offset < entryLengthSize {
			return nil, fmt.Errorf("frame ends inside the length of value %d", len(values))
		}
		length := binary.BigEndian.Uint64(frame[offset : offset+entryLengthSize])
		offset += entryLengthSize
		if err := checkValueSize(length, maxValueSize); err != nil {
			return nil, fmt.Errorf("value %d: %w", len(values), err)
		}
		if length > uint64(len(frame))-offset {
			return nil, fmt.Errorf("value %d is %d bytes, but the frame holds only %d more",
				len(values), length, uint64(len(frame))-offset)
		}
		values = append(values, frame[offset:offset+length:offset+length])
		offset += length
	}
	if len(values) == 0 {
		return nil, fmt.Errorf("frame holds no value")
	}
	return values, nil
}

// Returns an error if a value of the provided size is larger than maxValueSize. A maxValueSize of 0 allows any size.
func checkValueSize(size uint64, maxValueSize uint64) error {
	if maxValueSize != 0 && size > maxValueSize {
		return fmt.Errorf("value is %d bytes, larger than the limit of %d", size, maxValueSize)
	}
	return nil
}

// Returns the most uncompressed bytes a frame written with the provided config holds, or 0, meaning no limit, when the
// config allows values of any size. A frame ends once it reaches the frame size, so it overshoots by at most one entry.
func maxFrameSize(config DataLakeConfig) uint64 {
	if config.MaxValueSize == 0 {
		return 0
	}
	if config.MaxValueSize > math.MaxUint64-config.FrameSize-entryLengthSize {
		return math.MaxUint64
	}
	return config.FrameSize + entryLengthSize + config.MaxValueSize
}

// maxStoredFrameSize returns the most bytes a frame of at most frameSize uncompressed bytes takes stored, whatever its
// compression. It returns 0, meaning no limit, when frameSize is 0.
func maxStoredFrameSize(frameSize uint64) uint64 {
	if frameSize == 0 {
		return 0
	}
	// The zstd encoders this package makes write each frame as one zstd frame, store a block raw unless compressing
	// it saves space, and fill every block but the last, and a block is never smaller than the smallest zstd
	// window. So each block adds at most its header.
	blocks := frameSize/zstd.MinWindowSize + 1
	overhead := zstdMaxFrameOverhead + blocks*zstdBlockHeaderSize
	if frameSize > math.MaxUint64-overhead {
		return math.MaxUint64
	}
	return frameSize + overhead
}
