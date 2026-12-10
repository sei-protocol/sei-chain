package builder

import (
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/sei-protocol/sei-chain/giga/apphash"
	"github.com/sei-protocol/sei-chain/giga/apphash/vault"
	"github.com/sei-protocol/sei-chain/sei-db/datalake/apphashlake"
	"github.com/sei-protocol/sei-chain/sei-db/db_engine/cdkdatalake"
)

// openBuilderWithDataLake opens the hash vault in dir and a builder over it that uploads to lake.
func openBuilderWithDataLake(t *testing.T, dir string, lake *apphashlake.AppHashDataLake) *StandardAppHashBuilder {
	t.Helper()
	config := testConfig(dir, 1)
	hashVault, err := vault.NewStandardHashVault(
		config.HashVaultConfig, config.ChainID, config.GigaActivationHeight)
	require.NoError(t, err)
	b, err := NewStandardAppHashBuilder(t.Context(), config, hashVault, lake)
	require.NoError(t, err)
	return b
}

// requireUploaded checks that the configured bucket holds exactly the serialized app hash data of expected, which
// holds consecutive blocks. The app hashes data lake store must not be open.
func requireUploaded(t *testing.T, lakeConfig cdkdatalake.DataLakeConfig, expected []*apphash.AppHashData) {
	t.Helper()
	store, err := cdkdatalake.NewCDKDataLake(t.Context(), apphashlake.AppHashesStoreName, false, lakeConfig)
	require.NoError(t, err)
	defer func() { require.NoError(t, store.Close()) }()
	first, ok := store.GetFirstKey()
	require.True(t, ok)
	require.Equal(t, expected[0].BlockHeight(), first)
	require.Equal(t, expected[len(expected)-1].BlockHeight()+1, store.GetDurableWatermark())
	for _, record := range expected {
		stored, ok, err := store.Get(t.Context(), record.BlockHeight())
		require.NoError(t, err)
		require.True(t, ok, "block %d", record.BlockHeight())
		require.Equal(t, mustSerialize(t, record), stored, "block %d", record.BlockHeight())
	}
}

// TestUploadsEveryBuiltAppHashToTheDataLake pins that every block the builder builds, during setup and after it,
// reaches the data lake as its serialized app hash data.
func TestUploadsEveryBuiltAppHashToTheDataLake(t *testing.T) {
	lakeConfig := cdkdatalake.DefaultTestDataLakeConfig(t.TempDir())
	lake, err := apphashlake.NewAppHashDataLake(t.Context(), lakeConfig)
	require.NoError(t, err)
	b := openBuilderWithDataLake(t, t.TempDir(), lake)

	reportBlocks(t, b, 1, 3)
	require.NoError(t, b.SetupComplete(t.Context(), 3))
	reportBlocks(t, b, 4, 6)
	awaitAppHashes(t, b, 1, 6)
	require.NoError(t, closeBuilder(b))
	require.NoError(t, lake.Close())

	requireUploaded(t, lakeConfig, expectedChain(1, 1, 6))
}

// TestUploadsTheStoredAppHashesAboveTheSetupHeightOnceRebuilt pins that a block the vault already holds above the
// setup height is uploaded once the builder rebuilds it, followed by the blocks the vault lacks.
func TestUploadsTheStoredAppHashesAboveTheSetupHeightOnceRebuilt(t *testing.T) {
	dir := t.TempDir()
	buildChain(t, dir, 5)
	lakeConfig := cdkdatalake.DefaultTestDataLakeConfig(t.TempDir())
	lake, err := apphashlake.NewAppHashDataLake(t.Context(), lakeConfig)
	require.NoError(t, err)
	for _, record := range expectedChain(1, 1, 2) {
		require.NoError(t, lake.Write(t.Context(), record))
	}
	b := openBuilderWithDataLake(t, dir, lake)

	require.NoError(t, b.SetupComplete(t.Context(), 2))
	reportBlocks(t, b, 3, 7)
	awaitAppHashes(t, b, 3, 7)
	require.NoError(t, closeBuilder(b))
	require.NoError(t, lake.Close())

	requireUploaded(t, lakeConfig, expectedChain(1, 1, 7))
}
