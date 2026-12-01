package blocklake

import (
	"fmt"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/sei-protocol/sei-chain/sei-db/db_engine/cdkdatalake"
	"github.com/sei-protocol/sei-chain/sei-tendermint/autobahn/types"
	"github.com/sei-protocol/sei-chain/sei-tendermint/libs/utils"
)

// openTestDataLake opens a block data lake in the bucket config names, and closes it when the test finishes.
func openTestDataLake(t *testing.T, config cdkdatalake.DataLakeConfig) *BlockDataLake {
	t.Helper()
	lake, err := New(t.Context(), config)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, lake.Close()) })
	return lake
}

// testRecord returns a record of kind for road.
func testRecord(kind string, road types.RoadHeight) []byte {
	return []byte(fmt.Sprintf("%s %d", kind, road))
}

// requireStored checks that r holds exactly the test records of kind for roads [first, next).
func requireStored(t *testing.T, r *recordLake, kind string, first, next types.RoadHeight) {
	t.Helper()
	require.NoError(t, r.lake.Flush(t.Context()))
	firstKey, ok := r.lake.GetFirstKey()
	require.True(t, ok)
	require.Equal(t, uint64(first), firstKey)
	require.Equal(t, uint64(next), r.lake.GetDurableWatermark())
	for road := first; road < next; road++ {
		got, ok, err := r.lake.Get(t.Context(), uint64(road))
		require.NoError(t, err)
		require.True(t, ok, "road %d", road)
		require.Equal(t, testRecord(kind, road), got, "road %d", road)
	}
}

func TestWritesEachRecordToTheStoreOfItsKind(t *testing.T) {
	lake := openTestDataLake(t, cdkdatalake.DefaultTestDataLakeConfig(t.TempDir()))
	for road := types.RoadHeight(3); road < 6; road++ {
		require.NoError(t, lake.WriteBlock(t.Context(), road, testRecord("block", road)))
		require.NoError(t, lake.WriteAppQC(t.Context(), road, testRecord("AppQC", road)))
	}

	requireStored(t, lake.blocks, "block", 3, 6)
	requireStored(t, lake.appQCs, "AppQC", 3, 6)
	require.Equal(t, utils.Some(types.RoadHeight(6)), lake.NextBlock())
	require.Equal(t, utils.Some(types.RoadHeight(6)), lake.NextAppQC())
}

func TestAnEmptyDataLakeTakesAnyFirstRoad(t *testing.T) {
	lake := openTestDataLake(t, cdkdatalake.DefaultTestDataLakeConfig(t.TempDir()))
	require.False(t, lake.NextBlock().IsPresent())

	require.NoError(t, lake.WriteBlock(t.Context(), 7, testRecord("block", 7)))
	require.Equal(t, utils.Some(types.RoadHeight(8)), lake.NextBlock())
	require.False(t, lake.NextAppQC().IsPresent())
}

func TestSkipsARoadItAlreadyHolds(t *testing.T) {
	lake := openTestDataLake(t, cdkdatalake.DefaultTestDataLakeConfig(t.TempDir()))
	for road := types.RoadHeight(1); road < 4; road++ {
		require.NoError(t, lake.WriteBlock(t.Context(), road, testRecord("block", road)))
	}

	require.NoError(t, lake.WriteBlock(t.Context(), 2, []byte("another")))
	requireStored(t, lake.blocks, "block", 1, 4)
}

func TestRefusesAGap(t *testing.T) {
	lake := openTestDataLake(t, cdkdatalake.DefaultTestDataLakeConfig(t.TempDir()))
	require.NoError(t, lake.WriteBlock(t.Context(), 1, testRecord("block", 1)))

	require.Error(t, lake.WriteBlock(t.Context(), 3, testRecord("block", 3)))
	require.Equal(t, utils.Some(types.RoadHeight(2)), lake.NextBlock())
}

func TestDurableWatermarkIsTheLowerOfTheTwoStores(t *testing.T) {
	lake := openTestDataLake(t, cdkdatalake.DefaultTestDataLakeConfig(t.TempDir()))
	require.Equal(t, types.RoadHeight(0), lake.DurableWatermark())
	for road := types.RoadHeight(1); road < 6; road++ {
		require.NoError(t, lake.WriteBlock(t.Context(), road, testRecord("block", road)))
	}
	for road := types.RoadHeight(1); road < 4; road++ {
		require.NoError(t, lake.WriteAppQC(t.Context(), road, testRecord("AppQC", road)))
	}

	require.NoError(t, lake.Flush(t.Context()))
	require.Equal(t, types.RoadHeight(4), lake.DurableWatermark())
}

func TestResumesAfterTheHighestRoadWhenReopened(t *testing.T) {
	config := cdkdatalake.DefaultTestDataLakeConfig(t.TempDir())
	lake, err := New(t.Context(), config)
	require.NoError(t, err)
	for road := types.RoadHeight(1); road < 4; road++ {
		require.NoError(t, lake.WriteBlock(t.Context(), road, testRecord("block", road)))
	}
	require.NoError(t, lake.Close())

	lake = openTestDataLake(t, config)
	require.Equal(t, utils.Some(types.RoadHeight(4)), lake.NextBlock())
	require.NoError(t, lake.WriteBlock(t.Context(), 4, testRecord("block", 4)))
	requireStored(t, lake.blocks, "block", 1, 5)
}
