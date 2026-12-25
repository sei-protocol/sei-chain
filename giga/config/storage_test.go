package config_test

import (
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	gigaconfig "github.com/sei-protocol/sei-chain/giga/config"
	seidbconfig "github.com/sei-protocol/sei-chain/sei-db/config"
	"github.com/sei-protocol/sei-chain/sei-db/db_engine/litt"
	"github.com/sei-protocol/sei-chain/sei-tendermint/autobahn/blockstore"
	"github.com/sei-protocol/sei-chain/sei-tendermint/libs/utils"
)

const testEVMChainID = 713700

func TestStorageConfigResolveMode(t *testing.T) {
	for _, tc := range []struct {
		fullNode bool
		pinned   string
		want     string
	}{
		{false, gigaconfig.StorageModeAuto, gigaconfig.StorageModeValidator},
		{true, gigaconfig.StorageModeAuto, gigaconfig.StorageModeFull},
		{false, gigaconfig.StorageModeFull, gigaconfig.StorageModeFull},
		{true, gigaconfig.StorageModeValidator, gigaconfig.StorageModeValidator},
	} {
		storage := gigaconfig.StorageConfig{Mode: tc.pinned}
		require.Equal(t, tc.want, storage.ResolveMode(tc.fullNode))
	}
}

func TestStorageConfigDefaultsMatchAutobahnStorageConfig(t *testing.T) {
	dir := t.TempDir()
	want, err := seidbconfig.AutobahnStorageConfig(dir)
	require.NoError(t, err)
	got, err := gigaconfig.DefaultConfig.Storage.GigaStorageConfig(dir, false, 1, testEVMChainID)
	require.NoError(t, err)
	require.Equal(t, want.SSConfig.Enable, got.SSConfig.Enable)
	require.Equal(t, want.ReceiptDBConfig.Enable, got.ReceiptDBConfig.Enable)
	require.Equal(t, want.PruningConfig, got.PruningConfig)
	require.Equal(t, want.CheckpointConfig, got.CheckpointConfig)
	require.Equal(t, uint64(1), got.AppHashBuilderConfig.GigaActivationHeight)
	require.Equal(t, uint64(testEVMChainID), got.AppHashBuilderConfig.ChainID)
}

func TestStorageConfigAppliesSection(t *testing.T) {
	storage := gigaconfig.StorageConfig{
		Mode:                    gigaconfig.StorageModeAuto,
		Receipts:                true,
		RollbackWindow:          42,
		LookbackWindow:          7,
		PruneInterval:           time.Second,
		CheckpointTimeInterval:  time.Minute,
		CheckpointBlockInterval: 9,
	}
	got, err := storage.GigaStorageConfig(t.TempDir(), true, 1, testEVMChainID)
	require.NoError(t, err)
	require.True(t, got.SSConfig.Enable)
	require.True(t, got.ReceiptDBConfig.Enable)
	require.Equal(t, uint64(42), got.PruningConfig.RollbackWindow)
	require.Equal(t, int64(7), got.PruningConfig.LookbackWindow)
	require.Equal(t, time.Second, got.PruningConfig.PruneInterval)
	require.Equal(t, time.Minute, got.CheckpointConfig.TimeInterval)
	require.Equal(t, int64(9), got.CheckpointConfig.BlockInterval)

	got, err = storage.GigaStorageConfig(t.TempDir(), false, 1, testEVMChainID)
	require.NoError(t, err)
	require.False(t, got.SSConfig.Enable)
	require.True(t, got.ReceiptDBConfig.Enable)

	storage.Receipts = false
	got, err = storage.GigaStorageConfig(t.TempDir(), true, 1, testEVMChainID)
	require.NoError(t, err)
	require.True(t, got.SSConfig.Enable)
	require.False(t, got.ReceiptDBConfig.Enable)
	require.NoError(t, got.Validate())
}

func TestStorageConfigAppliesLookbackWindowOverrides(t *testing.T) {
	storage := gigaconfig.DefaultConfig.Storage
	storage.LookbackWindow = 7
	storage.ReceiptDBLookbackWindow = ptr(int64(5))
	storage.StateWALLookbackWindow = ptr(int64(0))
	storage.AppHashVaultLookbackWindow = ptr(int64(-1))

	got, err := storage.GigaStorageConfig(t.TempDir(), true, 1, testEVMChainID)
	require.NoError(t, err)
	require.NoError(t, got.Validate())
	require.Equal(t, utils.Some[int64](5), got.PruningConfig.ReceiptDBLookbackWindow)
	require.Equal(t, utils.Some[int64](0), got.PruningConfig.StateWALLookbackWindow)
	require.Equal(t, utils.Some[int64](-1), got.PruningConfig.AppHashVaultLookbackWindow)
	require.Equal(t, utils.None[int64](), got.PruningConfig.BlockDBLookbackWindow)
	require.Equal(t, utils.None[int64](), got.PruningConfig.HistoricalStateLookbackWindow)
	require.Equal(t, int64(7), got.PruningConfig.LookbackWindow, "the block store falls back to LookbackWindow")
}

func TestStorageConfigReceiptDBRetention(t *testing.T) {
	storage := gigaconfig.DefaultConfig.Storage
	got, err := storage.GigaStorageConfig(t.TempDir(), true, 1, 1)
	require.NoError(t, err)
	require.Equal(t, time.Hour, got.ReceiptDBConfig.LittRetention)
	storage.ReceiptDBRetention = 2 * time.Minute
	got, err = storage.GigaStorageConfig(t.TempDir(), true, 1, 1)
	require.NoError(t, err)
	require.Equal(t, 2*time.Minute, got.ReceiptDBConfig.LittRetention)
}

func TestStorageConfigBlockDBConfigOverrides(t *testing.T) {
	storage := gigaconfig.StorageConfig{
		BlockDBRetention: 30 * time.Second,
		BlockDBGCPeriod:  5 * time.Second,
	}
	got, err := storage.BlockDBConfig(filepath.Join(t.TempDir(), "blockdb"))
	require.NoError(t, err)
	require.NotNil(t, got.Litt)
	require.Equal(t, 30*time.Second, got.RetentionTime)
	require.Equal(t, 5*time.Second, got.Litt.GCPeriod)
	require.True(t, got.Litt.Fsync)
}

func TestStorageConfigBlockDBConfigZeroKeepsDefaults(t *testing.T) {
	got, err := gigaconfig.StorageConfig{}.BlockDBConfig(filepath.Join(t.TempDir(), "blockdb"))
	require.NoError(t, err)
	require.NotNil(t, got.Litt)
	require.Equal(t, blockstore.DefaultRetentionTime, got.RetentionTime)
	require.Equal(t, litt.DefaultConfigNoPaths().GCPeriod, got.Litt.GCPeriod)
	require.True(t, got.Litt.Fsync)
}
