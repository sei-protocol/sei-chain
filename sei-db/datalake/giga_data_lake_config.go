package datalake

import (
	"fmt"

	"github.com/sei-protocol/sei-chain/sei-db/db_engine/cdkdatalake"
)

// GigaDataLakeConfig holds the config of each data lake store a Giga node writes. A store whose config is disabled is
// not written.
type GigaDataLakeConfig struct {
	// The config of the blocks data lake store.
	BlockConfig cdkdatalake.DataLakeConfig

	// The config of the AppQCs data lake store.
	AppQCConfig cdkdatalake.DataLakeConfig

	// The config of the state changes data lake store.
	StateChangeConfig cdkdatalake.DataLakeConfig

	// The config of the app hashes data lake store.
	AppHashConfig cdkdatalake.DataLakeConfig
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
) GigaDataLakeConfig {
	blocks := cdkdatalake.DefaultDataLakeConfig()
	blocks.Enabled = enabled && storeBlocks
	blocks.BucketURL = bucketURL

	appQCs := cdkdatalake.DefaultDataLakeConfig()
	appQCs.Enabled = enabled && storeAppQCs
	appQCs.BucketURL = bucketURL

	stateChanges := cdkdatalake.DefaultDataLakeConfig()
	stateChanges.Enabled = enabled && storeStateChanges
	stateChanges.BucketURL = bucketURL

	appHashes := cdkdatalake.DefaultDataLakeConfig()
	appHashes.Enabled = enabled && storeAppHashes
	appHashes.BucketURL = bucketURL

	return GigaDataLakeConfig{
		BlockConfig:       blocks,
		AppQCConfig:       appQCs,
		StateChangeConfig: stateChanges,
		AppHashConfig:     appHashes,
	}
}

// Validate returns an error if the config of any enabled data lake store is invalid.
func (c GigaDataLakeConfig) Validate() error {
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
