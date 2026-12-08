package config

import (
	"fmt"

	seiversion "github.com/sei-protocol/sei-chain/sei-cosmos/version"
	seidbconfig "github.com/sei-protocol/sei-chain/sei-db/config"
	"github.com/sei-protocol/sei-chain/sei-db/db_engine/clickhouse"
	"github.com/sei-protocol/sei-chain/sei-tendermint/autobahn/blockstore"
)

// ResolveMode returns the storage mode a node runs: Mode when it is pinned, otherwise full for a full node and
// validator for any other node.
func (c StorageConfig) ResolveMode(fullNode bool) string {
	if c.Mode != StorageModeAuto {
		return c.Mode
	}
	if fullNode {
		return StorageModeFull
	}
	return StorageModeValidator
}

// GigaStorageConfig returns the configs of the stores under dir, with these settings applied over the Autobahn
// defaults. fullNode reports whether the node runs in full mode, activationHeight is the first block with an app
// hash, and evmChainID is the EVM chain ID that every app hash commits to.
func (c StorageConfig) GigaStorageConfig(
	dir string,
	fullNode bool,
	activationHeight uint64,
	evmChainID uint64,
) (*seidbconfig.GigaStorageConfig, error) {
	storageConfig, err := seidbconfig.AutobahnStorageConfig(dir)
	if err != nil {
		return nil, err
	}
	storageConfig.AppHashBuilderConfig.ChainID = evmChainID
	storageConfig.AppHashBuilderConfig.GigaActivationHeight = activationHeight
	storageConfig.PruningConfig.RollbackWindow = c.RollbackWindow
	storageConfig.PruningConfig.LookbackWindow = c.LookbackWindow
	storageConfig.PruningConfig.PruneInterval = c.PruneInterval
	storageConfig.CheckpointConfig.TimeInterval = c.CheckpointTimeInterval
	storageConfig.CheckpointConfig.BlockInterval = c.CheckpointBlockInterval
	if c.ResolveMode(fullNode) == StorageModeFull {
		storageConfig.WithFullNodeMode()
	}
	storageConfig.ReceiptDBConfig.Enable = c.Receipts
	if seidVersion := seiversion.Version; seidVersion != "" {
		storageConfig.AppHashBuilderConfig.HashLogConfig.Version = seidVersion
	}
	return storageConfig, nil
}

// BlockDBConfig returns the block store config rooted at dir, with these settings applied over the defaults. Fsync
// is always on.
func (c StorageConfig) BlockDBConfig(dir string) (blockstore.Config, error) {
	cfg, err := blockstore.DefaultConfig(dir)
	if err != nil {
		return blockstore.Config{}, fmt.Errorf("blockstore.DefaultConfig: %w", err)
	}
	if c.BlockDBRetention > 0 {
		cfg.RetentionTime = c.BlockDBRetention
	}
	if c.BlockDBGCPeriod > 0 {
		cfg.Litt.GCPeriod = c.BlockDBGCPeriod
	}
	// NOT SAFE to set false: crash can lose acknowledged BlockDB writes.
	cfg.Litt.Fsync = true
	return *cfg, nil
}

// ClickHouseConfig returns the config of the archive's ClickHouse connection, or nil when the archive is disabled.
func (c ArchiveConfig) ClickHouseConfig() *clickhouse.Config {
	if !c.Enabled() {
		return nil
	}
	return &clickhouse.Config{
		Addr:     c.ClickHouseAddr,
		Database: c.Database,
		User:     c.User,
		Password: c.Password,
	}
}

// GigaDataLakeConfig returns the config of the data lake stores these settings enable.
func (c DataLakeConfig) GigaDataLakeConfig() seidbconfig.GigaDataLakeConfig {
	return seidbconfig.NewGigaDataLakeConfig(c.Enabled, c.BucketURL, c.StoreBlocks, c.StoreAppQCs)
}
