package sparselake

import (
	"errors"
	"fmt"
	"net/url"
	"path/filepath"
	"time"

	"github.com/sei-protocol/sei-chain/sei-db/db_engine/seqlake/lakecommon"
	"gocloud.dev/blob/fileblob"
)

// SparseDataLakeConfig configures a store opened by NewSparseDataLakeWriter() or OpenSparseDataLakeReader().
type SparseDataLakeConfig struct {
	// Whether the store is in use. When false, the rest of the config is not validated, and opening the store,
	// listing its bucket or rolling it back fails.
	Enabled bool

	// The Go CDK URL of the bucket holding the store's value files, such as s3://my-bucket. Several stores may
	// share a bucket, each keeping its value files under its own name.
	BucketURL string

	// The minimum time between the starts of metadata writes made while the store's watermarks have changed. The
	// metadata writes that Close() and a store's first put require do not wait for it.
	MetadataWriteInterval time.Duration

	// The maximum number of accepted puts waiting to be written. Callers block while it is reached.
	WorkBufferSize int

	// The maximum number of requests waiting for the control loop. Callers block while it is reached.
	RequestBufferSize int

	// The compression of the values the store writes. The store reads a value whatever its compression.
	Compression lakecommon.CompressionSchema

	// The largest value, in bytes, the store writes or reads. 0 disables the limit.
	MaxValueSize uint64

	// Configures the zstd compression and decompression of values.
	Zstd lakecommon.ZstdConfig
}

// DefaultSparseDataLakeConfig returns the default configuration of a store opened by NewSparseDataLakeWriter() or
// OpenSparseDataLakeReader().
func DefaultSparseDataLakeConfig() SparseDataLakeConfig {
	return SparseDataLakeConfig{
		Enabled:               true,
		MetadataWriteInterval: time.Second,
		WorkBufferSize:        64,
		RequestBufferSize:     64,
		Compression:           lakecommon.CompressionZstd,
		MaxValueSize:          128 << 20, // 128 MiB
		Zstd:                  lakecommon.DefaultZstdConfig(),
	}
}

// Returns a configuration for tests that keeps the store's value files in the provided directory.
func DefaultTestSparseDataLakeConfig(dir string) SparseDataLakeConfig {
	config := DefaultSparseDataLakeConfig()
	config.BucketURL = (&url.URL{Scheme: fileblob.Scheme, Path: filepath.ToSlash(dir)}).String()
	config.MetadataWriteInterval = 5 * time.Millisecond
	config.WorkBufferSize = 64
	config.RequestBufferSize = 64
	return config
}

// Validate returns an error if the configuration is unusable. A disabled configuration is always valid.
func (c SparseDataLakeConfig) Validate() error {
	if !c.Enabled {
		return nil
	}
	if c.BucketURL == "" {
		return errors.New("bucket URL must be set")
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
	if err := c.Compression.Validate(); err != nil {
		return fmt.Errorf("invalid compression: %w", err)
	}
	// Checked whatever the compression, since the store reads zstd values whatever compression it writes.
	if err := c.Zstd.Validate(); err != nil {
		return fmt.Errorf("invalid zstd config: %w", err)
	}
	return nil
}
