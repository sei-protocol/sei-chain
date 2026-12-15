package giga

import (
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/sei-protocol/sei-chain/sei-db/common/threading"
	"github.com/sei-protocol/sei-chain/sei-db/datalake/statelake"
	"github.com/sei-protocol/sei-chain/sei-db/db_engine/seqlake"
	"github.com/sei-protocol/sei-chain/sei-db/state_db/giga/types/mutation"
	"github.com/sei-protocol/sei-chain/sei-tendermint/libs/utils"
)

// openTestStateChangesDataLake opens a state changes data lake in the configured bucket.
func openTestStateChangesDataLake(t *testing.T, config seqlake.DataLakeConfig) *statelake.StateChangesDataLake {
	t.Helper()
	lake, err := statelake.NewStateChangesDataLake(t.Context(), config, utils.None[threading.Pool]())
	require.NoError(t, err)
	return lake
}

// A block missing from the data lake is a gap no later block can fill, since the data lake never skips one.
func TestCommitStateChangesReachesTheStateChangesDataLake(t *testing.T) {
	config := seqlake.DefaultTestDataLakeConfig(t.TempDir())
	lake := openTestStateChangesDataLake(t, config)
	stateDB, wal, _ := newTestStateDBWithDataLake(t, lake)

	require.NoError(t, stateDB.CommitStateChanges(1, changeset("a", "1")))
	require.NoError(t, stateDB.CommitStateChanges(2, changeset("b", "2")))
	require.NoError(t, lake.Close())

	store, found, err := seqlake.OpenDataLakeReader(
		t.Context(), statelake.StateChangesStoreName, config, utils.None[threading.Pool]())
	require.NoError(t, err)
	require.True(t, found)
	defer func() { require.NoError(t, store.Close()) }()
	highest, ok := store.GetHighestKey()
	require.True(t, ok)
	require.Equal(t, uint64(2), highest)
	for i, block := range wal.writtenBlocks {
		stored, ok, err := store.Get(t.Context(), block)
		require.NoError(t, err)
		require.True(t, ok, "block %d", block)
		mutations, err := mutation.DeserializeMutations(stored)
		require.NoError(t, err)
		require.Equal(t, wal.writtenMutations[i], mutations,
			"the data lake must hold the WAL's mutations of block %d", block)
	}
}

// A block the data lake refuses is not committed, so the node stops before the data lake falls behind.
func TestCommitStateChangesStopsWhenTheStateChangesDataLakeWriteFails(t *testing.T) {
	lake := openTestStateChangesDataLake(t, seqlake.DefaultTestDataLakeConfig(t.TempDir()))
	require.NoError(t, lake.Close())
	stateDB, _, liveStateDB := newTestStateDBWithDataLake(t, lake)

	require.Error(t, stateDB.CommitStateChanges(1, changeset("key", "value")))
	require.Zero(t, liveStateDB.Version(), "the live state DB must not commit a block the data lake refused")
}

// The collector keeps the state WAL's blocks the data lake could still lose only if the data lake reports its floor.
func TestPrunableStoresIncludeTheStateChangesDataLakeOnlyWhenItIsSet(t *testing.T) {
	without, _, _ := newTestStateDBWithDataLake(t, nil)
	require.Len(t, without.PrunableStores(), 2)

	lake := openTestStateChangesDataLake(t, seqlake.DefaultTestDataLakeConfig(t.TempDir()))
	t.Cleanup(func() { require.NoError(t, lake.Close()) })
	with, _, _ := newTestStateDBWithDataLake(t, lake)
	stores := with.PrunableStores()
	require.Len(t, stores, 3)
	require.Same(t, lake, stores[2])
}
