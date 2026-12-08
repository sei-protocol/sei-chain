package config_test

import (
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	gigaconfig "github.com/sei-protocol/sei-chain/giga/config"
	"github.com/sei-protocol/sei-chain/sei-db/db_engine/litt"
	"github.com/sei-protocol/sei-chain/sei-tendermint/autobahn/blockstore"
)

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
