package seqlake

import (
	"errors"
	"fmt"
	"net/url"
	"path/filepath"
	"time"

	"github.com/sei-protocol/sei-chain/sei-db/db_engine/seqlake/lakecommon"
	"gocloud.dev/blob/fileblob"
)

// DataLakeConfig configures a store opened by NewDataLakeWriter() or OpenDataLakeReader().
type DataLakeConfig struct {
	// Whether the store is in use. When false, the rest of the config is not validated, and opening the store,
	// listing its bucket or rolling it back fails.
	Enabled bool

	// The Go CDK URL of the bucket holding the store's batch files, such as s3://my-bucket. Several stores may
	// share a bucket, each keeping its batch files under its own name.
	BucketURL string

	// The number of keys each batch file holds. It may change between opens of a store, taking effect from the
	// first batch the store starts after opening.
	BatchSize uint64

	// The minimum time between the starts of metadata writes made while the store's metadata has changed. The
	// metadata writes that Close() requires do not wait for it.
	MetadataWriteInterval time.Duration

	// The maximum number of values waiting to be written into a batch file, and of values put again waiting to be
	// compared with the stored ones. Callers block while it is reached.
	WorkBufferSize int

	// The maximum number of requests waiting for the control loop. Callers block while it is reached.
	RequestBufferSize int

	// The number of decoded values an iterator holds ready ahead of its position.
	IteratorQueueSize int

	// The compression of the batch files the store writes. The store reads a batch file whatever its compression.
	Compression lakecommon.CompressionSchema

	// The largest value, in bytes, the store writes or reads. 0 disables the limit.
	MaxValueSize uint64

	// Configures the zstd compression and decompression of values.
	Zstd lakecommon.ZstdConfig
}

// DefaultDataLakeConfig returns the default configuration of a store opened by NewDataLakeWriter() or
// OpenDataLakeReader().
func DefaultDataLakeConfig() DataLakeConfig {
	return DataLakeConfig{
		Enabled:               true,
		BatchSize:             128,
		MetadataWriteInterval: time.Second,
		WorkBufferSize:        64,
		RequestBufferSize:     64,
		IteratorQueueSize:     8,
		Compression:           lakecommon.CompressionZstd,
		MaxValueSize:          128 << 20, // 128 MiB
		Zstd:                  lakecommon.DefaultZstdConfig(),
	}
}

// Returns a configuration for tests that keeps the store's batch files in the provided directory.
func DefaultTestDataLakeConfig(dir string) DataLakeConfig {
	config := DefaultDataLakeConfig()
	config.BucketURL = (&url.URL{Scheme: fileblob.Scheme, Path: filepath.ToSlash(dir)}).String()
	config.BatchSize = 1
	config.MetadataWriteInterval = 5 * time.Millisecond
	config.WorkBufferSize = 64
	config.RequestBufferSize = 64
	config.IteratorQueueSize = 3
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
	if c.MetadataWriteInterval <= 0 {
		return fmt.Errorf("metadata write interval must be positive, got %s", c.MetadataWriteInterval)
	}
	if c.WorkBufferSize <= 0 {
		return fmt.Errorf("work buffer size must be positive, got %d", c.WorkBufferSize)
	}
	if c.RequestBufferSize <= 0 {
		return fmt.Errorf("request buffer size must be positive, got %d", c.RequestBufferSize)
	}
	if c.IteratorQueueSize <= 0 {
		return fmt.Errorf("iterator queue size must be positive, got %d", c.IteratorQueueSize)
	}
	if err := c.Compression.Validate(); err != nil {
		return fmt.Errorf("invalid compression: %w", err)
	}
	// Checked whatever the compression, since the store reads zstd-compressed values whatever compression it
	// writes.
	if err := c.Zstd.Validate(); err != nil {
		return fmt.Errorf("invalid zstd config: %w", err)
	}
	return nil
}
