package config

import (
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/sei-protocol/sei-chain/sei-db/common/utils"
	tmutils "github.com/sei-protocol/sei-chain/sei-tendermint/libs/utils"
)

// TestDefaultGigaStorageConfigDirectories pins Giga's EVM-only SS layout: history is an
// undo log under EVMDBDirectory. Giga does not use composite, so DBDirectory stays empty
// and EVMSplit stays at its default.
func TestDefaultGigaStorageConfigDirectories(t *testing.T) {
	home := t.TempDir()
	cfg, err := DefaultGigaStorageConfig(home)
	require.NoError(t, err)

	require.Equal(t, home, cfg.HomePath)
	require.False(t, cfg.SSConfig.EVMSplit)
	require.Empty(t, cfg.SSConfig.DBDirectory)
	require.Equal(t, utils.GetEVMStateStorePath(home, cfg.SSConfig.Backend), cfg.SSConfig.EVMDBDirectory)

	require.Equal(t, utils.GetFlatKVPath(home), cfg.FlatKVConfig.DataDir)
	require.Equal(t, utils.GetReceiptStorePath(home, cfg.ReceiptDBConfig.Backend), cfg.ReceiptDBConfig.DBDirectory)
	require.NotNil(t, cfg.BlockDBConfig.Litt)
	require.Equal(t, []string{utils.GetBlockStorePath(home)}, cfg.BlockDBConfig.Litt.Paths)

	require.Equal(t,
		filepath.Join(home, "data", "state_store", "evm", "undolog"),
		cfg.SSConfig.EVMDBDirectory,
	)
}

func defaultGigaConfig(t *testing.T) *GigaStorageConfig {
	t.Helper()
	cfg, err := DefaultGigaStorageConfig(t.TempDir())
	require.NoError(t, err)
	cfg.AppHashBuilderConfig.ChainID = 713700
	return cfg
}

func TestAutobahnStorageConfig(t *testing.T) {
	storageConfig, err := AutobahnStorageConfig(t.TempDir())
	require.NoError(t, err)
	require.NotNil(t, storageConfig.FlatKVConfig)
	require.False(t, storageConfig.SSConfig.Enable)
	require.True(t, storageConfig.ReceiptDBConfig.Enable)
	require.NotNil(t, storageConfig.BlockDBConfig)
}

func TestTheDefaultConfigValidates(t *testing.T) {
	require.NoError(t, defaultGigaConfig(t).Validate())
}

// TestTheStoreConfigsAStoreCannotSupplyAreRequired covers the configs the manager
// dereferences: a nil one panics rather than failing.
func TestTheStoreConfigsAStoreCannotSupplyAreRequired(t *testing.T) {
	cfg := defaultGigaConfig(t)
	cfg.FlatKVConfig = nil
	require.ErrorContains(t, cfg.Validate(), "flatkv config is required")

	cfg = defaultGigaConfig(t)
	cfg.BlockDBConfig = nil
	require.ErrorContains(t, cfg.Validate(), "block db config is required")

	cfg = defaultGigaConfig(t)
	cfg.PruningConfig = nil
	require.ErrorContains(t, cfg.Validate(), "pruning config is required")
}

func TestAnInvalidStoreConfigIsReportedByItsOwnValidate(t *testing.T) {
	cfg := defaultGigaConfig(t)
	cfg.BlockDBConfig.RetentionTime = 0
	require.ErrorContains(t, cfg.Validate(), "block db config is invalid")

	cfg = defaultGigaConfig(t)
	cfg.PruningConfig.PruneInterval = 0
	require.ErrorContains(t, cfg.Validate(), "pruning config is invalid")
}

// TestTheDirectoriesAStoreDerivesFromAreRequired covers the two paths that are not rejected downstream:
// an empty one puts a database under the working directory instead of the home directory.
func TestTheDirectoriesAStoreDerivesFromAreRequired(t *testing.T) {
	cfg := defaultGigaConfig(t)
	cfg.FlatKVConfig.DataDir = ""
	require.ErrorContains(t, cfg.Validate(), "flatkv data dir is required")

	cfg = defaultGigaConfig(t)
	cfg.SSConfig.EVMDBDirectory = ""
	require.ErrorContains(t, cfg.Validate(), "state store EVM db directory is required")
}

// TestTheDefaultFlatKVConfigIsNotValidatedAsWritten records why Validate checks DataDir rather than
// calling FlatKVConfig.Validate: the commit store resolves the nested database directories from DataDir
// first, so the config Giga hands it does not pass that check until it has.
func TestTheDefaultFlatKVConfigIsNotValidatedAsWritten(t *testing.T) {
	cfg := defaultGigaConfig(t)

	require.NoError(t, cfg.Validate())
	require.Error(t, cfg.FlatKVConfig.Validate())
}

func TestExternalPruningMustBeTrue(t *testing.T) {
	cfg := defaultGigaConfig(t)
	cfg.FlatKVConfig.ExternalPruning = false
	require.ErrorContains(t, cfg.Validate(), "flatkv ExternalPruning must be true")

	cfg = defaultGigaConfig(t)
	cfg.SSConfig.ExternalPruning = false
	require.ErrorContains(t, cfg.Validate(), "state store ExternalPruning must be true")
	cfg.SSConfig.Enable = false
	require.NoError(t, cfg.Validate())

	cfg = defaultGigaConfig(t)
	cfg.ReceiptDBConfig.ExternalPruning = false
	require.ErrorContains(t, cfg.Validate(), "receipt store ExternalPruning must be true")
	cfg.ReceiptDBConfig.Enable = false
	require.NoError(t, cfg.Validate())
}

// TestTheReceiptStoreCannotOutliveTheBlockStore covers the per-store lookback windows: receipts are
// served only together with their block, so a receipt store that keeps more history than the block
// store is refused, and a disabled one is not checked.
func TestTheReceiptStoreCannotOutliveTheBlockStore(t *testing.T) {
	for _, tc := range []struct {
		name            string
		global          int64
		blocks          tmutils.Option[int64]
		receipts        tmutils.Option[int64]
		wantErrContains string
	}{
		{name: "no overrides", global: 100},
		{name: "receipts shorter than the global window", global: 100, receipts: tmutils.Some[int64](50)},
		{name: "blocks longer than the global window", global: 100, blocks: tmutils.Some[int64](200), receipts: tmutils.Some[int64](150)},
		{name: "equal windows", global: 100, blocks: tmutils.Some[int64](70), receipts: tmutils.Some[int64](70)},
		{name: "blocks keep everything", global: 100, blocks: tmutils.Some[int64](-1), receipts: tmutils.Some[int64](-1)},
		{name: "receipts longer than blocks", global: 100, blocks: tmutils.Some[int64](50), wantErrContains: "receipt store"},
		{name: "receipts longer than the global window", global: 100, receipts: tmutils.Some[int64](101), wantErrContains: "receipt store"},
		{name: "receipts keep everything", global: 100, receipts: tmutils.Some[int64](-1), wantErrContains: "receipt store"},
		{name: "receipts keep everything by default", global: -1, blocks: tmutils.Some[int64](0), wantErrContains: "receipt store"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := defaultGigaConfig(t)
			cfg.PruningConfig.LookbackWindow = tc.global
			cfg.PruningConfig.BlockDBLookbackWindow = tc.blocks
			cfg.PruningConfig.ReceiptDBLookbackWindow = tc.receipts
			if tc.wantErrContains == "" {
				require.NoError(t, cfg.Validate())
				return
			}
			require.ErrorContains(t, cfg.Validate(), tc.wantErrContains)
			cfg.ReceiptDBConfig.Enable = false
			require.NoError(t, cfg.Validate(), "a disabled receipt store keeps no history")
		})
	}
}

// TestAScheduleThatPicksNoHeightIsRefused covers the config that reads as merely conservative and is
// not: the schedule supersedes each store's own interval, so an empty one snapshots nothing at all.
func TestAScheduleThatPicksNoHeightIsRefused(t *testing.T) {
	cfg := defaultGigaConfig(t)
	cfg.CheckpointConfig = CheckpointConfig{}

	require.ErrorContains(t, cfg.Validate(), "checkpoint config must set a time interval")

	cfg.CheckpointConfig.BlockInterval = 1_000
	require.NoError(t, cfg.Validate())

	cfg.CheckpointConfig = CheckpointConfig{TimeInterval: time.Minute}
	require.NoError(t, cfg.Validate())
}

func TestDefaultGigaStorageConfigShardsTheFlatKVViews(t *testing.T) {
	cfg, err := DefaultGigaStorageConfig(t.TempDir())
	require.NoError(t, err)
	require.Equal(t, uint64(gigaFlatKVViewShards), cfg.FlatKVConfig.AccountStoreConfig.ShardCount)
	require.Equal(t, uint64(gigaFlatKVViewShards), cfg.FlatKVConfig.StorageStoreConfig.ShardCount)
	require.NoError(t, cfg.FlatKVConfig.AccountStoreConfig.Validate())
	require.NoError(t, cfg.FlatKVConfig.StorageStoreConfig.Validate())
}
