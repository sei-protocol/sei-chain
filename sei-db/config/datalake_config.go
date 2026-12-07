package config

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
}

// NewGigaDataLakeConfig returns the config of the data lake stores a Giga node writes: each store whose flag is set,
// in its own bucket, or in the default bucket when its own bucket URL is empty. No store is written when enabled is
// false.
func NewGigaDataLakeConfig(
	// False writes no data lake store.
	enabled bool,
	// The URL of the bucket of each store whose own bucket URL is empty.
	defaultBucketURL string,
	// Whether blocks are written.
	storeBlocks bool,
	// The URL of the bucket of the blocks. Empty uses defaultBucketURL.
	blocksBucketURL string,
	// Whether AppQCs are written.
	storeAppQCs bool,
	// The URL of the bucket of the AppQCs. Empty uses defaultBucketURL.
	appQCsBucketURL string,
) GigaDataLakeConfig {
	blocks := cdkdatalake.DefaultDataLakeConfig()
	blocks.Enabled = enabled && storeBlocks
	blocks.BucketURL = blocksBucketURL
	if blocks.BucketURL == "" {
		blocks.BucketURL = defaultBucketURL
	}

	appQCs := cdkdatalake.DefaultDataLakeConfig()
	appQCs.Enabled = enabled && storeAppQCs
	appQCs.BucketURL = appQCsBucketURL
	if appQCs.BucketURL == "" {
		appQCs.BucketURL = defaultBucketURL
	}

	return GigaDataLakeConfig{BlockConfig: blocks, AppQCConfig: appQCs}
}

// Validate returns an error if the config of any enabled data lake store is invalid.
func (c GigaDataLakeConfig) Validate() error {
	if err := c.BlockConfig.Validate(); err != nil {
		return fmt.Errorf("blocks data lake config is invalid: %w", err)
	}
	if err := c.AppQCConfig.Validate(); err != nil {
		return fmt.Errorf("AppQCs data lake config is invalid: %w", err)
	}
	return nil
}
