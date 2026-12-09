package config

import (
	"fmt"

	"github.com/sei-protocol/sei-chain/giga/apphash/bud"
	"github.com/sei-protocol/sei-chain/giga/apphash/builder"
	"github.com/sei-protocol/sei-chain/giga/apphash/receipthash"
	"github.com/sei-protocol/sei-chain/sei-db/common/utils"
	controllertypes "github.com/sei-protocol/sei-chain/sei-db/controller/types"
	"github.com/sei-protocol/sei-chain/sei-db/db_engine/clickhouse"
	flatkvConfig "github.com/sei-protocol/sei-chain/sei-db/state_db/sc/flatkv/config"
	"github.com/sei-protocol/sei-chain/sei-tendermint/autobahn/blockstore"
)

// GigaStorageConfig composes the store configs a Giga node opens. It is not read from
// app.toml; callers build it with DefaultGigaStorageConfig.
type GigaStorageConfig struct {
	HomePath             string
	FlatKVConfig         *flatkvConfig.Config           // required
	SSConfig             StateStoreConfig               // optional via Enable
	ReceiptDBConfig      ReceiptStoreConfig             // optional via Enable
	BlockDBConfig        *blockstore.Config             // required
	PruningConfig        *StorageGarbageCollectorConfig // required
	CheckpointConfig     CheckpointConfig
	AppHashBuilderConfig *builder.AppHashBuilderConfig    // required
	ReceiptHasherConfig  *receipthash.ReceiptHasherConfig // required
	BUDHasherConfig      *bud.BUDHasherConfig             // required
	ArchiveConfig        *clickhouse.Config               // optional; nil disables the archive
	DataLakeConfig       GigaDataLakeConfig
	// The file present while a node holds these stores open. Empty disables it.
	RunningMarkerPath string
}

// gigaReceiptBackend is the receipt backend Giga opens (littidx).
const gigaReceiptBackend = "littidx"

// gigaFlatKVViewShards is the view shard count of the giga FlatKV account and storage databases.
const gigaFlatKVViewShards = 64

// DefaultGigaStorageConfig returns a config rooted at homePath:
//
//	data/state_commit/flatkv
//	data/state_store/evm/undolog
//	data/ledger/receipt/{backend}
//	data/ledger/block
//	data/ledger/app_hash
//
// SS is opened at EVMDBDirectory. Every store sets ExternalPruning so PruningConfig owns retention.
func DefaultGigaStorageConfig(homePath string) (*GigaStorageConfig, error) {
	blockDBConfig, err := blockstore.DefaultConfig(utils.GetBlockStorePath(homePath))
	if err != nil {
		return nil, fmt.Errorf("failed to build block db config: %w", err)
	}

	flatKV := flatkvConfig.DefaultConfig()
	flatKV.DataDir = utils.GetFlatKVPath(homePath)
	flatKV.ExternalPruning = true
	flatKV.AccountStoreConfig.ShardCount = gigaFlatKVViewShards
	flatKV.StorageStoreConfig.ShardCount = gigaFlatKVViewShards

	ssConfig := DefaultStateStoreConfig()
	ssConfig.Backend = PebbleDBUndoBackend
	ssConfig.EVMDBDirectory = utils.GetEVMStateStorePath(homePath, ssConfig.Backend)
	ssConfig.ExternalPruning = true

	receiptConfig := DefaultReceiptStoreConfig()
	receiptConfig.Backend = gigaReceiptBackend
	receiptConfig.DBDirectory = utils.GetReceiptStorePath(homePath, receiptConfig.Backend)
	receiptConfig.ExternalPruning = true

	appHashBuilderConfig := builder.DefaultAppHashBuilderConfig()
	appHashBuilderConfig.HashVaultConfig.Path = utils.GetAppHashVaultPath(homePath)
	appHashBuilderConfig.HashLogConfig.Path = utils.GetAppHashLogPath(homePath)
	receiptHasherConfig := receipthash.DefaultReceiptHasherConfig()
	budHasherConfig := bud.DefaultBUDHasherConfig()

	return &GigaStorageConfig{
		HomePath:             homePath,
		FlatKVConfig:         flatKV,
		SSConfig:             ssConfig,
		ReceiptDBConfig:      receiptConfig,
		BlockDBConfig:        blockDBConfig,
		PruningConfig:        DefaultStorageGarbageCollectorConfig(),
		CheckpointConfig:     DefaultCheckpointConfig(),
		AppHashBuilderConfig: &appHashBuilderConfig,
		ReceiptHasherConfig:  &receiptHasherConfig,
		BUDHasherConfig:      &budHasherConfig,
	}, nil
}

func (c *GigaStorageConfig) WithValidatorMode() *GigaStorageConfig {
	c.ReceiptDBConfig.Enable = false
	c.SSConfig.Enable = false
	return c
}

func (c *GigaStorageConfig) WithFullNodeMode() *GigaStorageConfig {
	c.ReceiptDBConfig.Enable = true
	c.SSConfig.Enable = true
	return c
}

// AutobahnStorageConfig is the disk-backed Giga layout Autobahn opens: FlatKV,
// receipts, and BlockDB. SS stays off.
func AutobahnStorageConfig(homePath string) (*GigaStorageConfig, error) {
	storageConfig, err := DefaultGigaStorageConfig(homePath)
	if err != nil {
		return nil, err
	}
	storageConfig.WithValidatorMode()
	storageConfig.ReceiptDBConfig.Enable = true
	return storageConfig, nil
}

func (c *GigaStorageConfig) WithAccountDBCacheSize(sizeInBytes uint64) *GigaStorageConfig {
	c.FlatKVConfig.AccountStoreConfig.MaxSize = sizeInBytes
	return c
}

func (c *GigaStorageConfig) WithStorageDBCacheSize(sizeInBytes uint64) *GigaStorageConfig {
	c.FlatKVConfig.StorageStoreConfig.MaxSize = sizeInBytes
	return c
}

func (c *GigaStorageConfig) WithCodeDBCacheSize(sizeInBytes uint64) *GigaStorageConfig {
	c.FlatKVConfig.CodeStoreConfig.MaxSize = sizeInBytes
	return c
}

// Validate checks fields no store checks for itself. Stores still validate as they open;
// this fails first so a bad config does not leave databases half-open.
func (c *GigaStorageConfig) Validate() error {
	if c == nil {
		return fmt.Errorf("giga storage config is required")
	}
	if c.FlatKVConfig == nil {
		return fmt.Errorf("flatkv config is required")
	}
	// FlatKVConfig.Validate runs after the store fills nested dirs from DataDir, so a
	// correct-as-written config fails it. Only DataDir is checked here.
	if c.FlatKVConfig.DataDir == "" {
		return fmt.Errorf("flatkv data dir is required")
	}

	if c.BlockDBConfig == nil {
		return fmt.Errorf("block db config is required")
	}
	if err := c.BlockDBConfig.Validate(); err != nil {
		return fmt.Errorf("block db config is invalid: %w", err)
	}
	if err := c.DataLakeConfig.Validate(); err != nil {
		return fmt.Errorf("data lake config is invalid: %w", err)
	}

	if c.SSConfig.Enable && c.SSConfig.EVMDBDirectory == "" {
		return fmt.Errorf("state store EVM db directory is required")
	}

	if c.PruningConfig == nil {
		return fmt.Errorf("pruning config is required")
	}
	if err := c.PruningConfig.Validate(); err != nil {
		return fmt.Errorf("pruning config is invalid: %w", err)
	}
	if c.ReceiptDBConfig.Enable {
		if err := requireBlocksOutliveReceipts(c.PruningConfig); err != nil {
			return fmt.Errorf("pruning config is invalid: %w", err)
		}
	}
	if !c.FlatKVConfig.ExternalPruning {
		return fmt.Errorf("flatkv ExternalPruning must be true")
	}
	if c.SSConfig.Enable && !c.SSConfig.ExternalPruning {
		return fmt.Errorf("state store ExternalPruning must be true")
	}
	if c.ReceiptDBConfig.Enable && !c.ReceiptDBConfig.ExternalPruning {
		return fmt.Errorf("receipt store ExternalPruning must be true")
	}

	if c.AppHashBuilderConfig == nil {
		return fmt.Errorf("app hash builder config is required")
	}
	if err := c.AppHashBuilderConfig.Validate(); err != nil {
		return fmt.Errorf("app hash builder config is invalid: %w", err)
	}
	if c.ReceiptHasherConfig == nil {
		return fmt.Errorf("receipt hasher config is required")
	}
	if err := c.ReceiptHasherConfig.Validate(); err != nil {
		return fmt.Errorf("receipt hasher config is invalid: %w", err)
	}
	if c.BUDHasherConfig == nil {
		return fmt.Errorf("BUD hasher config is required")
	}
	if err := c.BUDHasherConfig.Validate(); err != nil {
		return fmt.Errorf("BUD hasher config is invalid: %w", err)
	}

	if !c.CheckpointConfig.Enabled() {
		return fmt.Errorf("checkpoint config must set a time interval, a block interval, or both; " +
			"with neither the node takes no snapshots and its state WAL grows without bound")
	}
	return nil
}

// requireBlocksOutliveReceipts errors when cfg keeps more receipt history than block history.
func requireBlocksOutliveReceipts(cfg *StorageGarbageCollectorConfig) error {
	receipts := cfg.LookbackWindowFor(controllertypes.ReceiptDBStoreName)
	blocks := cfg.LookbackWindowFor(controllertypes.BlockDBStoreName)
	// The EVM RPC serves a receipt, its logs and its block only together, and names the receipt store's
	// floor as the earliest block it serves, so a receipt whose block is pruned can never be served.
	if keepsMoreHistory(receipts, blocks) {
		return fmt.Errorf("the receipt store's lookback window (%d) keeps more history than the block store's (%d); "+
			"the block store must keep at least as much, where -1 keeps all", receipts, blocks)
	}
	return nil
}

// keepsMoreHistory reports whether lookback window a keeps more history than lookback window b, where -1
// keeps all history.
func keepsMoreHistory(a, b int64) bool {
	if b < 0 {
		return false
	}
	return a < 0 || a > b
}
