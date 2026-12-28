package blocklake

import (
	"fmt"
	"testing"

	"github.com/sei-protocol/sei-chain/sei-db/common/threading"

	"github.com/stretchr/testify/require"

	datalaketypes "github.com/sei-protocol/sei-chain/sei-db/datalake/types"
	"github.com/sei-protocol/sei-chain/sei-db/db_engine/cdkdatalake"
	"github.com/sei-protocol/sei-chain/sei-tendermint/autobahn/types"
	"github.com/sei-protocol/sei-chain/sei-tendermint/libs/utils"
)

// openTestDataLake opens a block data lake storing blocks and AppQCs in the configured bucket, and closes it when the
// test finishes.
func openTestDataLake(t *testing.T, config cdkdatalake.DataLakeConfig) *BlockDataLake {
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

// requireStored checks that the data lake store holds exactly the test records of kind for roads [first, next).
func requireStored(t *testing.T, store datalaketypes.DataLake, kind string, first, next types.RoadHeight) {
	t.Helper()
	require.NoError(t, store.Flush(t.Context()))
	firstKey, ok := store.GetFirstKey()
	require.True(t, ok)
	require.Equal(t, uint64(first), firstKey)
	require.Equal(t, uint64(next), store.GetDurableWatermark())
	for road := first; road < next; road++ {
		got, ok, err := store.Get(t.Context(), uint64(road))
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
	require.NoError(t, lake.Flush(t.Context()))
	require.Equal(t, utils.Some(types.RoadHeight(8)), lake.NextBlock())
	require.False(t, lake.NextAppQC().IsPresent())
}

func TestRefusesARoadItAlreadyHolds(t *testing.T) {
	lake := openTestDataLake(t, cdkdatalake.DefaultTestDataLakeConfig(t.TempDir()))
	for road := types.RoadHeight(1); road < 4; road++ {
		require.NoError(t, lake.WriteBlock(t.Context(), road, testRecord("block", road)))
	}

	require.Error(t, lake.WriteBlock(t.Context(), 2, []byte("another")))
	requireStored(t, lake.blocks, "block", 1, 4)
}

func TestRefusesAGap(t *testing.T) {
	lake := openTestDataLake(t, cdkdatalake.DefaultTestDataLakeConfig(t.TempDir()))
	require.NoError(t, lake.WriteBlock(t.Context(), 1, testRecord("block", 1)))

	require.Error(t, lake.WriteBlock(t.Context(), 3, testRecord("block", 3)))
	require.NoError(t, lake.Flush(t.Context()))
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
	lake, err := NewBlockDataLake(t.Context(), config, config, utils.None[threading.Pool]())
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

func TestRefusesToStoreNeitherBlocksNorAppQCs(t *testing.T) {
	_, err := NewBlockDataLake(
		t.Context(), cdkdatalake.DataLakeConfig{}, cdkdatalake.DataLakeConfig{}, utils.None[threading.Pool]())
	require.Error(t, err)
}

func TestStoresOnlyBlocksWhenAppQCsAreOff(t *testing.T) {
	config := cdkdatalake.DefaultTestDataLakeConfig(t.TempDir())
	lake, err := NewBlockDataLake(t.Context(), config, cdkdatalake.DataLakeConfig{}, utils.None[threading.Pool]())
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, lake.Close()) })
	require.True(t, lake.StoresBlocks())
	require.False(t, lake.StoresAppQCs())
	for road := types.RoadHeight(1); road < 4; road++ {
		require.NoError(t, lake.WriteBlock(t.Context(), road, testRecord("block", road)))
		require.NoError(t, lake.WriteAppQC(t.Context(), road, testRecord("AppQC", road)))
	}

	requireStored(t, lake.blocks, "block", 1, 4)
	require.False(t, lake.NextAppQC().IsPresent())
	require.Equal(t, types.RoadHeight(4), lake.DurableWatermark())
	requireNoStore(t, config, AppQCsStoreName)
}

func TestStoresOnlyAppQCsWhenBlocksAreOff(t *testing.T) {
	config := cdkdatalake.DefaultTestDataLakeConfig(t.TempDir())
	lake, err := NewBlockDataLake(t.Context(), cdkdatalake.DataLakeConfig{}, config, utils.None[threading.Pool]())
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, lake.Close()) })
	require.False(t, lake.StoresBlocks())
	require.True(t, lake.StoresAppQCs())
	for road := types.RoadHeight(1); road < 4; road++ {
		require.NoError(t, lake.WriteBlock(t.Context(), road, testRecord("block", road)))
		require.NoError(t, lake.WriteAppQC(t.Context(), road, testRecord("AppQC", road)))
	}

	requireStored(t, lake.appQCs, "AppQC", 1, 4)
	require.False(t, lake.NextBlock().IsPresent())
	require.Equal(t, types.RoadHeight(4), lake.DurableWatermark())
	requireNoStore(t, config, BlocksStoreName)
}

func TestStoresBlocksAndAppQCsInTheirOwnBuckets(t *testing.T) {
	blocksConfig := cdkdatalake.DefaultTestDataLakeConfig(t.TempDir())
	appQCsConfig := cdkdatalake.DefaultTestDataLakeConfig(t.TempDir())
	lake, err := NewBlockDataLake(t.Context(), blocksConfig, appQCsConfig, utils.None[threading.Pool]())
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, lake.Close()) })
	require.NoError(t, lake.WriteBlock(t.Context(), 1, testRecord("block", 1)))
	require.NoError(t, lake.WriteAppQC(t.Context(), 1, testRecord("AppQC", 1)))
	require.NoError(t, lake.Flush(t.Context()))

	requireNoStore(t, blocksConfig, AppQCsStoreName)
	requireNoStore(t, appQCsConfig, BlocksStoreName)
	requireStored(t, lake.blocks, "block", 1, 2)
	requireStored(t, lake.appQCs, "AppQC", 1, 2)
}

// writeTestRoads writes the test block and AppQC records of roads [1, next) to a new block data lake in the configured
// bucket, then closes it.
func writeTestRoads(t *testing.T, config cdkdatalake.DataLakeConfig, next types.RoadHeight) {
	t.Helper()
	lake, err := NewBlockDataLake(t.Context(), config, config, utils.None[threading.Pool]())
	require.NoError(t, err)
	for road := types.RoadHeight(1); road < next; road++ {
		require.NoError(t, lake.WriteBlock(t.Context(), road, testRecord("block", road)))
		require.NoError(t, lake.WriteAppQC(t.Context(), road, testRecord("AppQC", road)))
	}
	require.NoError(t, lake.Close())
}

func TestRollBackBlockDataLakeCutsEachStoreToItsOwnNextRoad(t *testing.T) {
	config := cdkdatalake.DefaultTestDataLakeConfig(t.TempDir())
	writeTestRoads(t, config, 8)

	require.NoError(t, RollBackBlockDataLake(t.Context(), config, config, 6, 4))

	lake := openTestDataLake(t, config)
	requireStored(t, lake.blocks, "block", 1, 6)
	requireStored(t, lake.appQCs, "AppQC", 1, 4)
}

func TestRollBackBlockDataLakeLeavesADisabledStoreAlone(t *testing.T) {
	config := cdkdatalake.DefaultTestDataLakeConfig(t.TempDir())
	writeTestRoads(t, config, 8)
	disabled := config
	disabled.Enabled = false

	require.NoError(t, RollBackBlockDataLake(t.Context(), config, disabled, 3, 3))

	lake := openTestDataLake(t, config)
	requireStored(t, lake.blocks, "block", 1, 3)
	requireStored(t, lake.appQCs, "AppQC", 1, 8)
}

func TestRollBackBlockDataLakeLeavesAMissingStoreAlone(t *testing.T) {
	config := cdkdatalake.DefaultTestDataLakeConfig(t.TempDir())

	require.NoError(t, RollBackBlockDataLake(t.Context(), config, config, 3, 3))

	requireNoStore(t, config, BlocksStoreName)
	requireNoStore(t, config, AppQCsStoreName)
}

// requireNoStore checks that the configured bucket holds no data lake store with the given name.
func requireNoStore(t *testing.T, config cdkdatalake.DataLakeConfig, name string) {
	t.Helper()
	_, found, err := cdkdatalake.OpenReadOnlyDataLake(t.Context(), name, config, utils.None[threading.Pool]())
	require.NoError(t, err)
	require.False(t, found, name)
}

func TestTheBlockRollbackFloorTrailsTheHighestDurableBlockByTheRollbackWindow(t *testing.T) {
	lake := openTestDataLake(t, cdkdatalake.DefaultTestDataLakeConfig(t.TempDir()))
	require.Zero(t, lake.GetRollbackFloor(0))

	for block := types.RoadHeight(3); block < 10; block++ {
		require.NoError(t, lake.WriteBlock(t.Context(), block, testRecord("block", block)))
		require.NoError(t, lake.WriteAppQC(t.Context(), block, testRecord("AppQC", block)))
	}
	require.NoError(t, lake.Flush(t.Context()))
	for window, want := range map[uint64]uint64{0: 9, 4: 5, 9: 0, 1_000: 0} {
		require.Equal(t, want, lake.GetRollbackFloor(window), "rollback window %d", window)
	}
}

func TestTheBlockDataLakesLatestBlockIsTheHighestBlockDurableInEveryStore(t *testing.T) {
	lake := openTestDataLake(t, cdkdatalake.DefaultTestDataLakeConfig(t.TempDir()))
	latest, err := lake.GetLatestBlock()
	require.NoError(t, err)
	require.Zero(t, latest)

	for block := types.RoadHeight(1); block < 6; block++ {
		require.NoError(t, lake.WriteBlock(t.Context(), block, testRecord("block", block)))
	}
	for block := types.RoadHeight(1); block < 4; block++ {
		require.NoError(t, lake.WriteAppQC(t.Context(), block, testRecord("AppQC", block)))
	}
	require.NoError(t, lake.Flush(t.Context()))
	latest, err = lake.GetLatestBlock()
	require.NoError(t, err)
	require.Equal(t, uint64(3), latest)
}

func TestPruningTheBlockDataLakeKeepsEveryBlock(t *testing.T) {
	lake := openTestDataLake(t, cdkdatalake.DefaultTestDataLakeConfig(t.TempDir()))
	for block := types.RoadHeight(1); block < 10; block++ {
		require.NoError(t, lake.WriteBlock(t.Context(), block, testRecord("block", block)))
	}
	require.NoError(t, lake.Flush(t.Context()))

	require.NoError(t, lake.SetPruningHeight(100))
	requireStored(t, lake.blocks, "block", 1, 10)
}
