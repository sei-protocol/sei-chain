package bootstrap

import (
	"fmt"
	"time"

	"github.com/spf13/cast"

	"github.com/sei-protocol/sei-chain/sei-db/config"
	"github.com/sei-protocol/sei-chain/sei-db/db_engine/litt"
	"github.com/sei-protocol/sei-chain/sei-tendermint/autobahn/blockstore"
)

// TODO: delete this file when the config framework is overhauled.
//
// It exists to parse the storage settings from app.toml with today's config framework.

// Storage modes an operator may pin. The empty string follows the node's own mode.
const (
	StorageModeAuto      = ""
	StorageModeValidator = "validator"
	StorageModeFull      = "full"
)

// The keys ReadStorageBootstrapConfig() resolves.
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
	FlagArchiveClickHouseAddr          = "giga.archive.clickhouse_addr"
	FlagArchiveDatabase                = "giga.archive.database"
	FlagArchiveUser                    = "giga.archive.user"
	FlagArchivePassword                = "giga.archive.password" //nolint:gosec // a config key, not a credential
	FlagDataLakeEnabled                = "giga.data_lake.enabled"
	FlagDataLakeBucketURL              = "giga.data_lake.bucket_url"
	FlagDataLakeStoreBlocks            = "giga.data_lake.store_blocks"
	FlagDataLakeStoreAppQCs            = "giga.data_lake.store_app_qcs"
)

// StorageBootstrapConfig is the storage settings of a Giga node as parsed from app.toml: the
// [giga.storage], [giga.archive] and [giga.data_lake] sub-tables. It is temporary, and goes away
// when the config framework is overhauled.
type StorageBootstrapConfig struct {
	// Stores is the [giga.storage] sub-table.
	Stores StoresBootstrapConfig `mapstructure:"storage"`
	// Archive is the [giga.archive] sub-table.
	Archive ArchiveBootstrapConfig `mapstructure:"archive"`
	// DataLake is the [giga.data_lake] sub-table.
	DataLake DataLakeBootstrapConfig `mapstructure:"data_lake"`
}

// StoresBootstrapConfig is the [giga.storage] sub-table: retention and layout of the Giga stores.
type StoresBootstrapConfig struct {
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

// ArchiveBootstrapConfig is the [giga.archive] sub-table: the ClickHouse history archive this node writes
// its blocks to.
type ArchiveBootstrapConfig struct {
	// ClickHouseAddr is the archive's ClickHouse native-protocol address, host:port. Empty
	// disables the archive.
	ClickHouseAddr string `mapstructure:"clickhouse_addr"`
	// Database is the ClickHouse database holding this chain's archive.
	Database string `mapstructure:"database"`
	// User is the ClickHouse user the node authenticates as.
	User string `mapstructure:"user"`
	// Password is the ClickHouse password of User.
	Password string `mapstructure:"password"`
}

// DataLakeBootstrapConfig is the [giga.data_lake] sub-table: which data lake stores this node writes, and the bucket
// they are kept in.
type DataLakeBootstrapConfig struct {
	// Enabled writes each data lake store whose switch is set. When it is not set, no data lake store is written.
	// A validator refuses to start with it set.
	Enabled bool `mapstructure:"enabled"`
	// BucketURL is the URL of the bucket every data lake store is kept in. Its scheme selects the storage service.
	BucketURL string `mapstructure:"bucket_url"`
	// StoreBlocks writes the block store's blocks.
	StoreBlocks bool `mapstructure:"store_blocks"`
	// StoreAppQCs writes the block store's AppQCs.
	StoreAppQCs bool `mapstructure:"store_app_qcs"`
}

// Enabled reports whether an archive is configured.
func (c ArchiveBootstrapConfig) Enabled() bool { return c.ClickHouseAddr != "" }

// DefaultStorageBootstrapConfig returns the storage settings a Giga node runs when app.toml sets none. The
// [giga.storage] defaults are the sei-db ones, so there is a single place they are defined.
func DefaultStorageBootstrapConfig() StorageBootstrapConfig {
	gc := config.DefaultStorageGarbageCollectorConfig()
	cp := config.DefaultCheckpointConfig()
	return StorageBootstrapConfig{
		Stores: StoresBootstrapConfig{
			Mode:                    StorageModeAuto,
			Receipts:                true,
			RollbackWindow:          gc.RollbackWindow,
			LookbackWindow:          gc.LookbackWindow,
			PruneInterval:           gc.PruneInterval,
			CheckpointTimeInterval:  cp.TimeInterval,
			CheckpointBlockInterval: cp.BlockInterval,
			BlockDBRetention:        blockstore.DefaultRetentionTime,
			BlockDBGCPeriod:         litt.DefaultConfigNoPaths().GCPeriod,
		},
		Archive: ArchiveBootstrapConfig{
			Database: "sei_archive",
			User:     "default",
		},
		DataLake: DataLakeBootstrapConfig{
			Enabled:     false,
			StoreBlocks: true,
			StoreAppQCs: true,
		},
	}
}

// ReadStorageBootstrapConfig reads the storage settings from app options. An absent key keeps its default. It
// returns an error for a value that does not cast, or for settings Validate() rejects.
func ReadStorageBootstrapConfig(opts config.AppOptions) (StorageBootstrapConfig, error) {
	cfg := DefaultStorageBootstrapConfig()
	var err error
	if v := opts.Get(FlagStorageMode); v != nil {
		if cfg.Stores.Mode, err = cast.ToStringE(v); err != nil {
			return cfg, fmt.Errorf("%s: %w", FlagStorageMode, err)
		}
	}
	if v := opts.Get(FlagStorageReceipts); v != nil {
		if cfg.Stores.Receipts, err = cast.ToBoolE(v); err != nil {
			return cfg, fmt.Errorf("%s: %w", FlagStorageReceipts, err)
		}
	}
	if v := opts.Get(FlagStorageRollbackWindow); v != nil {
		if cfg.Stores.RollbackWindow, err = cast.ToUint64E(v); err != nil {
			return cfg, fmt.Errorf("%s: %w", FlagStorageRollbackWindow, err)
		}
	}
	if v := opts.Get(FlagStorageLookbackWindow); v != nil {
		if cfg.Stores.LookbackWindow, err = cast.ToInt64E(v); err != nil {
			return cfg, fmt.Errorf("%s: %w", FlagStorageLookbackWindow, err)
		}
	}
	if v := opts.Get(FlagStoragePruneInterval); v != nil {
		if cfg.Stores.PruneInterval, err = cast.ToDurationE(v); err != nil {
			return cfg, fmt.Errorf("%s: %w", FlagStoragePruneInterval, err)
		}
	}
	if v := opts.Get(FlagStorageCheckpointTimeInterval); v != nil {
		if cfg.Stores.CheckpointTimeInterval, err = cast.ToDurationE(v); err != nil {
			return cfg, fmt.Errorf("%s: %w", FlagStorageCheckpointTimeInterval, err)
		}
	}
	if v := opts.Get(FlagStorageCheckpointBlockInterval); v != nil {
		if cfg.Stores.CheckpointBlockInterval, err = cast.ToInt64E(v); err != nil {
			return cfg, fmt.Errorf("%s: %w", FlagStorageCheckpointBlockInterval, err)
		}
	}
	if v := opts.Get(FlagStorageBlockDBRetention); v != nil {
		if cfg.Stores.BlockDBRetention, err = cast.ToDurationE(v); err != nil {
			return cfg, fmt.Errorf("%s: %w", FlagStorageBlockDBRetention, err)
		}
	}
	if v := opts.Get(FlagStorageBlockDBGCPeriod); v != nil {
		if cfg.Stores.BlockDBGCPeriod, err = cast.ToDurationE(v); err != nil {
			return cfg, fmt.Errorf("%s: %w", FlagStorageBlockDBGCPeriod, err)
		}
	}
	if v := opts.Get(FlagArchiveClickHouseAddr); v != nil {
		if cfg.Archive.ClickHouseAddr, err = cast.ToStringE(v); err != nil {
			return cfg, fmt.Errorf("%s: %w", FlagArchiveClickHouseAddr, err)
		}
	}
	if v := opts.Get(FlagArchiveDatabase); v != nil {
		if cfg.Archive.Database, err = cast.ToStringE(v); err != nil {
			return cfg, fmt.Errorf("%s: %w", FlagArchiveDatabase, err)
		}
	}
	if v := opts.Get(FlagArchiveUser); v != nil {
		if cfg.Archive.User, err = cast.ToStringE(v); err != nil {
			return cfg, fmt.Errorf("%s: %w", FlagArchiveUser, err)
		}
	}
	if v := opts.Get(FlagArchivePassword); v != nil {
		if cfg.Archive.Password, err = cast.ToStringE(v); err != nil {
			return cfg, fmt.Errorf("%s: %w", FlagArchivePassword, err)
		}
	}
	if v := opts.Get(FlagDataLakeEnabled); v != nil {
		if cfg.DataLake.Enabled, err = cast.ToBoolE(v); err != nil {
			return cfg, fmt.Errorf("%s: %w", FlagDataLakeEnabled, err)
		}
	}
	if v := opts.Get(FlagDataLakeBucketURL); v != nil {
		if cfg.DataLake.BucketURL, err = cast.ToStringE(v); err != nil {
			return cfg, fmt.Errorf("%s: %w", FlagDataLakeBucketURL, err)
		}
	}
	if v := opts.Get(FlagDataLakeStoreBlocks); v != nil {
		if cfg.DataLake.StoreBlocks, err = cast.ToBoolE(v); err != nil {
			return cfg, fmt.Errorf("%s: %w", FlagDataLakeStoreBlocks, err)
		}
	}
	if v := opts.Get(FlagDataLakeStoreAppQCs); v != nil {
		if cfg.DataLake.StoreAppQCs, err = cast.ToBoolE(v); err != nil {
			return cfg, fmt.Errorf("%s: %w", FlagDataLakeStoreAppQCs, err)
		}
	}
	if err := cfg.Validate(); err != nil {
		return cfg, fmt.Errorf("invalid storage config: %w", err)
	}
	return cfg, nil
}

// Validate reports the first storage setting a Giga node cannot start with.
func (c StorageBootstrapConfig) Validate() error {
	switch c.Stores.Mode {
	case StorageModeAuto, StorageModeValidator, StorageModeFull:
	default:
		return fmt.Errorf("%s: %q is not one of %q, %q or empty", FlagStorageMode, c.Stores.Mode,
			StorageModeValidator, StorageModeFull)
	}
	if c.Stores.LookbackWindow < -1 {
		return fmt.Errorf("%s: must be >= 0, or -1 to keep all history, got %d", FlagStorageLookbackWindow,
			c.Stores.LookbackWindow)
	}
	if c.Stores.PruneInterval <= 0 {
		return fmt.Errorf("%s: must be positive, got %s", FlagStoragePruneInterval, c.Stores.PruneInterval)
	}
	if c.Stores.CheckpointTimeInterval <= 0 {
		return fmt.Errorf("%s: must be positive, got %s", FlagStorageCheckpointTimeInterval,
			c.Stores.CheckpointTimeInterval)
	}
	if c.Stores.CheckpointBlockInterval < 0 {
		return fmt.Errorf("%s: must be >= 0, got %d", FlagStorageCheckpointBlockInterval,
			c.Stores.CheckpointBlockInterval)
	}
	if c.Stores.BlockDBRetention <= 0 {
		return fmt.Errorf("%s: must be positive, got %s", FlagStorageBlockDBRetention,
			c.Stores.BlockDBRetention)
	}
	if c.Stores.BlockDBGCPeriod <= 0 {
		return fmt.Errorf("%s: must be positive, got %s", FlagStorageBlockDBGCPeriod,
			c.Stores.BlockDBGCPeriod)
	}
	if c.Archive.Enabled() && c.Archive.Database == "" {
		return fmt.Errorf("%s: must be set when %s is", FlagArchiveDatabase, FlagArchiveClickHouseAddr)
	}
	if c.DataLake.Enabled && c.DataLake.BucketURL == "" {
		return fmt.Errorf("%s: needs %s", FlagDataLakeEnabled, FlagDataLakeBucketURL)
	}
	return nil
}

// StorageBootstrapConfigTemplate is the TOML template for the [giga.storage], [giga.archive] and [giga.data_lake]
// sub-tables of app.toml, rendered with a StorageBootstrapConfig.
const StorageBootstrapConfigTemplate = `
[giga.storage]
# mode selects the store layout. "validator" skips the state store; "full" opens it
# for serving queries. Empty follows the node's mode in config.toml.
mode = "{{ .Stores.Mode }}"

# receipts opens the receipt store, which the node's EVM RPC serves transaction receipts,
# logs and fee history from. When false the node starts no EVM RPC, and refuses to start while a
# receipt store with history is on disk: move that directory away first.
receipts = {{ .Stores.Receipts }}

# rollback_window is how many blocks behind head the node must remain able to roll back to.
rollback_window = {{ .Stores.RollbackWindow }}

# lookback_window is how many queryable blocks are kept below the rollback window.
# -1 keeps all history.
lookback_window = {{ .Stores.LookbackWindow }}

# prune_interval is how often the storage garbage collector runs.
prune_interval = "{{ .Stores.PruneInterval }}"

# checkpoint_time_interval is the wall-clock gap between state-commit checkpoints.
checkpoint_time_interval = "{{ .Stores.CheckpointTimeInterval }}"

# checkpoint_block_interval places checkpoints on multiples of itself; 0 disables the rule.
checkpoint_block_interval = {{ .Stores.CheckpointBlockInterval }}

# block_db_retention is the failsafe minimum age before pruned BlockDB records may be reclaimed.
block_db_retention = "{{ .Stores.BlockDBRetention }}"

# block_db_gc_period is how often BlockDB garbage collection runs once data is eligible.
block_db_gc_period = "{{ .Stores.BlockDBGCPeriod }}"

[giga.archive]
# clickhouse_addr is the ClickHouse native-protocol address (host:port) of the history archive
# this node writes its blocks to. Empty disables the archive. Block execution waits for an
# archive that falls behind, so do not enable it on a validator.
clickhouse_addr = "{{ .Archive.ClickHouseAddr }}"

# database is the ClickHouse database holding this chain's archive: letters, digits and
# underscores.
database = "{{ .Archive.Database }}"

# user and password authenticate to ClickHouse.
user = "{{ .Archive.User }}"
password = {{ printf "%q" .Archive.Password }}

[giga.data_lake]
# enabled writes this node's records to the data lake: each data lake store below whose store_ switch
# is set. When it is false, no data lake store is written. Writing runs in the background, but the
# node slows to the data lake's pace when it falls behind and stops when it fails, and a node whose
# bucket cannot be opened refuses to start. A validator refuses to start with it enabled.
enabled = {{ .DataLake.Enabled }}

# bucket_url is the URL of the bucket every data lake store is kept in. Its scheme selects the storage
# service, whose driver takes the credentials from the node's environment. Each node needs a bucket
# of its own, or its own path in one: add a prefix=<path>/ query parameter to the URL.
bucket_url = {{ printf "%q" .DataLake.BucketURL }}

# store_blocks writes every block the block store writes, keyed by road height and stored as the
# bytes the block store holds, in the blocks/ directory of the bucket.
store_blocks = {{ .DataLake.StoreBlocks }}

# store_app_qcs writes every AppQC the block store writes, keyed by road height and stored as the
# bytes the block store holds, in the app_qcs/ directory of the bucket.
store_app_qcs = {{ .DataLake.StoreAppQCs }}
`
