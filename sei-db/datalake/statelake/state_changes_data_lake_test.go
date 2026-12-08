package statelake

import (
	"fmt"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/sei-protocol/sei-chain/sei-db/db_engine/cdkdatalake"
	"github.com/sei-protocol/sei-chain/sei-db/state_db/giga/types/mutation"
	"github.com/sei-protocol/sei-chain/sei-tendermint/libs/utils"
)

// openTestDataLake opens a state changes data lake in the configured bucket, and closes it when the test finishes.
func openTestDataLake(t *testing.T, config cdkdatalake.DataLakeConfig) *StateChangesDataLake {
	t.Helper()
	lake, err := NewStateChangesDataLake(t.Context(), config)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, lake.Close()) })
	return lake
}

// testMutations returns the test mutations of a block: an update and a deletion.
func testMutations(block uint64) []mutation.Mutation {
	return []mutation.Mutation{
		{
			Key:           []byte(fmt.Sprintf("updated %d", block)),
			PreviousValue: []byte("old"),
			NewValue:      []byte(fmt.Sprintf("new %d", block)),
		},
		{Key: []byte(fmt.Sprintf("deleted %d", block)), PreviousValue: []byte("old")},
	}
}

// writeBlocks writes the test mutations of blocks [from, to) to the state changes data lake store.
func writeBlocks(t *testing.T, lake *StateChangesDataLake, from uint64, to uint64) {
	t.Helper()
	for block := from; block < to; block++ {
		require.NoError(t, lake.Write(t.Context(), block, testMutations(block)))
	}
}

// requireStored checks that the configured bucket holds exactly the test mutations of blocks [first, next). The
// state changes data lake store must not be open.
func requireStored(t *testing.T, config cdkdatalake.DataLakeConfig, first uint64, next uint64) {
	t.Helper()
	lake, err := cdkdatalake.NewCDKDataLake(t.Context(), StateChangesStoreName, false, config)
	require.NoError(t, err)
	defer func() { require.NoError(t, lake.Close()) }()
	firstKey, ok := lake.GetFirstKey()
	require.True(t, ok)
	require.Equal(t, first, firstKey)
	require.Equal(t, next, lake.GetDurableWatermark())
	for block := first; block < next; block++ {
		got, ok, err := lake.Get(t.Context(), block)
		require.NoError(t, err)
		require.True(t, ok, "block %d", block)
		mutations, err := mutation.DeserializeMutations(got)
		require.NoError(t, err)
		require.Equal(t, testMutations(block), mutations, "block %d", block)
	}
}

func TestAnEmptyStateChangesDataLakeTakesAnyFirstBlock(t *testing.T) {
	config := cdkdatalake.DefaultTestDataLakeConfig(t.TempDir())
	lake, err := NewStateChangesDataLake(t.Context(), config)
	require.NoError(t, err)
	require.False(t, lake.Next().IsPresent())

	writeBlocks(t, lake, 7, 10)
	require.Equal(t, utils.Some(uint64(10)), lake.Next())
	require.NoError(t, lake.Close())
	requireStored(t, config, 7, 10)
}

func TestTheStateChangesDataLakeRefusesAGap(t *testing.T) {
	lake := openTestDataLake(t, cdkdatalake.DefaultTestDataLakeConfig(t.TempDir()))
	writeBlocks(t, lake, 1, 3)

	require.Error(t, lake.Write(t.Context(), 4, testMutations(4)))
	require.Equal(t, utils.Some(uint64(3)), lake.Next())
}

func TestTheStateChangesDataLakeRefusesABlockItHolds(t *testing.T) {
	lake := openTestDataLake(t, cdkdatalake.DefaultTestDataLakeConfig(t.TempDir()))
	writeBlocks(t, lake, 1, 3)

	require.Error(t, lake.Write(t.Context(), 2, testMutations(2)))
	require.Equal(t, utils.Some(uint64(3)), lake.Next())
}

func TestTheStateChangesDataLakeResumesAfterItsHighestBlock(t *testing.T) {
	config := cdkdatalake.DefaultTestDataLakeConfig(t.TempDir())
	lake, err := NewStateChangesDataLake(t.Context(), config)
	require.NoError(t, err)
	writeBlocks(t, lake, 1, 4)
	require.NoError(t, lake.Close())

	lake, err = NewStateChangesDataLake(t.Context(), config)
	require.NoError(t, err)
	require.Equal(t, utils.Some(uint64(4)), lake.Next())
	writeBlocks(t, lake, 4, 6)
	require.NoError(t, lake.Close())
	requireStored(t, config, 1, 6)
}

func TestTheStateChangesDurableWatermarkFollowsFlushes(t *testing.T) {
	lake := openTestDataLake(t, cdkdatalake.DefaultTestDataLakeConfig(t.TempDir()))
	require.Equal(t, uint64(0), lake.DurableWatermark())
	writeBlocks(t, lake, 3, 6)

	require.NoError(t, lake.Flush(t.Context()))
	require.Equal(t, uint64(6), lake.DurableWatermark())
}

func TestRollingBackTheStateChangesDataLakeKeepsTheBlocksUpToTheGivenOne(t *testing.T) {
	config := cdkdatalake.DefaultTestDataLakeConfig(t.TempDir())
	lake, err := NewStateChangesDataLake(t.Context(), config)
	require.NoError(t, err)
	writeBlocks(t, lake, 1, 8)
	require.NoError(t, lake.Close())

	require.NoError(t, RollBackStateChangesDataLake(t.Context(), config, 4))
	lake, err = NewStateChangesDataLake(t.Context(), config)
	require.NoError(t, err)
	require.Equal(t, utils.Some(uint64(5)), lake.Next())
	writeBlocks(t, lake, 5, 7)
	require.NoError(t, lake.Close())
	requireStored(t, config, 1, 7)
}

func TestRollingBackAMissingStateChangesDataLakeDoesNothing(t *testing.T) {
	config := cdkdatalake.DefaultTestDataLakeConfig(t.TempDir())
	require.NoError(t, RollBackStateChangesDataLake(t.Context(), config, 4))

	lake := openTestDataLake(t, config)
	require.False(t, lake.Next().IsPresent())
}

// writeDurableBlocks writes the test mutations of blocks [from, to) to a new state changes data lake store in the
// configured bucket, makes them crash durable, and returns the open store.
func writeDurableBlocks(
	t *testing.T,
	config cdkdatalake.DataLakeConfig,
	from uint64,
	to uint64,
) *StateChangesDataLake {
	t.Helper()
	lake, err := NewStateChangesDataLake(t.Context(), config)
	require.NoError(t, err)
	writeBlocks(t, lake, from, to)
	require.NoError(t, lake.Flush(t.Context()))
	return lake
}

func TestTheStateChangesRollbackFloorTrailsTheHighestDurableBlockByTheRollbackWindow(t *testing.T) {
	lake := openTestDataLake(t, cdkdatalake.DefaultTestDataLakeConfig(t.TempDir()))
	require.Zero(t, lake.GetRollbackFloor(0))

	writeBlocks(t, lake, 3, 10)
	require.NoError(t, lake.Flush(t.Context()))
	for window, want := range map[uint64]uint64{0: 9, 4: 5, 9: 0, 1_000: 0} {
		require.Equal(t, want, lake.GetRollbackFloor(window), "rollback window %d", window)
	}
}

func TestTheStateChangesLatestBlockIsTheHighestDurableBlock(t *testing.T) {
	lake := openTestDataLake(t, cdkdatalake.DefaultTestDataLakeConfig(t.TempDir()))
	latest, err := lake.GetLatestBlock()
	require.NoError(t, err)
	require.Zero(t, latest)

	writeBlocks(t, lake, 3, 6)
	require.NoError(t, lake.Flush(t.Context()))
	latest, err = lake.GetLatestBlock()
	require.NoError(t, err)
	require.Equal(t, uint64(5), latest)
}

func TestPruningTheStateChangesDataLakeRemovesTheBlocksBelowTheCut(t *testing.T) {
	config := cdkdatalake.DefaultTestDataLakeConfig(t.TempDir())
	lake := writeDurableBlocks(t, config, 1, 10)

	require.NoError(t, lake.PruneHistory(5))
	require.NoError(t, lake.Close())
	requireStored(t, config, 5, 10)
}

func TestPruningTheStateChangesDataLakePastItsHeadKeepsTheHighestDurableBlock(t *testing.T) {
	config := cdkdatalake.DefaultTestDataLakeConfig(t.TempDir())
	lake := writeDurableBlocks(t, config, 1, 10)

	require.NoError(t, lake.PruneHistory(100))
	require.NoError(t, lake.Close())
	requireStored(t, config, 9, 10)
}

func TestPruningTheStateChangesDataLakeAtOrBelowItsFirstBlockDoesNothing(t *testing.T) {
	config := cdkdatalake.DefaultTestDataLakeConfig(t.TempDir())
	lake := writeDurableBlocks(t, config, 5, 8)

	require.NoError(t, lake.PruneHistory(3))
	require.NoError(t, lake.PruneHistory(5))
	require.NoError(t, lake.Close())
	requireStored(t, config, 5, 8)
}

func TestPruningAnEmptyStateChangesDataLakeDoesNothing(t *testing.T) {
	lake := openTestDataLake(t, cdkdatalake.DefaultTestDataLakeConfig(t.TempDir()))

	require.NoError(t, lake.PruneHistory(10))
	require.False(t, lake.Next().IsPresent())
	writeBlocks(t, lake, 3, 5)
	require.Equal(t, utils.Some(uint64(5)), lake.Next())
}
