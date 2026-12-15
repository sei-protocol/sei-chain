package blocklake

import (
	"fmt"
	"testing"

	"github.com/sei-protocol/sei-chain/sei-db/common/threading"

	"github.com/stretchr/testify/require"

	"github.com/sei-protocol/sei-chain/sei-db/db_engine/seqlake"
	"github.com/sei-protocol/sei-chain/sei-tendermint/autobahn/types"
	"github.com/sei-protocol/sei-chain/sei-tendermint/libs/utils"
)

// openTestDataLake opens a block data lake storing blocks and AppQCs in the configured bucket, and closes it when the
// test finishes.
func openTestDataLake(t *testing.T, config seqlake.DataLakeConfig) *BlockDataLake {
	t.Helper()
	lake, err := NewBlockDataLake(t.Context(), config, config, utils.None[threading.Pool]())
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, lake.Close()) })
	return lake
}

// testRecord returns a record of kind for road.
func testRecord(kind string, road types.RoadHeight) []byte {
	return []byte(fmt.Sprintf("%s %d", kind, road))
}

// requireStored checks that the data lake store named storeName holds exactly the test records of kind for roads
// [first, next).
func requireStored(
	t *testing.T,
	config seqlake.DataLakeConfig,
	storeName string,
	kind string,
	first types.RoadHeight,
	next types.RoadHeight,
) {
	t.Helper()
	reader, found, err := seqlake.OpenDataLakeReader(t.Context(), storeName, config, utils.None[threading.Pool]())
	require.NoError(t, err)
	require.True(t, found)
	defer func() { require.NoError(t, reader.Close()) }()
	firstKey, ok := reader.GetFirstKey()
	require.True(t, ok)
	require.Equal(t, uint64(first), firstKey)
	highest, ok := reader.GetHighestKey()
	require.True(t, ok)
	require.Equal(t, uint64(next-1), highest)
	for road := first; road < next; road++ {
		got, ok, err := reader.Get(t.Context(), uint64(road))
		require.NoError(t, err)
		require.True(t, ok, "road %d", road)
		require.Equal(t, testRecord(kind, road), got, "road %d", road)
	}
}

func TestWritesEachRecordToTheStoreOfItsKind(t *testing.T) {
	config := seqlake.DefaultTestDataLakeConfig(t.TempDir())
	lake := openTestDataLake(t, config)
	for road := types.RoadHeight(3); road < 6; road++ {
		require.NoError(t, lake.WriteBlock(t.Context(), road, testRecord("block", road)))
		require.NoError(t, lake.WriteAppQC(t.Context(), road, testRecord("AppQC", road)))
	}

	require.NoError(t, lake.Close())

	requireStored(t, config, BlocksStoreName, "block", 3, 6)
	requireStored(t, config, AppQCsStoreName, "AppQC", 3, 6)
	reopened := openTestDataLake(t, config)
	require.Equal(t, utils.Some(types.RoadHeight(6)), reopened.NextBlock())
	require.Equal(t, utils.Some(types.RoadHeight(6)), reopened.NextAppQC())
}

func TestAnEmptyDataLakeTakesAnyFirstRoad(t *testing.T) {
	config := seqlake.DefaultTestDataLakeConfig(t.TempDir())
	lake := openTestDataLake(t, config)
	require.False(t, lake.NextBlock().IsPresent())

	require.NoError(t, lake.WriteBlock(t.Context(), 7, testRecord("block", 7)))
	require.NoError(t, lake.Close())
	reopened := openTestDataLake(t, config)
	require.Equal(t, utils.Some(types.RoadHeight(8)), reopened.NextBlock())
	require.False(t, reopened.NextAppQC().IsPresent())
}

func TestRefusesARoadItAlreadyHolds(t *testing.T) {
	config := seqlake.DefaultTestDataLakeConfig(t.TempDir())
	lake := openTestDataLake(t, config)
	for road := types.RoadHeight(1); road < 4; road++ {
		require.NoError(t, lake.WriteBlock(t.Context(), road, testRecord("block", road)))
	}

	require.Error(t, lake.WriteBlock(t.Context(), 2, []byte("another")))
	require.NoError(t, lake.Close())
	requireStored(t, config, BlocksStoreName, "block", 1, 4)
}

func TestRefusesAGap(t *testing.T) {
	config := seqlake.DefaultTestDataLakeConfig(t.TempDir())
	lake := openTestDataLake(t, config)
	require.NoError(t, lake.WriteBlock(t.Context(), 1, testRecord("block", 1)))

	require.Error(t, lake.WriteBlock(t.Context(), 3, testRecord("block", 3)))
	require.NoError(t, lake.Close())
	require.Equal(t, utils.Some(types.RoadHeight(2)), openTestDataLake(t, config).NextBlock())
}

func TestDurableWatermarkIsTheLowerOfTheTwoStores(t *testing.T) {
	config := seqlake.DefaultTestDataLakeConfig(t.TempDir())
	lake := openTestDataLake(t, config)
	require.Equal(t, types.RoadHeight(0), lake.DurableWatermark())
	for road := types.RoadHeight(1); road < 6; road++ {
		require.NoError(t, lake.WriteBlock(t.Context(), road, testRecord("block", road)))
	}
	for road := types.RoadHeight(1); road < 4; road++ {
		require.NoError(t, lake.WriteAppQC(t.Context(), road, testRecord("AppQC", road)))
	}

	require.NoError(t, lake.Close())
	require.Equal(t, types.RoadHeight(4), openTestDataLake(t, config).DurableWatermark())
}

func TestResumesAfterTheHighestRoadWhenReopened(t *testing.T) {
	config := seqlake.DefaultTestDataLakeConfig(t.TempDir())
	lake, err := NewBlockDataLake(t.Context(), config, config, utils.None[threading.Pool]())
	require.NoError(t, err)
	for road := types.RoadHeight(1); road < 4; road++ {
		require.NoError(t, lake.WriteBlock(t.Context(), road, testRecord("block", road)))
	}
	require.NoError(t, lake.Close())

	lake = openTestDataLake(t, config)
	require.Equal(t, utils.Some(types.RoadHeight(4)), lake.NextBlock())
	require.NoError(t, lake.WriteBlock(t.Context(), 4, testRecord("block", 4)))
	require.NoError(t, lake.Close())
	requireStored(t, config, BlocksStoreName, "block", 1, 5)
}

func TestRefusesToStoreNeitherBlocksNorAppQCs(t *testing.T) {
	_, err := NewBlockDataLake(
		t.Context(), seqlake.DataLakeConfig{}, seqlake.DataLakeConfig{}, utils.None[threading.Pool]())
	require.Error(t, err)
}

func TestStoresOnlyBlocksWhenAppQCsAreOff(t *testing.T) {
	config := seqlake.DefaultTestDataLakeConfig(t.TempDir())
	lake, err := NewBlockDataLake(t.Context(), config, seqlake.DataLakeConfig{}, utils.None[threading.Pool]())
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, lake.Close()) })
	require.True(t, lake.StoresBlocks())
	require.False(t, lake.StoresAppQCs())
	for road := types.RoadHeight(1); road < 4; road++ {
		require.NoError(t, lake.WriteBlock(t.Context(), road, testRecord("block", road)))
		require.NoError(t, lake.WriteAppQC(t.Context(), road, testRecord("AppQC", road)))
	}

	require.NoError(t, lake.Close())
	requireStored(t, config, BlocksStoreName, "block", 1, 4)
	requireNoStore(t, config, AppQCsStoreName)
	reopened, err := NewBlockDataLake(t.Context(), config, seqlake.DataLakeConfig{}, utils.None[threading.Pool]())
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, reopened.Close()) })
	require.False(t, reopened.NextAppQC().IsPresent())
	require.Equal(t, types.RoadHeight(4), reopened.DurableWatermark())
}

func TestStoresOnlyAppQCsWhenBlocksAreOff(t *testing.T) {
	config := seqlake.DefaultTestDataLakeConfig(t.TempDir())
	lake, err := NewBlockDataLake(t.Context(), seqlake.DataLakeConfig{}, config, utils.None[threading.Pool]())
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, lake.Close()) })
	require.False(t, lake.StoresBlocks())
	require.True(t, lake.StoresAppQCs())
	for road := types.RoadHeight(1); road < 4; road++ {
		require.NoError(t, lake.WriteBlock(t.Context(), road, testRecord("block", road)))
		require.NoError(t, lake.WriteAppQC(t.Context(), road, testRecord("AppQC", road)))
	}

	require.NoError(t, lake.Close())
	requireStored(t, config, AppQCsStoreName, "AppQC", 1, 4)
	requireNoStore(t, config, BlocksStoreName)
	reopened, err := NewBlockDataLake(t.Context(), seqlake.DataLakeConfig{}, config, utils.None[threading.Pool]())
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, reopened.Close()) })
	require.False(t, reopened.NextBlock().IsPresent())
	require.Equal(t, types.RoadHeight(4), reopened.DurableWatermark())
}

func TestStoresBlocksAndAppQCsInTheirOwnBuckets(t *testing.T) {
	blocksConfig := seqlake.DefaultTestDataLakeConfig(t.TempDir())
	appQCsConfig := seqlake.DefaultTestDataLakeConfig(t.TempDir())
	lake, err := NewBlockDataLake(t.Context(), blocksConfig, appQCsConfig, utils.None[threading.Pool]())
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, lake.Close()) })
	require.NoError(t, lake.WriteBlock(t.Context(), 1, testRecord("block", 1)))
	require.NoError(t, lake.WriteAppQC(t.Context(), 1, testRecord("AppQC", 1)))
	require.NoError(t, lake.Close())

	requireNoStore(t, blocksConfig, AppQCsStoreName)
	requireNoStore(t, appQCsConfig, BlocksStoreName)
	requireStored(t, blocksConfig, BlocksStoreName, "block", 1, 2)
	requireStored(t, appQCsConfig, AppQCsStoreName, "AppQC", 1, 2)
}

// writeTestRoads writes the test block and AppQC records of roads [1, next) to a new block data lake in the configured
// bucket, then closes it.
func writeTestRoads(t *testing.T, config seqlake.DataLakeConfig, next types.RoadHeight) {
	t.Helper()
	lake, err := NewBlockDataLake(t.Context(), config, config, utils.None[threading.Pool]())
	require.NoError(t, err)
	for road := types.RoadHeight(1); road < next; road++ {
		require.NoError(t, lake.WriteBlock(t.Context(), road, testRecord("block", road)))
		require.NoError(t, lake.WriteAppQC(t.Context(), road, testRecord("AppQC", road)))
	}
	require.NoError(t, lake.Close())
}

func TestCatchesUpRoadsItHolds(t *testing.T) {
	config := seqlake.DefaultTestDataLakeConfig(t.TempDir())
	config.BatchSize = 4
	writeTestRoads(t, config, 10)

	lake := openTestDataLake(t, config)
	require.Equal(t, utils.Some(types.RoadHeight(10)), lake.NextBlock(), "closing keeps the incomplete batch")
	for road := types.RoadHeight(5); road < 13; road++ {
		require.NoError(t, lake.WriteBlock(t.Context(), road, testRecord("block", road)))
		require.NoError(t, lake.WriteAppQC(t.Context(), road, testRecord("AppQC", road)))
	}
	require.NoError(t, lake.Close())
	requireStored(t, config, BlocksStoreName, "block", 1, 13)
	requireStored(t, config, AppQCsStoreName, "AppQC", 1, 13)
}

// requireNoStore checks that the configured bucket holds no data lake store with the given name.
func requireNoStore(t *testing.T, config seqlake.DataLakeConfig, name string) {
	t.Helper()
	_, found, err := seqlake.OpenDataLakeReader(t.Context(), name, config, utils.None[threading.Pool]())
	require.NoError(t, err)
	require.False(t, found, name)
}
