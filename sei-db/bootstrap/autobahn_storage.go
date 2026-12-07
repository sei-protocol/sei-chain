package bootstrap

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"

	seiversion "github.com/sei-protocol/sei-chain/sei-cosmos/version"
	dbutils "github.com/sei-protocol/sei-chain/sei-db/common/utils"
	"github.com/sei-protocol/sei-chain/sei-db/config"
	"github.com/sei-protocol/sei-chain/sei-db/db_engine/clickhouse"
	"github.com/sei-protocol/sei-chain/sei-tendermint/autobahn/blockstore"
	"github.com/sei-protocol/sei-chain/sei-tendermint/libs/utils"
)

// errDataLakeOnValidator is returned for a validator with the data lake enabled.
var errDataLakeOnValidator = errors.New("the data lake is not supported in validator mode")

// OpenAutobahnStorage opens the Giga stores of an Autobahn node in directory, with the history
// archive and the data lake when cfg enables them. It returns an error for a validator with the
// data lake enabled.
func OpenAutobahnStorage(
	ctx context.Context,
	// The node's storage settings.
	cfg StorageBootstrapConfig,
	// The node's persistent state directory, which holds the stores.
	directory string,
	// Whether the node runs in full mode rather than as a validator.
	fullNode bool,
	// The EVM chain ID that every app hash commits to.
	evmChainID uint64,
	// The first block that has an app hash.
	gigaActivationHeight uint64,
	// The records the BlockDB starts from after a state sync restore, or None.
	seed utils.Option[blockstore.Seed],
) (*GigaStorageManager, error) {
	if cfg.DataLake.Enabled && !fullNode {
		return nil, errDataLakeOnValidator
	}
	storageConfig, err := BuildAutobahnStorageConfig(
		cfg.Stores, directory, fullNode, evmChainID, gigaActivationHeight)
	if err != nil {
		return nil, fmt.Errorf("build Autobahn storage config: %w", err)
	}
	blockConfig, err := autobahnBlockDBConfig(dbutils.GetAutobahnBlockDBPath(directory), cfg.Stores)
	if err != nil {
		return nil, fmt.Errorf("build Autobahn block DB config: %w", err)
	}
	blockConfig.Seed = seed
	storageConfig.BlockDBConfig = &blockConfig
	// SHORT-TERM HACK until the config framework is overhauled: the receipt DB and block DB write cache sizes come
	// from the node's mode and environment variables rather than config.
	// See sei-db/config/write_cache_size_hack.go.
	//nolint:gosec // ContainerMemoryLimit() is never negative.
	err = storageConfig.ApplyWriteCacheSizeHack(!fullNode, uint64(dbutils.ContainerMemoryLimit()))
	if err != nil {
		return nil, fmt.Errorf("apply the write cache size hack: %w", err)
	}
	storageConfig.RunningMarkerPath = filepath.Join(directory, "node_running")
	if cfg.Archive.Enabled() {
		storageConfig.ArchiveConfig = &clickhouse.Config{
			Addr:     cfg.Archive.ClickHouseAddr,
			Database: cfg.Archive.Database,
			User:     cfg.Archive.User,
			Password: cfg.Archive.Password,
		}
	}
	storageConfig.DataLakeConfig = config.NewGigaDataLakeConfig(
		cfg.DataLake.Enabled, cfg.DataLake.BucketURL, cfg.DataLake.StoreBlocks, cfg.DataLake.StoreAppQCs)
	return NewGigaStorageManager(ctx, storageConfig)
}

// BuildAutobahnStorageConfig returns the store configs of an Autobahn node in directory, with the
// [giga.storage] settings stores applied over the Autobahn defaults.
func BuildAutobahnStorageConfig(
	// The [giga.storage] settings.
	stores StoresBootstrapConfig,
	// The node's persistent state directory, which holds the stores.
	directory string,
	// Whether the node runs in full mode rather than as a validator.
	fullNode bool,
	// The EVM chain ID that every app hash commits to.
	evmChainID uint64,
	// The first block that has an app hash.
	gigaActivationHeight uint64,
) (*config.GigaStorageConfig, error) {
	storageConfig, err := config.AutobahnStorageConfig(directory)
	if err != nil {
		return nil, fmt.Errorf("build the default Autobahn storage config: %w", err)
	}
	storageConfig.AppHashBuilderConfig.ChainID = evmChainID
	storageConfig.AppHashBuilderConfig.GigaActivationHeight = gigaActivationHeight
	storageConfig.PruningConfig.RollbackWindow = stores.RollbackWindow
	storageConfig.PruningConfig.LookbackWindow = stores.LookbackWindow
	storageConfig.PruningConfig.PruneInterval = stores.PruneInterval
	storageConfig.CheckpointConfig.TimeInterval = stores.CheckpointTimeInterval
	storageConfig.CheckpointConfig.BlockInterval = stores.CheckpointBlockInterval
	if resolveStorageMode(fullNode, stores.Mode) == StorageModeFull {
		storageConfig.WithFullNodeMode()
	}
	storageConfig.ReceiptDBConfig.Enable = stores.Receipts
	if seidVersion := seiversion.Version; seidVersion != "" {
		storageConfig.AppHashBuilderConfig.HashLogConfig.Version = seidVersion
	}
	return storageConfig, nil
}

// resolveStorageMode returns the storage mode a node runs: the pinned one when set, otherwise the
// one matching whether it is a full node.
func resolveStorageMode(fullNode bool, pinned string) string {
	if pinned != StorageModeAuto {
		return pinned
	}
	if fullNode {
		return StorageModeFull
	}
	return StorageModeValidator
}

// autobahnBlockDBConfig returns blockstore.DefaultConfig(dir) with the [giga.storage] BlockDB
// overrides applied. Fsync is always forced on.
func autobahnBlockDBConfig(dir string, stores StoresBootstrapConfig) (blockstore.Config, error) {
	cfg, err := blockstore.DefaultConfig(dir)
	if err != nil {
		return blockstore.Config{}, fmt.Errorf("blockstore.DefaultConfig: %w", err)
	}
	if stores.BlockDBRetention > 0 {
		cfg.RetentionTime = stores.BlockDBRetention
	}
	if stores.BlockDBGCPeriod > 0 {
		cfg.Litt.GCPeriod = stores.BlockDBGCPeriod
	}
	// NOT SAFE to set false: crash can lose acknowledged BlockDB writes.
	cfg.Litt.Fsync = true
	return *cfg, nil
}
