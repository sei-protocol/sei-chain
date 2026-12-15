package datalake

import (
	"fmt"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/sei-protocol/sei-chain/sei-db/common/threading"
	"github.com/sei-protocol/sei-chain/sei-db/datalake/statelake"
	"github.com/sei-protocol/sei-chain/sei-db/db_engine/seqlake"
	"github.com/sei-protocol/sei-chain/sei-db/state_db/giga/types/mutation"
	"github.com/sei-protocol/sei-chain/sei-db/state_db/statewal"
	"github.com/sei-protocol/sei-chain/sei-tendermint/libs/utils"
)

// stateChangesOf returns the test mutations of a block.
func stateChangesOf(block uint64) []mutation.Mutation {
	return []mutation.Mutation{{
		Key:           []byte(fmt.Sprintf("key %d", block)),
		PreviousValue: []byte("old"),
		NewValue:      []byte(fmt.Sprintf("value %d", block)),
	}}
}

// openTestStateWAL opens a state WAL holding the test mutations of blocks [from, to), and closes it when the test
// finishes.
func openTestStateWAL(t *testing.T, from uint64, to uint64) statewal.StateWAL {
	t.Helper()
	wal, err := statewal.New(statewal.DefaultConfig(t.TempDir(), "state"))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, wal.Close()) })
	for block := from; block < to; block++ {
		require.NoError(t, wal.Write(block, stateChangesOf(block)))
	}
	require.NoError(t, wal.Flush())
	return wal
}

// writeStateChanges writes the test mutations of blocks [from, to) to the state changes data lake store in the
// configured bucket.
func writeStateChanges(t *testing.T, config seqlake.DataLakeConfig, from uint64, to uint64) {
	t.Helper()
	lake, err := statelake.NewStateChangesDataLake(t.Context(), config, utils.None[threading.Pool]())
	require.NoError(t, err)
	for block := from; block < to; block++ {
		require.NoError(t, lake.Write(t.Context(), block, stateChangesOf(block)))
	}
	require.NoError(t, lake.Close())
}

// openStateChangesStore opens the state changes data lake store in the configured bucket, and closes it when the
// test finishes.
func openStateChangesStore(t *testing.T, config seqlake.DataLakeConfig) *statelake.StateChangesDataLake {
	t.Helper()
	lake, err := statelake.NewStateChangesDataLake(t.Context(), config, utils.None[threading.Pool]())
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, lake.Close()) })
	return lake
}

// requireStateChanges checks that the configured bucket holds exactly the test mutations of blocks [first, next).
func requireStateChanges(t *testing.T, config seqlake.DataLakeConfig, first uint64, next uint64) {
	t.Helper()
	lake, found, err := seqlake.OpenDataLakeReader(
		t.Context(), statelake.StateChangesStoreName, config, utils.None[threading.Pool]())
	require.NoError(t, err)
	require.True(t, found)
	defer func() { require.NoError(t, lake.Close()) }()
	firstKey, ok := lake.GetFirstKey()
	require.True(t, ok)
	require.Equal(t, first, firstKey)
	highest, ok := lake.GetHighestKey()
	require.True(t, ok)
	require.Equal(t, next-1, highest)
	for block := first; block < next; block++ {
		stored, ok, err := lake.Get(t.Context(), block)
		require.NoError(t, err)
		require.True(t, ok, "block %d", block)
		mutations, err := mutation.DeserializeMutations(stored)
		require.NoError(t, err)
		require.Equal(t, stateChangesOf(block), mutations, "block %d", block)
	}
}

func TestBackfillsAnEmptyStateChangesDataLakeFromTheStateWAL(t *testing.T) {
	config := seqlake.DefaultTestDataLakeConfig(t.TempDir())
	wal := openTestStateWAL(t, 3, 8)
	lake, err := statelake.NewStateChangesDataLake(t.Context(), config, utils.None[threading.Pool]())
	require.NoError(t, err)

	require.NoError(t, WriteMissingStateChanges(t.Context(), lake, wal))
	require.Equal(t, utils.Some(uint64(8)), lake.Next())
	require.NoError(t, lake.Close())
	requireStateChanges(t, config, 3, 8)
}

func TestBackfillResumesAfterTheStateChangesDataLakesHighestBlock(t *testing.T) {
	config := seqlake.DefaultTestDataLakeConfig(t.TempDir())
	writeStateChanges(t, config, 3, 5)
	wal := openTestStateWAL(t, 3, 8)
	lake, err := statelake.NewStateChangesDataLake(t.Context(), config, utils.None[threading.Pool]())
	require.NoError(t, err)

	require.NoError(t, WriteMissingStateChanges(t.Context(), lake, wal))
	require.NoError(t, lake.Close())
	requireStateChanges(t, config, 3, 8)
}

func TestBackfillRefusesAGapBelowTheStateWAL(t *testing.T) {
	config := seqlake.DefaultTestDataLakeConfig(t.TempDir())
	writeStateChanges(t, config, 1, 3)
	wal := openTestStateWAL(t, 5, 8)
	lake := openStateChangesStore(t, config)

	err := WriteMissingStateChanges(t.Context(), lake, wal)
	require.ErrorContains(t, err, "heights 3 to 4 would be missing")
	require.Equal(t, utils.Some(uint64(3)), lake.Next())
}

func TestBackfillFromAnEmptyStateWALDoesNothing(t *testing.T) {
	wal := openTestStateWAL(t, 0, 0)
	lake := openStateChangesStore(t, seqlake.DefaultTestDataLakeConfig(t.TempDir()))

	require.NoError(t, WriteMissingStateChanges(t.Context(), lake, wal))
	require.False(t, lake.Next().IsPresent())
}

func TestOpeningTheStateChangesDataLakeKeepsTheBlocksAboveTheLiveStateDB(t *testing.T) {
	config := seqlake.DefaultTestDataLakeConfig(t.TempDir())
	writeStateChanges(t, config, 1, 10)
	wal := openTestStateWAL(t, 1, 6)

	lake, err := OpenStateChangesDataLake(t.Context(), config, wal, 5, newTestPool(t))
	require.NoError(t, err)
	require.Equal(t, utils.Some(uint64(10)), lake.Next())
	require.NoError(t, lake.Close())
	requireStateChanges(t, config, 1, 10)
}

func TestOpeningTheStateChangesDataLakeBackfillsItFromTheStateWAL(t *testing.T) {
	config := seqlake.DefaultTestDataLakeConfig(t.TempDir())
	writeStateChanges(t, config, 2, 4)
	wal := openTestStateWAL(t, 2, 9)

	lake, err := OpenStateChangesDataLake(t.Context(), config, wal, 8, newTestPool(t))
	require.NoError(t, err)
	require.Equal(t, utils.Some(uint64(9)), lake.Next())
	require.NoError(t, lake.Close())
	requireStateChanges(t, config, 2, 9)
}

func TestOpeningTheStateChangesDataLakeRefusesAStoreEndingBelowTheLiveStateDB(t *testing.T) {
	config := seqlake.DefaultTestDataLakeConfig(t.TempDir())
	writeStateChanges(t, config, 1, 4)
	wal := openTestStateWAL(t, 0, 0)

	_, err := OpenStateChangesDataLake(t.Context(), config, wal, 10, newTestPool(t))
	require.ErrorContains(t, err, "ends at block 3, but the live state DB stands at block 10")
}

func TestOpeningAnEmptyStateChangesDataLakeOverAnEmptyStateWALLeavesItEmpty(t *testing.T) {
	config := seqlake.DefaultTestDataLakeConfig(t.TempDir())
	wal := openTestStateWAL(t, 0, 0)

	lake, err := OpenStateChangesDataLake(t.Context(), config, wal, 10, newTestPool(t))
	require.NoError(t, err)
	require.False(t, lake.Next().IsPresent())
	require.NoError(t, lake.Close())
}
