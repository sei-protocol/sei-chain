package lakecommon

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
	if c.MaxDecoderWindowSize < c.WindowSize || c.MaxDecoderWindowSize > zstd.MaxWindowSize {
		return fmt.Errorf("zstd max decoder window size must be between the window size %d and %d, got %d",
			c.WindowSize, zstd.MaxWindowSize, c.MaxDecoderWindowSize)
	}
	return nil
}

// EncoderOptions returns the options of an encoder that compresses one value at a time.
func (c ZstdConfig) EncoderOptions() []zstd.EOption {
	return []zstd.EOption{
		zstd.WithEncoderLevel(c.Level),
		zstd.WithWindowSize(c.WindowSize),
		zstd.WithEncoderCRC(c.Checksum),
		zstd.WithLowerEncoderMem(c.LowMemory),
		zstd.WithEncoderConcurrency(1),
	}
}

// DecoderOptions returns the options of a decoder that refuses a value whose window is larger than
// MaxDecoderWindowSize, with zstd's default concurrency. When maxDecodedSize is not 0, the decoder stops before
// decompressing more than the larger of maxDecodedSize and MaxDecoderWindowSize, so the caller still checks the
// decoded size itself.
func (c ZstdConfig) DecoderOptions(maxDecodedSize uint64) []zstd.DOption {
	maxWindowSize := uint64(c.MaxDecoderWindowSize) //nolint:gosec // validated positive
	options := []zstd.DOption{
		zstd.WithDecoderMaxWindow(maxWindowSize),
	}
	if maxDecodedSize != 0 {
		// zstd lowers its window limit to its decompressed size limit, which would refuse a small frame whose
		// frame declares a larger window.
		options = append(options, zstd.WithDecoderMaxMemory(max(maxDecodedSize, maxWindowSize)))
	}
	return options
}
