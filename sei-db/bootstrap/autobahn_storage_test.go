package bootstrap

import (
	"context"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/sei-protocol/sei-chain/sei-db/db_engine/litt"
	"github.com/sei-protocol/sei-chain/sei-tendermint/autobahn/blockstore"
	"github.com/sei-protocol/sei-chain/sei-tendermint/libs/utils"
)

const testEVMChainID = 713700

func TestResolveStorageMode(t *testing.T) {
	for _, tc := range []struct {
		fullNode bool
		pinned   string
		want     string
	}{
		{false, StorageModeAuto, StorageModeValidator},
		{true, StorageModeAuto, StorageModeFull},
		{false, StorageModeFull, StorageModeFull},
		{true, StorageModeValidator, StorageModeValidator},
	} {
		require.Equal(t, tc.want, resolveStorageMode(tc.fullNode, tc.pinned))
	}
}

func TestBuildAutobahnStorageConfigAppliesSection(t *testing.T) {
	stores := StoresBootstrapConfig{
		Mode:                    StorageModeAuto,
		Receipts:                true,
		RollbackWindow:          42,
		LookbackWindow:          7,
		PruneInterval:           time.Second,
		CheckpointTimeInterval:  time.Minute,
		CheckpointBlockInterval: 9,
	}
	got, err := BuildAutobahnStorageConfig(stores, t.TempDir(), true, testEVMChainID, 1)
	require.NoError(t, err)
	require.True(t, got.SSConfig.Enable)
	require.True(t, got.ReceiptDBConfig.Enable)
	require.Equal(t, uint64(42), got.PruningConfig.RollbackWindow)
	require.Equal(t, int64(7), got.PruningConfig.LookbackWindow)
	require.Equal(t, time.Second, got.PruningConfig.PruneInterval)
	require.Equal(t, time.Minute, got.CheckpointConfig.TimeInterval)
	require.Equal(t, int64(9), got.CheckpointConfig.BlockInterval)

	got, err = BuildAutobahnStorageConfig(stores, t.TempDir(), false, testEVMChainID, 1)
	require.NoError(t, err)
	require.False(t, got.SSConfig.Enable)
	require.True(t, got.ReceiptDBConfig.Enable)

	stores.Receipts = false
	got, err = BuildAutobahnStorageConfig(stores, t.TempDir(), true, testEVMChainID, 1)
	require.NoError(t, err)
	require.True(t, got.SSConfig.Enable)
	require.False(t, got.ReceiptDBConfig.Enable)
	require.NoError(t, got.Validate())
}

func TestAutobahnBlockDBConfigOverrides(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "blockdb")
	stores := StoresBootstrapConfig{
		BlockDBRetention: 30 * time.Second,
		BlockDBGCPeriod:  5 * time.Second,
	}
	littCfg, err := autobahnBlockDBConfig(dir, stores)
	require.NoError(t, err)
	require.NotNil(t, littCfg.Litt)
	require.Equal(t, 30*time.Second, littCfg.RetentionTime)
	require.Equal(t, 5*time.Second, littCfg.Litt.GCPeriod)
	require.True(t, littCfg.Litt.Fsync)
}

func TestAutobahnBlockDBConfigZeroKeepsDefaults(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "blockdb")
	littCfg, err := autobahnBlockDBConfig(dir, StoresBootstrapConfig{})
	require.NoError(t, err)
	require.NotNil(t, littCfg.Litt)
	require.Equal(t, blockstore.DefaultRetentionTime, littCfg.RetentionTime)
	require.Equal(t, litt.DefaultConfigNoPaths().GCPeriod, littCfg.Litt.GCPeriod)
	require.True(t, littCfg.Litt.Fsync)
}

func TestOpenAutobahnStorageRefusesTheDataLakeOnlyOnAValidator(t *testing.T) {
	cfg := DefaultStorageBootstrapConfig()
	cfg.DataLake.Enabled = true
	cfg.DataLake.BucketURL = "mem://"
	t.Run("validator", func(t *testing.T) {
		ctx := context.WithoutCancel(t.Context())
		seed := utils.None[blockstore.Seed]()
		_, err := OpenAutobahnStorage(ctx, cfg, t.TempDir(), false, testEVMChainID, 1, seed)
		require.ErrorIs(t, err, errDataLakeOnValidator)
	})
	t.Run("full", func(t *testing.T) {
		ctx := context.WithoutCancel(t.Context())
		seed := utils.None[blockstore.Seed]()
		manager, err := OpenAutobahnStorage(ctx, cfg, t.TempDir(), true, testEVMChainID, 1, seed)
		require.NoError(t, err)
		require.NoError(t, manager.Close())
	})
}
