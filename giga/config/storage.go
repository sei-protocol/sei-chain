package config

import (
	"fmt"
	"time"

	"github.com/spf13/cast"

	seiversion "github.com/sei-protocol/sei-chain/sei-cosmos/version"
	seidbconfig "github.com/sei-protocol/sei-chain/sei-db/config"
	"github.com/sei-protocol/sei-chain/sei-db/datalake"
	"github.com/sei-protocol/sei-chain/sei-db/db_engine/clickhouse"
	"github.com/sei-protocol/sei-chain/sei-db/db_engine/litt"
	"github.com/sei-protocol/sei-chain/sei-tendermint/autobahn/blockstore"
	"github.com/sei-protocol/sei-chain/sei-tendermint/libs/utils"
)

// Storage modes an operator may pin. The empty string follows the node's own mode.
const (
	StorageModeAuto      = ""
	StorageModeValidator = "validator"
	StorageModeFull      = "full"
)

// StorageConfig is the [giga.storage] sub-table: retention and layout of the Giga stores.
type StorageConfig struct {
	// Mode selects the store layout: "validator" skips the state store, "full" opens it for
	// serving queries. Empty follows the node's mode from config.toml.
	Mode string `mapstructure:"mode"`
	// Receipts opens the receipt store, which the node's EVM RPC serves transaction receipts,
	// logs and fee history from. When false the node starts no EVM RPC, and refuses to start while a
	// receipt store with history is on disk: move that directory away first.
	Receipts bool `mapstructure:"receipts"`
	// RollbackWindow is how many blocks behind head the node must remain able to roll back to.
	RollbackWindow uint64 `mapstructure:"rollback_window"`
	// LookbackWindow is how many queryable blocks are kept below the rollback window; -1 keeps all.
	LookbackWindow int64 `mapstructure:"lookback_window"`
	// BlockDBLookbackWindow replaces LookbackWindow for the block store; nil keeps LookbackWindow.
	BlockDBLookbackWindow *int64 `mapstructure:"block_db_lookback_window"`
	// ReceiptDBLookbackWindow replaces LookbackWindow for the receipt store, and may not keep more history
	// than the block store; nil keeps LookbackWindow.
	ReceiptDBLookbackWindow *int64 `mapstructure:"receipt_db_lookback_window"`
	// StateWALLookbackWindow replaces LookbackWindow for the state WAL; nil keeps LookbackWindow.
	StateWALLookbackWindow *int64 `mapstructure:"state_wal_lookback_window"`
	// HistoricalStateLookbackWindow replaces LookbackWindow for the historical state store; nil keeps
	// LookbackWindow.
	HistoricalStateLookbackWindow *int64 `mapstructure:"historical_state_lookback_window"`
	// AppHashVaultLookbackWindow replaces LookbackWindow for the app hash vault; nil keeps LookbackWindow.
	AppHashVaultLookbackWindow *int64 `mapstructure:"app_hash_vault_lookback_window"`
	// PruneInterval is how often the storage garbage collector runs.
	PruneInterval time.Duration `mapstructure:"prune_interval"`
	// CheckpointTimeInterval is the wall-clock gap between state-commit checkpoints.
	CheckpointTimeInterval time.Duration `mapstructure:"checkpoint_time_interval"`
	// CheckpointBlockInterval places checkpoints on multiples of itself; 0 disables the rule.
	CheckpointBlockInterval int64 `mapstructure:"checkpoint_block_interval"`
	// BlockDBRetention is the failsafe minimum age before pruned BlockDB records may be reclaimed.
	BlockDBRetention time.Duration `mapstructure:"block_db_retention"`
	// BlockDBGCPeriod is how often BlockDB garbage collection runs once data is eligible.
	BlockDBGCPeriod time.Duration `mapstructure:"block_db_gc_period"`
}

// The [giga.storage] keys.
const (
	FlagStorageMode                    = "giga.storage.mode"
	FlagStorageReceipts                = "giga.storage.receipts"
	FlagStorageRollbackWindow          = "giga.storage.rollback_window"
	FlagStorageLookbackWindow          = "giga.storage.lookback_window"
	FlagStoragePruneInterval           = "giga.storage.prune_interval"
	FlagStorageCheckpointTimeInterval  = "giga.storage.checkpoint_time_interval"
	FlagStorageCheckpointBlockInterval = "giga.storage.checkpoint_block_interval"
	FlagStorageBlockDBRetention        = "giga.storage.block_db_retention"
	FlagStorageBlockDBGCPeriod         = "giga.storage.block_db_gc_period"

	FlagStorageBlockDBLookbackWindow         = "giga.storage.block_db_lookback_window"
	FlagStorageReceiptDBLookbackWindow       = "giga.storage.receipt_db_lookback_window"
	FlagStorageStateWALLookbackWindow        = "giga.storage.state_wal_lookback_window"
	FlagStorageHistoricalStateLookbackWindow = "giga.storage.historical_state_lookback_window"
	FlagStorageAppHashVaultLookbackWindow    = "giga.storage.app_hash_vault_lookback_window"
)

// defaultStorageConfig returns the [giga.storage] defaults.
func defaultStorageConfig() StorageConfig {
	gc := seidbconfig.DefaultStorageGarbageCollectorConfig()
	cp := seidbconfig.DefaultCheckpointConfig()
	return StorageConfig{
		Mode:                    StorageModeAuto,
		Receipts:                true,
		RollbackWindow:          gc.RollbackWindow,
		LookbackWindow:          gc.LookbackWindow,
		PruneInterval:           gc.PruneInterval,
		CheckpointTimeInterval:  cp.TimeInterval,
		CheckpointBlockInterval: cp.BlockInterval,
		BlockDBRetention:        blockstore.DefaultRetentionTime,
		BlockDBGCPeriod:         litt.DefaultConfigNoPaths().GCPeriod,
	}
}

// read sets the [giga.storage] keys that opts holds.
func (c *StorageConfig) read(opts AppOptions) error {
	var err error
	if v := opts.Get(FlagStorageMode); v != nil {
		if c.Mode, err = cast.ToStringE(v); err != nil {
			return fmt.Errorf("%s: %w", FlagStorageMode, err)
		}
	}
	if v := opts.Get(FlagStorageReceipts); v != nil {
		if c.Receipts, err = cast.ToBoolE(v); err != nil {
			return fmt.Errorf("%s: %w", FlagStorageReceipts, err)
		}
	}
	if v := opts.Get(FlagStorageRollbackWindow); v != nil {
		if c.RollbackWindow, err = cast.ToUint64E(v); err != nil {
			return fmt.Errorf("%s: %w", FlagStorageRollbackWindow, err)
		}
	}
	if v := opts.Get(FlagStorageLookbackWindow); v != nil {
		if c.LookbackWindow, err = cast.ToInt64E(v); err != nil {
			return fmt.Errorf("%s: %w", FlagStorageLookbackWindow, err)
		}
	}
	if v := opts.Get(FlagStorageBlockDBLookbackWindow); v != nil {
		if c.BlockDBLookbackWindow, err = toInt64Ptr(v); err != nil {
			return fmt.Errorf("%s: %w", FlagStorageBlockDBLookbackWindow, err)
		}
	}
	if v := opts.Get(FlagStorageReceiptDBLookbackWindow); v != nil {
		if c.ReceiptDBLookbackWindow, err = toInt64Ptr(v); err != nil {
			return fmt.Errorf("%s: %w", FlagStorageReceiptDBLookbackWindow, err)
		}
	}
	if v := opts.Get(FlagStorageStateWALLookbackWindow); v != nil {
		if c.StateWALLookbackWindow, err = toInt64Ptr(v); err != nil {
			return fmt.Errorf("%s: %w", FlagStorageStateWALLookbackWindow, err)
		}
	}
	if v := opts.Get(FlagStorageHistoricalStateLookbackWindow); v != nil {
		if c.HistoricalStateLookbackWindow, err = toInt64Ptr(v); err != nil {
			return fmt.Errorf("%s: %w", FlagStorageHistoricalStateLookbackWindow, err)
		}
	}
	if v := opts.Get(FlagStorageAppHashVaultLookbackWindow); v != nil {
		if c.AppHashVaultLookbackWindow, err = toInt64Ptr(v); err != nil {
			return fmt.Errorf("%s: %w", FlagStorageAppHashVaultLookbackWindow, err)
		}
	}
	if v := opts.Get(FlagStoragePruneInterval); v != nil {
		if c.PruneInterval, err = cast.ToDurationE(v); err != nil {
			return fmt.Errorf("%s: %w", FlagStoragePruneInterval, err)
		}
	}
	if v := opts.Get(FlagStorageCheckpointTimeInterval); v != nil {
		if c.CheckpointTimeInterval, err = cast.ToDurationE(v); err != nil {
			return fmt.Errorf("%s: %w", FlagStorageCheckpointTimeInterval, err)
		}
	}
	if v := opts.Get(FlagStorageCheckpointBlockInterval); v != nil {
		if c.CheckpointBlockInterval, err = cast.ToInt64E(v); err != nil {
			return fmt.Errorf("%s: %w", FlagStorageCheckpointBlockInterval, err)
		}
	}
	if v := opts.Get(FlagStorageBlockDBRetention); v != nil {
		if c.BlockDBRetention, err = cast.ToDurationE(v); err != nil {
			return fmt.Errorf("%s: %w", FlagStorageBlockDBRetention, err)
		}
	}
	if v := opts.Get(FlagStorageBlockDBGCPeriod); v != nil {
		if c.BlockDBGCPeriod, err = cast.ToDurationE(v); err != nil {
			return fmt.Errorf("%s: %w", FlagStorageBlockDBGCPeriod, err)
		}
	}
	return nil
}

// validate reports the first [giga.storage] setting a Giga node cannot start with.
func (c StorageConfig) validate() error {
	switch c.Mode {
	case StorageModeAuto, StorageModeValidator, StorageModeFull:
	default:
		return fmt.Errorf("%s: %q is not one of %q, %q or empty", FlagStorageMode, c.Mode,
			StorageModeValidator, StorageModeFull)
	}
	if c.LookbackWindow < -1 {
		return fmt.Errorf("%s: must be >= 0, or -1 to keep all history, got %d", FlagStorageLookbackWindow,
			c.LookbackWindow)
	}
	if w := c.BlockDBLookbackWindow; w != nil && *w < -1 {
		return fmt.Errorf("%s: must be >= 0, or -1 to keep all history, got %d", FlagStorageBlockDBLookbackWindow, *w)
	}
	if w := c.ReceiptDBLookbackWindow; w != nil && *w < -1 {
		return fmt.Errorf("%s: must be >= 0, or -1 to keep all history, got %d", FlagStorageReceiptDBLookbackWindow, *w)
	}
	if w := c.StateWALLookbackWindow; w != nil && *w < -1 {
		return fmt.Errorf("%s: must be >= 0, or -1 to keep all history, got %d", FlagStorageStateWALLookbackWindow, *w)
	}
	if w := c.HistoricalStateLookbackWindow; w != nil && *w < -1 {
		return fmt.Errorf("%s: must be >= 0, or -1 to keep all history, got %d",
			FlagStorageHistoricalStateLookbackWindow, *w)
	}
	if w := c.AppHashVaultLookbackWindow; w != nil && *w < -1 {
		return fmt.Errorf("%s: must be >= 0, or -1 to keep all history, got %d",
			FlagStorageAppHashVaultLookbackWindow, *w)
	}
	if c.PruneInterval <= 0 {
		return fmt.Errorf("%s: must be positive, got %s", FlagStoragePruneInterval, c.PruneInterval)
	}
	if c.CheckpointTimeInterval <= 0 {
		return fmt.Errorf("%s: must be positive, got %s", FlagStorageCheckpointTimeInterval,
			c.CheckpointTimeInterval)
	}
	if c.CheckpointBlockInterval < 0 {
		return fmt.Errorf("%s: must be >= 0, got %d", FlagStorageCheckpointBlockInterval,
			c.CheckpointBlockInterval)
	}
	if c.BlockDBRetention <= 0 {
		return fmt.Errorf("%s: must be positive, got %s", FlagStorageBlockDBRetention,
			c.BlockDBRetention)
	}
	if c.BlockDBGCPeriod <= 0 {
		return fmt.Errorf("%s: must be positive, got %s", FlagStorageBlockDBGCPeriod,
			c.BlockDBGCPeriod)
	}
	return nil
}

// storageConfigTemplate is the [giga.storage] part of ConfigTemplate.
const storageConfigTemplate = `
[giga.storage]
# mode selects the store layout. "validator" skips the state store; "full" opens it
# for serving queries. Empty follows the node's mode in config.toml.
mode = "{{ .Giga.Storage.Mode }}"

# receipts opens the receipt store, which the node's EVM RPC serves transaction receipts,
# logs and fee history from. When false the node starts no EVM RPC, and refuses to start while a
# receipt store with history is on disk: move that directory away first.
receipts = {{ .Giga.Storage.Receipts }}

# rollback_window is how many blocks behind head the node must remain able to roll back to.
rollback_window = {{ .Giga.Storage.RollbackWindow }}

# lookback_window is how many queryable blocks are kept below the rollback window.
# -1 keeps all history.
lookback_window = {{ .Giga.Storage.LookbackWindow }}

# block_db_lookback_window, receipt_db_lookback_window, state_wal_lookback_window,
# historical_state_lookback_window and app_hash_vault_lookback_window each replace lookback_window
# for one store, and take the same values. A store whose key is absent keeps lookback_window. The
# receipt store may not keep more history than the block store, since a receipt is served only
# together with its block.
{{- with .Giga.Storage.BlockDBLookbackWindow }}
block_db_lookback_window = {{ . }}
{{- end }}
{{- with .Giga.Storage.ReceiptDBLookbackWindow }}
receipt_db_lookback_window = {{ . }}
{{- end }}
{{- with .Giga.Storage.StateWALLookbackWindow }}
state_wal_lookback_window = {{ . }}
{{- end }}
{{- with .Giga.Storage.HistoricalStateLookbackWindow }}
historical_state_lookback_window = {{ . }}
{{- end }}
{{- with .Giga.Storage.AppHashVaultLookbackWindow }}
app_hash_vault_lookback_window = {{ . }}
{{- end }}

# prune_interval is how often the storage garbage collector runs.
prune_interval = "{{ .Giga.Storage.PruneInterval }}"

# checkpoint_time_interval is the wall-clock gap between state-commit checkpoints.
checkpoint_time_interval = "{{ .Giga.Storage.CheckpointTimeInterval }}"

# checkpoint_block_interval places checkpoints on multiples of itself; 0 disables the rule.
checkpoint_block_interval = {{ .Giga.Storage.CheckpointBlockInterval }}

# block_db_retention is the failsafe minimum age before pruned BlockDB records may be reclaimed.
block_db_retention = "{{ .Giga.Storage.BlockDBRetention }}"

# block_db_gc_period is how often BlockDB garbage collection runs once data is eligible.
block_db_gc_period = "{{ .Giga.Storage.BlockDBGCPeriod }}"
`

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
	storageConfig.PruningConfig.BlockDBLookbackWindow = optionFromPtr(c.BlockDBLookbackWindow)
	storageConfig.PruningConfig.ReceiptDBLookbackWindow = optionFromPtr(c.ReceiptDBLookbackWindow)
	storageConfig.PruningConfig.StateWALLookbackWindow = optionFromPtr(c.StateWALLookbackWindow)
	storageConfig.PruningConfig.HistoricalStateLookbackWindow = optionFromPtr(c.HistoricalStateLookbackWindow)
	storageConfig.PruningConfig.AppHashVaultLookbackWindow = optionFromPtr(c.AppHashVaultLookbackWindow)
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

// toInt64Ptr casts v to an int64 and returns a pointer to it.
func toInt64Ptr(v interface{}) (*int64, error) {
	n, err := cast.ToInt64E(v)
	if err != nil {
		return nil, err
	}
	return &n, nil
}

// optionFromPtr returns the value p points at, or None when p is nil.
func optionFromPtr[T any](p *T) utils.Option[T] {
	if p == nil {
		return utils.None[T]()
	}
	return utils.Some(*p)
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

// StateSyncConfig is the [giga.state_sync] sub-table: whether this node uses giga state sync, where
// the giga state sync snapshots of its chain are, and whether it uploads them.
type StateSyncConfig struct {
	// Enabled runs a background task that writes a state sync proof file for each retained FlatKV
	// checkpoint, and the snapshot upload when SnapshotUpload is set. It does not create checkpoints.
	Enabled bool `mapstructure:"enabled"`

	// SnapshotBucket is the S3 bucket of the giga state sync snapshots, which seid statesync import
	// reads and the snapshot upload writes.
	SnapshotBucket string `mapstructure:"snapshot_bucket"`

	// SnapshotRegion is the AWS region of SnapshotBucket. Empty selects the region of the AWS SDK
	// default configuration.
	SnapshotRegion string `mapstructure:"snapshot_region"`

	// SnapshotUpload uploads snapshots of the FlatKV checkpoints to SnapshotBucket. It needs Enabled
	// and SnapshotBucket, and a node that is not a validator.
	SnapshotUpload bool `mapstructure:"snapshot_upload"`

	// SnapshotUploadInterval is the least time between two snapshot uploads of the chain to
	// SnapshotBucket, by any node. 0 uploads each checkpoint.
	SnapshotUploadInterval time.Duration `mapstructure:"snapshot_upload_interval"`
}

// The [giga.state_sync] keys.
const (
	FlagStateSyncEnabled                = "giga.state_sync.enabled"
	FlagStateSyncSnapshotBucket         = "giga.state_sync.snapshot_bucket"
	FlagStateSyncSnapshotRegion         = "giga.state_sync.snapshot_region"
	FlagStateSyncSnapshotUpload         = "giga.state_sync.snapshot_upload"
	FlagStateSyncSnapshotUploadInterval = "giga.state_sync.snapshot_upload_interval"
)

// defaultStateSyncConfig returns the [giga.state_sync] defaults.
func defaultStateSyncConfig() StateSyncConfig {
	return StateSyncConfig{
		Enabled:                false,
		SnapshotUploadInterval: time.Hour,
	}
}

// read sets the [giga.state_sync] keys that opts holds.
func (c *StateSyncConfig) read(opts AppOptions) error {
	var err error
	if v := opts.Get(FlagStateSyncEnabled); v != nil {
		if c.Enabled, err = cast.ToBoolE(v); err != nil {
			return fmt.Errorf("%s: %w", FlagStateSyncEnabled, err)
		}
	}
	if v := opts.Get(FlagStateSyncSnapshotBucket); v != nil {
		if c.SnapshotBucket, err = cast.ToStringE(v); err != nil {
			return fmt.Errorf("%s: %w", FlagStateSyncSnapshotBucket, err)
		}
	}
	if v := opts.Get(FlagStateSyncSnapshotRegion); v != nil {
		if c.SnapshotRegion, err = cast.ToStringE(v); err != nil {
			return fmt.Errorf("%s: %w", FlagStateSyncSnapshotRegion, err)
		}
	}
	if v := opts.Get(FlagStateSyncSnapshotUpload); v != nil {
		if c.SnapshotUpload, err = cast.ToBoolE(v); err != nil {
			return fmt.Errorf("%s: %w", FlagStateSyncSnapshotUpload, err)
		}
	}
	if v := opts.Get(FlagStateSyncSnapshotUploadInterval); v != nil {
		if c.SnapshotUploadInterval, err = cast.ToDurationE(v); err != nil {
			return fmt.Errorf("%s: %w", FlagStateSyncSnapshotUploadInterval, err)
		}
	}
	return nil
}

// validate reports the first [giga.state_sync] setting a Giga node cannot start with.
func (c StateSyncConfig) validate() error {
	if c.SnapshotUpload && !c.Enabled {
		return fmt.Errorf("%s: needs %s = true", FlagStateSyncSnapshotUpload, FlagStateSyncEnabled)
	}
	if c.SnapshotUpload && c.SnapshotBucket == "" {
		return fmt.Errorf("%s: needs %s", FlagStateSyncSnapshotUpload, FlagStateSyncSnapshotBucket)
	}
	if c.SnapshotUploadInterval < 0 {
		return fmt.Errorf("%s: must be >= 0, got %s", FlagStateSyncSnapshotUploadInterval, c.SnapshotUploadInterval)
	}
	return nil
}

// stateSyncConfigTemplate is the [giga.state_sync] part of ConfigTemplate.
const stateSyncConfigTemplate = `
[giga.state_sync]
# These keys are for giga state sync from snapshots of FlatKV checkpoints. They are not the
# Tendermint state sync snapshots of the [state-sync] section.
# enabled runs a background task that writes a state sync proof file for each retained FlatKV
# checkpoint, and the snapshot upload below when snapshot_upload = true. It does not create
# checkpoints.
enabled = {{ .Giga.StateSync.Enabled }}
# snapshot_bucket is the S3 bucket of the giga state sync snapshots of this chain:
# giga-state-sync/<chain-id>/<height>.tar, with the height in 20 digits, and
# giga-state-sync/<chain-id>/latest.txt, which holds the newest height. seid statesync import and
# seid statesync check read it. The AWS credentials come from the AWS SDK default chain. When the
# chain finds none, seid statesync import sends unsigned requests, which a bucket that grants
# public read answers.
snapshot_bucket = "{{ .Giga.StateSync.SnapshotBucket }}"
# snapshot_region is the AWS region of snapshot_bucket. Empty uses the region of the AWS SDK
# default configuration.
snapshot_region = "{{ .Giga.StateSync.SnapshotRegion }}"
# snapshot_upload uploads a snapshot of the newest checkpoint that has a state sync proof file to
# snapshot_bucket, and then writes its height to latest.txt. It needs enabled = true and
# snapshot_bucket, and a validator refuses to start with it. Many nodes of one chain can set it: a
# node uploads only while it holds the upload claim of the chain in the bucket, and no node
# replaces a snapshot or moves latest.txt back.
snapshot_upload = {{ .Giga.StateSync.SnapshotUpload }}
# snapshot_upload_interval is the least time between two snapshot uploads of this chain, measured
# from the last write of latest.txt by any node. 0 uploads each checkpoint.
snapshot_upload_interval = "{{ .Giga.StateSync.SnapshotUploadInterval }}"
`

// ArchiveConfig is the [giga.archive] sub-table: the ClickHouse history archive this node writes
// its blocks to.
type ArchiveConfig struct {
	// ClickHouseAddr is the archive's ClickHouse native-protocol address, host:port. Empty
	// disables the archive.
	ClickHouseAddr string `mapstructure:"clickhouse_addr"`
	// Database is the ClickHouse database holding this chain's archive.
	Database string `mapstructure:"database"`
	// User and Password authenticate to ClickHouse.
	User     string `mapstructure:"user"`
	Password string `mapstructure:"password"`
}

// The [giga.archive] keys.
const (
	FlagArchiveClickHouseAddr = "giga.archive.clickhouse_addr"
	FlagArchiveDatabase       = "giga.archive.database"
	FlagArchiveUser           = "giga.archive.user"
	FlagArchivePassword       = "giga.archive.password" //nolint:gosec // a config key, not a credential
)

// defaultArchiveConfig returns the [giga.archive] defaults.
func defaultArchiveConfig() ArchiveConfig {
	return ArchiveConfig{
		Database: "sei_archive",
		User:     "default",
	}
}

// read sets the [giga.archive] keys that opts holds.
func (c *ArchiveConfig) read(opts AppOptions) error {
	var err error
	if v := opts.Get(FlagArchiveClickHouseAddr); v != nil {
		if c.ClickHouseAddr, err = cast.ToStringE(v); err != nil {
			return fmt.Errorf("%s: %w", FlagArchiveClickHouseAddr, err)
		}
	}
	if v := opts.Get(FlagArchiveDatabase); v != nil {
		if c.Database, err = cast.ToStringE(v); err != nil {
			return fmt.Errorf("%s: %w", FlagArchiveDatabase, err)
		}
	}
	if v := opts.Get(FlagArchiveUser); v != nil {
		if c.User, err = cast.ToStringE(v); err != nil {
			return fmt.Errorf("%s: %w", FlagArchiveUser, err)
		}
	}
	if v := opts.Get(FlagArchivePassword); v != nil {
		if c.Password, err = cast.ToStringE(v); err != nil {
			return fmt.Errorf("%s: %w", FlagArchivePassword, err)
		}
	}
	return nil
}

// validate reports the first [giga.archive] setting a Giga node cannot start with.
func (c ArchiveConfig) validate() error {
	if c.Enabled() && c.Database == "" {
		return fmt.Errorf("%s: must be set when %s is", FlagArchiveDatabase, FlagArchiveClickHouseAddr)
	}
	return nil
}

// archiveConfigTemplate is the [giga.archive] part of ConfigTemplate.
const archiveConfigTemplate = `
[giga.archive]
# clickhouse_addr is the ClickHouse native-protocol address (host:port) of the history archive
# this node writes its blocks to. Empty disables the archive. Block execution waits for an
# archive that falls behind, so do not enable it on a validator.
clickhouse_addr = "{{ .Giga.Archive.ClickHouseAddr }}"

# database is the ClickHouse database holding this chain's archive: letters, digits and
# underscores.
database = "{{ .Giga.Archive.Database }}"

# user and password authenticate to ClickHouse.
user = "{{ .Giga.Archive.User }}"
password = {{ printf "%q" .Giga.Archive.Password }}
`

// Enabled reports whether an archive is configured.
func (c ArchiveConfig) Enabled() bool { return c.ClickHouseAddr != "" }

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

// DataLakeConfig is the [giga.data_lake] sub-table: which data lake stores this node writes, and how.
type DataLakeConfig struct {
	// Enabled writes each data lake store whose switch is set. When it is not set, no data lake store is written.
	// A validator refuses to start with it set.
	Enabled bool `mapstructure:"enabled"`
	// BucketURL is the URL of the bucket every data lake store is kept in. Its scheme selects the storage service.
	BucketURL string `mapstructure:"bucket_url"`
	// StoreBlocks writes the block store's blocks.
	StoreBlocks bool `mapstructure:"store_blocks"`
	// StoreAppQCs writes the block store's AppQCs.
	StoreAppQCs bool `mapstructure:"store_app_qcs"`
	// StoreStateChanges writes the state changes of each block the node commits.
	StoreStateChanges bool `mapstructure:"store_state_changes"`
	// StoreAppHashes writes the app hash data of each block the node stores in its app hash vault.
	StoreAppHashes bool `mapstructure:"store_app_hashes"`
	// StateChangesMaxValueBytes is the largest value, in bytes, the state changes data lake store writes or reads.
	// 0 disables the limit.
	StateChangesMaxValueBytes uint64 `mapstructure:"state_changes_max_value_bytes"`
	// BlocksBatchSize is the number of blocks each object of the blocks data lake store holds.
	BlocksBatchSize uint64 `mapstructure:"blocks_batch_size"`
	// AppQCsBatchSize is the number of AppQCs each object of the AppQCs data lake store holds.
	AppQCsBatchSize uint64 `mapstructure:"app_qcs_batch_size"`
	// StateChangesBatchSize is the number of blocks each object of the state changes data lake store holds.
	StateChangesBatchSize uint64 `mapstructure:"state_changes_batch_size"`
	// AppHashesBatchSize is the number of blocks each object of the app hashes data lake store holds.
	AppHashesBatchSize uint64 `mapstructure:"app_hashes_batch_size"`
}

// The [giga.data_lake] keys.
const (
	FlagDataLakeEnabled                   = "giga.data_lake.enabled"
	FlagDataLakeBucketURL                 = "giga.data_lake.bucket_url"
	FlagDataLakeStoreBlocks               = "giga.data_lake.store_blocks"
	FlagDataLakeStoreAppQCs               = "giga.data_lake.store_app_qcs"
	FlagDataLakeStoreStateChanges         = "giga.data_lake.store_state_changes"
	FlagDataLakeStoreAppHashes            = "giga.data_lake.store_app_hashes"
	FlagDataLakeStateChangesMaxValueBytes = "giga.data_lake.state_changes_max_value_bytes"
	FlagDataLakeBlocksBatchSize           = "giga.data_lake.blocks_batch_size"
	FlagDataLakeAppQCsBatchSize           = "giga.data_lake.app_qcs_batch_size"
	FlagDataLakeStateChangesBatchSize     = "giga.data_lake.state_changes_batch_size"
	FlagDataLakeAppHashesBatchSize        = "giga.data_lake.app_hashes_batch_size"
)

// defaultDataLakeConfig returns the [giga.data_lake] defaults.
func defaultDataLakeConfig() DataLakeConfig {
	stores := datalake.DefaultGigaDataLakeConfig()
	return DataLakeConfig{
		Enabled:                   false,
		StoreBlocks:               true,
		StoreAppQCs:               true,
		StoreStateChanges:         false,
		StoreAppHashes:            false,
		StateChangesMaxValueBytes: stores.StateChangeConfig.MaxValueSize,
		BlocksBatchSize:           stores.BlockConfig.BatchSize,
		AppQCsBatchSize:           stores.AppQCConfig.BatchSize,
		StateChangesBatchSize:     stores.StateChangeConfig.BatchSize,
		AppHashesBatchSize:        stores.AppHashConfig.BatchSize,
	}
}

// read sets the [giga.data_lake] keys that opts holds.
func (c *DataLakeConfig) read(opts AppOptions) error {
	var err error
	if v := opts.Get(FlagDataLakeEnabled); v != nil {
		if c.Enabled, err = cast.ToBoolE(v); err != nil {
			return fmt.Errorf("%s: %w", FlagDataLakeEnabled, err)
		}
	}
	if v := opts.Get(FlagDataLakeBucketURL); v != nil {
		if c.BucketURL, err = cast.ToStringE(v); err != nil {
			return fmt.Errorf("%s: %w", FlagDataLakeBucketURL, err)
		}
	}
	if v := opts.Get(FlagDataLakeStoreBlocks); v != nil {
		if c.StoreBlocks, err = cast.ToBoolE(v); err != nil {
			return fmt.Errorf("%s: %w", FlagDataLakeStoreBlocks, err)
		}
	}
	if v := opts.Get(FlagDataLakeStoreAppQCs); v != nil {
		if c.StoreAppQCs, err = cast.ToBoolE(v); err != nil {
			return fmt.Errorf("%s: %w", FlagDataLakeStoreAppQCs, err)
		}
	}
	if v := opts.Get(FlagDataLakeStoreStateChanges); v != nil {
		if c.StoreStateChanges, err = cast.ToBoolE(v); err != nil {
			return fmt.Errorf("%s: %w", FlagDataLakeStoreStateChanges, err)
		}
	}
	if v := opts.Get(FlagDataLakeStoreAppHashes); v != nil {
		if c.StoreAppHashes, err = cast.ToBoolE(v); err != nil {
			return fmt.Errorf("%s: %w", FlagDataLakeStoreAppHashes, err)
		}
	}
	if v := opts.Get(FlagDataLakeStateChangesMaxValueBytes); v != nil {
		if c.StateChangesMaxValueBytes, err = cast.ToUint64E(v); err != nil {
			return fmt.Errorf("%s: %w", FlagDataLakeStateChangesMaxValueBytes, err)
		}
	}
	if v := opts.Get(FlagDataLakeBlocksBatchSize); v != nil {
		if c.BlocksBatchSize, err = cast.ToUint64E(v); err != nil {
			return fmt.Errorf("%s: %w", FlagDataLakeBlocksBatchSize, err)
		}
	}
	if v := opts.Get(FlagDataLakeAppQCsBatchSize); v != nil {
		if c.AppQCsBatchSize, err = cast.ToUint64E(v); err != nil {
			return fmt.Errorf("%s: %w", FlagDataLakeAppQCsBatchSize, err)
		}
	}
	if v := opts.Get(FlagDataLakeStateChangesBatchSize); v != nil {
		if c.StateChangesBatchSize, err = cast.ToUint64E(v); err != nil {
			return fmt.Errorf("%s: %w", FlagDataLakeStateChangesBatchSize, err)
		}
	}
	if v := opts.Get(FlagDataLakeAppHashesBatchSize); v != nil {
		if c.AppHashesBatchSize, err = cast.ToUint64E(v); err != nil {
			return fmt.Errorf("%s: %w", FlagDataLakeAppHashesBatchSize, err)
		}
	}
	return nil
}

// validate reports the first [giga.data_lake] setting a Giga node cannot start with.
func (c DataLakeConfig) validate() error {
	if c.Enabled && c.BucketURL == "" {
		return fmt.Errorf("%s: needs %s", FlagDataLakeEnabled, FlagDataLakeBucketURL)
	}
	return nil
}

// dataLakeConfigTemplate is the [giga.data_lake] part of ConfigTemplate.
const dataLakeConfigTemplate = `
[giga.data_lake]
# enabled writes this node's records to the data lake: each data lake store below whose store_ switch
# is set. When it is false, no data lake store is written. Writing runs in the background, but the
# node slows to the data lake's pace when it falls behind and stops when it fails, and a node whose
# bucket cannot be opened refuses to start. A validator refuses to start with it enabled.
enabled = {{ .Giga.DataLake.Enabled }}

# bucket_url is the URL of the bucket every data lake store is kept in. Its scheme selects the storage
# service, whose driver takes the credentials from the node's environment. Each node needs a bucket
# of its own, or its own path in one: add a prefix=<path>/ query parameter to the URL.
bucket_url = {{ printf "%q" .Giga.DataLake.BucketURL }}

# store_blocks writes every block the block store writes, keyed by road height and stored as the
# bytes the block store holds, in the blocks/ directory of the bucket.
store_blocks = {{ .Giga.DataLake.StoreBlocks }}

# store_app_qcs writes every AppQC the block store writes, keyed by road height and stored as the
# bytes the block store holds, in the app_qcs/ directory of the bucket.
store_app_qcs = {{ .Giga.DataLake.StoreAppQCs }}

# store_state_changes writes the state changes of every block the node commits, keyed by block
# number and stored as the block's serialized mutations, in the state_changes/ directory of the
# bucket.
store_state_changes = {{ .Giga.DataLake.StoreStateChanges }}

# store_app_hashes writes the app hash data of every block the node stores in its app hash vault,
# keyed by block number and stored as the canonical serialization of the block's app hash data, in
# the app_hashes/ directory of the bucket.
store_app_hashes = {{ .Giga.DataLake.StoreAppHashes }}

# state_changes_max_value_bytes caps the size, in bytes, of the serialized state changes of one block.
# The node stops at a block whose state changes exceed it. 0 disables the limit.
state_changes_max_value_bytes = {{ .Giga.DataLake.StateChangesMaxValueBytes }}

# blocks_batch_size, app_qcs_batch_size, state_changes_batch_size and app_hashes_batch_size set how
# many records each object of a data lake store holds. A record becomes durable only once its whole
# object is written, so a larger batch means fewer, larger objects and a longer wait. A change takes
# effect at the store's first batch after the node starts, and the store records it.
blocks_batch_size = {{ .Giga.DataLake.BlocksBatchSize }}
app_qcs_batch_size = {{ .Giga.DataLake.AppQCsBatchSize }}
state_changes_batch_size = {{ .Giga.DataLake.StateChangesBatchSize }}
app_hashes_batch_size = {{ .Giga.DataLake.AppHashesBatchSize }}
`

// GigaDataLakeConfig returns the config of the data lake stores these settings enable.
func (c DataLakeConfig) GigaDataLakeConfig() datalake.GigaDataLakeConfig {
	return datalake.NewGigaDataLakeConfig(c.Enabled, c.BucketURL, c.StoreBlocks, c.StoreAppQCs, c.StoreStateChanges,
		c.StoreAppHashes, c.StateChangesMaxValueBytes, c.BlocksBatchSize, c.AppQCsBatchSize,
		c.StateChangesBatchSize, c.AppHashesBatchSize)
}
