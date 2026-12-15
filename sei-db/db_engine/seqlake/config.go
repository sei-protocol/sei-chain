package seqlake

import (
	"errors"
	"fmt"
	"net/url"
	"path/filepath"
	"time"

	"gocloud.dev/blob/fileblob"
)

// DataLakeConfig configures a store opened by NewDataLakeWriter() or OpenDataLakeReader().
type DataLakeConfig struct {
	// Whether the store is in use. When false, the rest of the config is not validated, and opening the store,
	// listing its bucket or rolling it back fails.
	Enabled bool

	// The Go CDK URL of the bucket holding the store's objects, such as s3://my-bucket. Several stores may share a
	// bucket, each keeping its objects under its own name.
	BucketURL string

	// The number of keys each object holds. A store records every change of it, and starts a new value at the
	// first batch after the store opens.
	BatchSize uint64

	// The number of uncompressed bytes after which an object's current frame of values ends and a new one starts.
	// Bounds the memory a write or a read of one object holds. Larger frames compress better.
	FrameSize uint64

	// The minimum time between the starts of metadata writes made while the store's metadata has changed. The
	// metadata writes that Close() requires do not wait for it.
	MetadataWriteInterval time.Duration

	// The number of goroutines deleting objects and writing metadata.
	WriterCount int

	// The number of goroutines opening objects for reading.
	ReaderCount int

	// The maximum number of deletes and metadata writes waiting for a writer goroutine, and of values waiting to be
	// written into an object. Callers block while it is reached.
	WorkBufferSize int

	// The maximum number of requests waiting for the control loop. Callers block while it is reached.
	RequestBufferSize int

	// The maximum number of deletes the control loop hands to the writer each time it wakes. Must be greater than
	// 1.
	DeletesPerCycle int

	// How long to wait before retrying a backing store operation that failed with a transient error.
	RetryBackoff time.Duration

	// If true, an operation that fails with a transient error is retried until it succeeds.
	InfiniteRetries bool

	// The number of times an operation may be retried before it fails, when InfiniteRetries is false.
	MaxRetries int

	// The number of decoded values a prefetching iterator holds ready ahead of its position.
	PrefetchDepth int

	// The compression of the objects the store writes. The store reads an object whatever its compression.
	Compression CompressionSchema

	// The largest value, in bytes, the store writes or reads. 0 disables the limit.
	MaxValueSize uint64

	// Configures the zstd compression and decompression of frames.
	Zstd ZstdConfig
}

// DefaultDataLakeConfig returns the default configuration of a store opened by NewDataLakeWriter() or
// OpenDataLakeReader().
func DefaultDataLakeConfig() DataLakeConfig {
	return DataLakeConfig{
		Enabled:               true,
		BatchSize:             128,
		FrameSize:             128 << 20, // 128 MiB
		MetadataWriteInterval: time.Second,
		WriterCount:           16,
		ReaderCount:           16,
		WorkBufferSize:        64,
		RequestBufferSize:     64,
		DeletesPerCycle:       8,
		RetryBackoff:          time.Second,
		InfiniteRetries:       false,
		MaxRetries:            64,
		PrefetchDepth:         8,
		Compression:           CompressionZstd,
		MaxValueSize:          128 << 20, // 128 MiB
		Zstd:                  DefaultZstdConfig(),
	}
}

// Returns a configuration for tests that keeps the store's objects in the provided directory.
func DefaultTestDataLakeConfig(dir string) DataLakeConfig {
	config := DefaultDataLakeConfig()
	config.BucketURL = (&url.URL{Scheme: fileblob.Scheme, Path: filepath.ToSlash(dir)}).String()
	config.BatchSize = 1
	config.FrameSize = 64
	config.MetadataWriteInterval = 5 * time.Millisecond
	config.WriterCount = 4
	config.ReaderCount = 4
	config.WorkBufferSize = 64
	config.RequestBufferSize = 64
	config.DeletesPerCycle = 2
	config.RetryBackoff = time.Millisecond
	config.PrefetchDepth = 3
	return config
}

// Validate returns an error if the configuration is unusable. A disabled configuration is always valid.
func (c DataLakeConfig) Validate() error {
	if !c.Enabled {
		return nil
	}
	if c.BucketURL == "" {
		return errors.New("bucket URL must be set")
	}
	if c.BatchSize == 0 {
		return errors.New("batch size must be positive")
	}
	if c.FrameSize == 0 {
		return errors.New("frame size must be positive")
	}
	if c.MetadataWriteInterval <= 0 {
		return fmt.Errorf("metadata write interval must be positive, got %s", c.MetadataWriteInterval)
	}
	if c.WriterCount <= 0 {
		return fmt.Errorf("writer count must be positive, got %d", c.WriterCount)
	}
	if c.ReaderCount <= 0 {
		return fmt.Errorf("reader count must be positive, got %d", c.ReaderCount)
	}
	if c.WorkBufferSize <= 0 {
		return fmt.Errorf("work buffer size must be positive, got %d", c.WorkBufferSize)
	}
	if c.RequestBufferSize <= 0 {
		return fmt.Errorf("request buffer size must be positive, got %d", c.RequestBufferSize)
	}
	if c.DeletesPerCycle <= 1 {
		return fmt.Errorf("deletes per cycle must be greater than 1, got %d", c.DeletesPerCycle)
	}
	if c.RetryBackoff < 0 {
		return fmt.Errorf("retry backoff must not be negative, got %s", c.RetryBackoff)
	}
	if c.MaxRetries < 0 {
		return fmt.Errorf("max retries must not be negative, got %d", c.MaxRetries)
	}
	if c.PrefetchDepth <= 0 {
		return fmt.Errorf("prefetch depth must be positive, got %d", c.PrefetchDepth)
	}
	if err := c.Compression.Validate(); err != nil {
		return fmt.Errorf("invalid compression: %w", err)
	}
	// Checked whatever the compression, since the store reads zstd frames whatever compression it writes.
	if err := c.Zstd.Validate(); err != nil {
		return fmt.Errorf("invalid zstd config: %w", err)
	}
	return nil
}

// mayRetry reports whether an operation already retried retries times may be retried again.
func (c DataLakeConfig) mayRetry(retries int) bool {
	return c.InfiniteRetries || retries < c.MaxRetries
}
