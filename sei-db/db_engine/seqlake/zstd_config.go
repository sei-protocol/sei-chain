package seqlake

import (
	"fmt"

	"github.com/klauspost/compress/zstd"
)

// ZstdConfig configures the zstd compression of a data lake store's values, each compressed as one zstd frame.
type ZstdConfig struct {
	// The compression level of the values the store writes.
	Level zstd.EncoderLevel

	// The window size, in bytes, of the values the store writes. Must be a power of two between 1 KiB and 512 MiB.
	WindowSize int

	// Whether the values the store writes carry a checksum of their decompressed bytes.
	Checksum bool

	// Whether the encoder trades speed for less memory.
	LowMemory bool

	// The number of values the store compresses, and that it decompresses, at once. Bounds the memory the
	// store's encoder and decoder keep. Must be positive.
	Concurrency int

	// The largest window, in bytes, of the values the store reads. A value with a larger window fails to read
	// before memory is allocated for it. Must be between WindowSize and 512 MiB.
	MaxDecoderWindowSize int
}

// DefaultZstdConfig returns the default configuration of zstd compression.
func DefaultZstdConfig() ZstdConfig {
	return ZstdConfig{
		Level:                zstd.SpeedFastest,
		WindowSize:           4 << 20, // 4 MiB
		Checksum:             true,
		LowMemory:            false,
		Concurrency:          4,
		MaxDecoderWindowSize: 8 << 20, // 8 MiB
	}
}

// Validate returns an error if the configuration is unusable.
func (c ZstdConfig) Validate() error {
	if c.Level < zstd.SpeedFastest || c.Level > zstd.SpeedBestCompression {
		return fmt.Errorf("unknown zstd level %d", c.Level)
	}
	isPowerOfTwo := c.WindowSize&(c.WindowSize-1) == 0
	if c.WindowSize < zstd.MinWindowSize || c.WindowSize > zstd.MaxWindowSize || !isPowerOfTwo {
		return fmt.Errorf("zstd window size must be a power of two between %d and %d, got %d",
			zstd.MinWindowSize, zstd.MaxWindowSize, c.WindowSize)
	}
	if c.Concurrency <= 0 {
		return fmt.Errorf("zstd concurrency must be positive, got %d", c.Concurrency)
	}
	if c.MaxDecoderWindowSize < c.WindowSize || c.MaxDecoderWindowSize > zstd.MaxWindowSize {
		return fmt.Errorf("zstd max decoder window size must be between the window size %d and %d, got %d",
			c.WindowSize, zstd.MaxWindowSize, c.MaxDecoderWindowSize)
	}
	return nil
}

// encoderOptions returns the options of an encoder that compresses up to concurrency values at once.
func (c ZstdConfig) encoderOptions(concurrency int) []zstd.EOption {
	return []zstd.EOption{
		zstd.WithEncoderLevel(c.Level),
		zstd.WithWindowSize(c.WindowSize),
		zstd.WithEncoderCRC(c.Checksum),
		zstd.WithLowerEncoderMem(c.LowMemory),
		zstd.WithEncoderConcurrency(concurrency),
	}
}

// decoderOptions returns the options of a decoder that decompresses up to concurrency values at once. When
// maxDecodedSize is not 0, the decoder stops before decompressing more than the larger of maxDecodedSize and
// MaxDecoderWindowSize, so the caller still checks the decoded size itself.
func (c ZstdConfig) decoderOptions(concurrency int, maxDecodedSize uint64) []zstd.DOption {
	maxWindowSize := uint64(c.MaxDecoderWindowSize) //nolint:gosec // validated positive
	options := []zstd.DOption{
		zstd.WithDecoderConcurrency(concurrency),
		zstd.WithDecoderMaxWindow(maxWindowSize),
	}
	if maxDecodedSize != 0 {
		// zstd lowers its window limit to its decompressed size limit, which would refuse a small frame whose
		// frame declares a larger window.
		options = append(options, zstd.WithDecoderMaxMemory(max(maxDecodedSize, maxWindowSize)))
	}
	return options
}
