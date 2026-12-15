package statelake

import (
	"fmt"
	"testing"
	"time"

	"github.com/sei-protocol/sei-chain/sei-db/common/threading"

	"github.com/stretchr/testify/require"

	"github.com/sei-protocol/sei-chain/sei-db/db_engine/seqlake"
	"github.com/sei-protocol/sei-chain/sei-db/state_db/giga/types/mutation"
	"github.com/sei-protocol/sei-chain/sei-tendermint/libs/utils"
)

// openTestDataLake opens a state changes data lake in the configured bucket, and closes it when the test finishes.
func openTestDataLake(t *testing.T, config seqlake.DataLakeConfig) *StateChangesDataLake {
	t.Helper()
	lake, err := NewStateChangesDataLake(t.Context(), config, utils.None[threading.Pool]())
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

// requireDurable waits until the store's durable watermark reaches watermark, which it does in the background.
func requireDurable(t *testing.T, lake *StateChangesDataLake, watermark uint64) {
	t.Helper()
	require.Eventually(t, func() bool {
		return lake.DurableWatermark() == watermark
	}, 5*time.Second, 5*time.Millisecond)
}

// requireStored checks that the configured bucket holds exactly the test mutations of blocks [first, next).
func requireStored(t *testing.T, config seqlake.DataLakeConfig, first uint64, next uint64) {
	t.Helper()
	lake, found, err := seqlake.OpenDataLakeReader(
		t.Context(), StateChangesStoreName, config, utils.None[threading.Pool]())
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
		got, ok, err := lake.Get(t.Context(), block)
		require.NoError(t, err)
		require.True(t, ok, "block %d", block)
		mutations, err := mutation.DeserializeMutations(got)
		require.NoError(t, err)
		require.Equal(t, testMutations(block), mutations, "block %d", block)
	}
}

func TestAnEmptyStateChangesDataLakeTakesAnyFirstBlock(t *testing.T) {
	config := seqlake.DefaultTestDataLakeConfig(t.TempDir())
	lake, err := NewStateChangesDataLake(t.Context(), config, utils.None[threading.Pool]())
	require.NoError(t, err)
	require.False(t, lake.Next().IsPresent())

	writeBlocks(t, lake, 7, 10)
	require.Equal(t, utils.Some(uint64(10)), lake.Next())
	require.NoError(t, lake.Close())
	requireStored(t, config, 7, 10)
}

func TestTheStateChangesDataLakeRefusesAGap(t *testing.T) {
	lake := openTestDataLake(t, seqlake.DefaultTestDataLakeConfig(t.TempDir()))
	writeBlocks(t, lake, 1, 3)

	require.Error(t, lake.Write(t.Context(), 4, testMutations(4)))
	require.Equal(t, utils.Some(uint64(3)), lake.Next())
}

func TestTheStateChangesDataLakeRefusesABlockItHolds(t *testing.T) {
	lake := openTestDataLake(t, seqlake.DefaultTestDataLakeConfig(t.TempDir()))
	writeBlocks(t, lake, 1, 3)

	require.Error(t, lake.Write(t.Context(), 2, testMutations(2)))
	require.Equal(t, utils.Some(uint64(3)), lake.Next())
}

func TestTheStateChangesDataLakeResumesAfterItsHighestBlock(t *testing.T) {
	config := seqlake.DefaultTestDataLakeConfig(t.TempDir())
	lake, err := NewStateChangesDataLake(t.Context(), config, utils.None[threading.Pool]())
	require.NoError(t, err)
	writeBlocks(t, lake, 1, 4)
	require.NoError(t, lake.Close())

	lake, err = NewStateChangesDataLake(t.Context(), config, utils.None[threading.Pool]())
	require.NoError(t, err)
	require.Equal(t, utils.Some(uint64(4)), lake.Next())
	writeBlocks(t, lake, 4, 6)
	require.NoError(t, lake.Close())
	requireStored(t, config, 1, 6)
}

func TestTheStateChangesDurableWatermarkFollowsWrites(t *testing.T) {
	lake := openTestDataLake(t, seqlake.DefaultTestDataLakeConfig(t.TempDir()))
	require.Equal(t, uint64(0), lake.DurableWatermark())
	writeBlocks(t, lake, 3, 6)
	requireDurable(t, lake, 6)
}

func TestTheStateChangesDataLakeCatchesUpBlocksItHolds(t *testing.T) {
	config := seqlake.DefaultTestDataLakeConfig(t.TempDir())
	config.BatchSize = 4
	lake, err := NewStateChangesDataLake(t.Context(), config, utils.None[threading.Pool]())
	require.NoError(t, err)
	writeBlocks(t, lake, 1, 10)
	require.NoError(t, lake.Close())

	lake, err = NewStateChangesDataLake(t.Context(), config, utils.None[threading.Pool]())
	require.NoError(t, err)
	require.Equal(t, utils.Some(uint64(10)), lake.Next(), "closing keeps the incomplete batch")
	writeBlocks(t, lake, 4, 13)
	require.Equal(t, utils.Some(uint64(13)), lake.Next())
	require.NoError(t, lake.Close())
	requireStored(t, config, 1, 13)
}

// writeDurableBlocks writes the test mutations of blocks [from, to) to a new state changes data lake store in the
// configured bucket, waits until they are crash durable, and returns the open store.
func writeDurableBlocks(
	t *testing.T,
	config seqlake.DataLakeConfig,
	from uint64,
	to uint64,
) *StateChangesDataLake {
	t.Helper()
	lake, err := NewStateChangesDataLake(t.Context(), config, utils.None[threading.Pool]())
	require.NoError(t, err)
	writeBlocks(t, lake, from, to)
	requireDurable(t, lake, to)
	return lake
}

func TestTheStateChangesRollbackFloorTrailsTheHighestDurableBlockByTheRollbackWindow(t *testing.T) {
	lake := openTestDataLake(t, seqlake.DefaultTestDataLakeConfig(t.TempDir()))
	require.Zero(t, lake.GetRollbackFloor(0))

	writeBlocks(t, lake, 3, 10)
	requireDurable(t, lake, 10)
	for window, want := range map[uint64]uint64{0: 9, 4: 5, 9: 0, 1_000: 0} {
		require.Equal(t, want, lake.GetRollbackFloor(window), "rollback window %d", window)
	}
}

func TestTheStateChangesLatestBlockIsTheHighestDurableBlock(t *testing.T) {
	lake := openTestDataLake(t, seqlake.DefaultTestDataLakeConfig(t.TempDir()))
	latest, err := lake.GetLatestBlock()
	require.NoError(t, err)
	require.Zero(t, latest)

	writeBlocks(t, lake, 3, 6)
	requireDurable(t, lake, 6)
	latest, err = lake.GetLatestBlock()
	require.NoError(t, err)
	require.Equal(t, uint64(5), latest)
}

func TestPruningTheStateChangesDataLakeKeepsEveryBlock(t *testing.T) {
	config := seqlake.DefaultTestDataLakeConfig(t.TempDir())
	lake := writeDurableBlocks(t, config, 1, 10)

	require.NoError(t, lake.PruneHistory(100))
	require.NoError(t, lake.Close())
	requireStored(t, config, 1, 10)
}
