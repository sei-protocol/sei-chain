package datalake

import (
	"fmt"

	"github.com/sei-protocol/sei-chain/sei-db/datalake/blocklake"
	"github.com/sei-protocol/sei-chain/sei-db/datalake/statelake"
	"github.com/sei-protocol/sei-chain/sei-db/db_engine/seqlake"
)

// GigaDataLakeConfig holds the config of each data lake store a Giga node writes. A store whose config is disabled is
// not written.
type GigaDataLakeConfig struct {
	// The config of the blocks data lake store.
	BlockConfig seqlake.DataLakeConfig

	// The config of the AppQCs data lake store.
	AppQCConfig seqlake.DataLakeConfig

	// The config of the state changes data lake store.
	StateChangeConfig seqlake.DataLakeConfig

	// The config of the app hashes data lake store.
	AppHashConfig seqlake.DataLakeConfig

	// The number of threads compressing and decompressing the values of every data lake store. Must be positive.
	CompressionThreadCount int
}

// DefaultGigaDataLakeConfig returns the default config of the data lake stores a Giga node writes, with every store
// disabled.
func DefaultGigaDataLakeConfig() GigaDataLakeConfig {
	blocks := blocklake.DefaultBlocksDataLakeConfig()
	blocks.Enabled = false
	appQCs := seqlake.DefaultDataLakeConfig()
	appQCs.Enabled = false
	stateChanges := statelake.DefaultStateChangesDataLakeConfig()
	stateChanges.Enabled = false
	appHashes := seqlake.DefaultDataLakeConfig()
	appHashes.Enabled = false
	return GigaDataLakeConfig{
		BlockConfig:            blocks,
		AppQCConfig:            appQCs,
		StateChangeConfig:      stateChanges,
		AppHashConfig:          appHashes,
		CompressionThreadCount: 4,
	}
}

// NewGigaDataLakeConfig returns the config of the data lake stores a Giga node writes: each store whose flag is set,
// all in one bucket. No store is written when enabled is false.
func NewGigaDataLakeConfig(
	// False writes no data lake store.
	enabled bool,
	// The URL of the bucket every store is kept in.
	bucketURL string,
	// Whether blocks are written.
	storeBlocks bool,
	// Whether AppQCs are written.
	storeAppQCs bool,
	// Whether state changes are written.
	storeStateChanges bool,
	// Whether app hashes are written.
	storeAppHashes bool,
	// The largest value, in bytes, the state changes store writes or reads. 0 disables the limit.
	stateChangesMaxValueSize uint64,
	// The number of blocks each object of the blocks store holds.
	blocksBatchSize uint64,
	// The number of AppQCs each object of the AppQCs store holds.
	appQCsBatchSize uint64,
	// The number of blocks each object of the state changes store holds.
	stateChangesBatchSize uint64,
	// The number of blocks each object of the app hashes store holds.
	appHashesBatchSize uint64,
) GigaDataLakeConfig {
	config := DefaultGigaDataLakeConfig()
	config.BlockConfig.Enabled = enabled && storeBlocks
	config.BlockConfig.BucketURL = bucketURL
	config.BlockConfig.BatchSize = blocksBatchSize
	config.AppQCConfig.Enabled = enabled && storeAppQCs
	config.AppQCConfig.BucketURL = bucketURL
	config.AppQCConfig.BatchSize = appQCsBatchSize
	config.StateChangeConfig.Enabled = enabled && storeStateChanges
	config.StateChangeConfig.BucketURL = bucketURL
	config.StateChangeConfig.MaxValueSize = stateChangesMaxValueSize
	config.StateChangeConfig.BatchSize = stateChangesBatchSize
	config.AppHashConfig.Enabled = enabled && storeAppHashes
	config.AppHashConfig.BucketURL = bucketURL
	config.AppHashConfig.BatchSize = appHashesBatchSize
	return config
}

// Validate returns an error if the compression thread count, or the config of any enabled data lake store, is
// invalid.
func (c GigaDataLakeConfig) Validate() error {
	if c.CompressionThreadCount <= 0 {
		return fmt.Errorf("compression thread count must be positive, got %d", c.CompressionThreadCount)
	}
	if err := c.BlockConfig.Validate(); err != nil {
		return fmt.Errorf("blocks data lake config is invalid: %w", err)
	}
	if err := c.AppQCConfig.Validate(); err != nil {
		return fmt.Errorf("AppQCs data lake config is invalid: %w", err)
	}
	if err := c.StateChangeConfig.Validate(); err != nil {
		return fmt.Errorf("state changes data lake config is invalid: %w", err)
	}
	if err := c.AppHashConfig.Validate(); err != nil {
		return fmt.Errorf("app hashes data lake config is invalid: %w", err)
	}
	return nil
}
