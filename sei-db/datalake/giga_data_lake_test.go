package datalake

import (
	"errors"
	"fmt"
	"testing"

	"github.com/sei-protocol/sei-chain/sei-db/common/threading"

	"github.com/stretchr/testify/require"

	"github.com/sei-protocol/sei-chain/sei-db/datalake/blocklake"
	"github.com/sei-protocol/sei-chain/sei-db/db_engine/cdkdatalake"
	"github.com/sei-protocol/sei-chain/sei-tendermint/autobahn/blockstore"
	"github.com/sei-protocol/sei-chain/sei-tendermint/autobahn/types"
	"github.com/sei-protocol/sei-chain/sei-tendermint/libs/utils"
)

// openBlockStore opens the block store in dir. The caller closes it.
func openBlockStore(t *testing.T, dir string) *blockstore.Store {
	t.Helper()
	config, err := blockstore.DefaultConfig(dir)
	require.NoError(t, err)
	store, err := blockstore.New(config)
	require.NoError(t, err)
	return store
}

// genRoadBlock returns a random block for the given road.
func genRoadBlock(rng utils.Rng, road types.RoadHeight) *types.RoadBlock {
	laneBlock := types.GenLaneBlock(rng)
	qc := types.GenFullCommitQCAt(rng, road, 1)
	qc = types.NewFullCommitQC(qc.QC(), []*types.LaneBlockHeader{laneBlock.Header()})
	return types.NewRoadBlock(qc, []*types.LaneBlock{laneBlock})
}

// writeBlocks writes the blocks of roads [from, to) to store, without their AppProposals or AppQCs, then flushes it.
func writeBlocks(t *testing.T, rng utils.Rng, store *blockstore.Store, from types.RoadHeight, to types.RoadHeight) {
	t.Helper()
	for road := from; road < to; road++ {
		require.NoError(t, store.WriteBlock(t.Context(), genRoadBlock(rng, road)))
	}
	require.NoError(t, store.Flush())
}

// requireStoreRange checks that the named data lake store, in the configured bucket, holds exactly roads
// [first, next).
func requireStoreRange(
	t *testing.T,
	config cdkdatalake.DataLakeConfig,
	name string,
	first types.RoadHeight,
	next types.RoadHeight,
) {
	t.Helper()
	lake, err := cdkdatalake.NewCDKDataLake(t.Context(), name, false, config, utils.None[threading.Pool]())
	require.NoError(t, err)
	defer func() { require.NoError(t, lake.Close()) }()
	firstKey, ok := lake.GetFirstKey()
	require.True(t, ok, name)
	require.Equal(t, uint64(first), firstKey, name)
	require.Equal(t, uint64(next), lake.GetDurableWatermark(), name)
}

// requireEmptyStore checks that the named data lake store, in the configured bucket, holds nothing.
func requireEmptyStore(t *testing.T, config cdkdatalake.DataLakeConfig, name string) {
	t.Helper()
	lake, err := cdkdatalake.NewCDKDataLake(t.Context(), name, false, config, utils.None[threading.Pool]())
	require.NoError(t, err)
	defer func() { require.NoError(t, lake.Close()) }()
	_, ok := lake.GetFirstKey()
	require.False(t, ok, name)
}

// writeRoads writes the block, AppProposal and AppQC of roads [from, to) to store, then flushes it.
func writeRoads(t *testing.T, rng utils.Rng, store *blockstore.Store, from, to types.RoadHeight) {
	t.Helper()
	for road := from; road < to; road++ {
		require.NoError(t, store.WriteBlock(t.Context(), genRoadBlock(rng, road)))
		appProposal := types.GenAppProposalAt(rng, road)
		require.NoError(t, store.WriteAppProposal(appProposal))
		require.NoError(t, store.WriteAppQC(t.Context(), types.GenAppQCFor(rng, appProposal)))
	}
	require.NoError(t, store.Flush())
}

// openTestGigaDataLake opens a data lake over store as the storage manager does: its blocks and AppQCs stores roll
// back to the block store's next road block numbers, or to initialHeight while the block store is empty, and are
// then repaired from the block store.
func openTestGigaDataLake(
	t *testing.T,
	config GigaDataLakeConfig,
	store *blockstore.Store,
	// The chain's initial height.
	initialHeight types.RoadHeight,
) (*GigaDataLake, error) {
	t.Helper()
	nextBlock, nextAppQC := initialHeight, initialHeight
	if status, ok := store.Status().Get(); ok {
		nextBlock, nextAppQC = status.NextBlock, status.NextAppQC
	}
	lake, err := NewGigaDataLake(t.Context(), config, nextBlock, nextAppQC, 0)
	if err != nil {
		return nil, fmt.Errorf("open the data lake: %w", err)
	}
	if err := lake.RepairBlocks(t.Context(), store); err != nil {
		return nil, fmt.Errorf("repair the block data lake: %w", errors.Join(err, lake.Close()))
	}
	return lake, nil
}

// blockConfigs returns a config storing blocks and AppQCs, both in the configured bucket.
func blockConfigs(config cdkdatalake.DataLakeConfig) GigaDataLakeConfig {
	gigaConfig := DefaultGigaDataLakeConfig()
	gigaConfig.BlockConfig = config
	gigaConfig.AppQCConfig = config
	return gigaConfig
}

// requireRecords checks that the bucket config names holds exactly the block and AppQC records of roads [first,
// next), each as the bytes store holds.
func requireRecords(
	t *testing.T,
	config cdkdatalake.DataLakeConfig,
	store *blockstore.Store,
	first, next types.RoadHeight,
) {
	t.Helper()
	requireStoreRecords(t, config, blocklake.BlocksStoreName, store.ReadBlockRecord, first, next)
	requireStoreRecords(t, config, blocklake.AppQCsStoreName, store.ReadAppQCRecord, first, next)
}

// requireStoreRecords checks that the named data lake store, in the configured bucket, holds exactly the records of
// roads [first, next), each as the block store holds it.
func requireStoreRecords(
	t *testing.T,
	config cdkdatalake.DataLakeConfig,
	name string,
	read func(types.RoadHeight) (utils.Option[[]byte], error),
	first, next types.RoadHeight,
) {
	t.Helper()
	lake, err := cdkdatalake.NewCDKDataLake(t.Context(), name, false, config, utils.None[threading.Pool]())
	require.NoError(t, err)
	defer func() { require.NoError(t, lake.Close()) }()
	firstKey, ok := lake.GetFirstKey()
	require.True(t, ok, name)
	require.Equal(t, uint64(first), firstKey, name)
	require.Equal(t, uint64(next), lake.GetDurableWatermark(), name)
	for road := first; road < next; road++ {
		stored, err := read(road)
		require.NoError(t, err)
		got, ok, err := lake.Get(t.Context(), uint64(road))
		require.NoError(t, err)
		require.True(t, ok, "%s road %d", name, road)
		require.Equal(t, stored.OrPanic("stored record"), got, "%s road %d", name, road)
	}
}

// requireNoStore checks that the configured bucket holds no data lake store with the given name.
func requireNoStore(t *testing.T, config cdkdatalake.DataLakeConfig, name string) {
	t.Helper()
	_, found, err := cdkdatalake.OpenReadOnlyDataLake(t.Context(), name, config, utils.None[threading.Pool]())
	require.NoError(t, err)
	require.False(t, found, name)
}

func TestADisabledGigaDataLakeOpensNothing(t *testing.T) {
	config := DefaultGigaDataLakeConfig()
	lake, err := openTestGigaDataLake(t, config, blockstore.NewTestStore(t), 1)
	require.NoError(t, err)
	require.Nil(t, lake.blockDataLake)
	require.NoError(t, lake.Close())
}

func TestTheGigaDataLakeRefusesABucketItCannotOpen(t *testing.T) {
	config := cdkdatalake.DefaultTestDataLakeConfig(t.TempDir())
	config.BucketURL = "unknown://bucket"
	_, err := openTestGigaDataLake(t, blockConfigs(config), blockstore.NewTestStore(t), 1)
	require.Error(t, err)
}

func TestWritesEveryRecordTheBlockStoreHoldsAndWrites(t *testing.T) {
	rng := utils.TestRng()
	store := blockstore.NewTestStore(t)
	writeRoads(t, rng, store, 1, 4)
	config := cdkdatalake.DefaultTestDataLakeConfig(t.TempDir())

	lake, err := openTestGigaDataLake(t, blockConfigs(config), store, 1)
	require.NoError(t, err)
	writeRoads(t, rng, store, 4, 8)
	require.NoError(t, lake.Close())
	requireRecords(t, config, store, 1, 8)
}

func TestStartsAtTheLowestRetainedRoad(t *testing.T) {
	rng := utils.TestRng()
	store := blockstore.NewTestStore(t)
	writeRoads(t, rng, store, 1, 8)
	require.NoError(t, store.PruneBefore(5))
	config := cdkdatalake.DefaultTestDataLakeConfig(t.TempDir())

	lake, err := openTestGigaDataLake(t, blockConfigs(config), store, 1)
	require.NoError(t, err)
	writeRoads(t, rng, store, 8, 9)
	require.NoError(t, lake.Close())
	requireRecords(t, config, store, 5, 9)
}

func TestResumesAfterARestart(t *testing.T) {
	rng := utils.TestRng()
	dir := t.TempDir()
	config := cdkdatalake.DefaultTestDataLakeConfig(t.TempDir())
	store := openBlockStore(t, dir)
	lake, err := openTestGigaDataLake(t, blockConfigs(config), store, 1)
	require.NoError(t, err)
	writeRoads(t, rng, store, 1, 4)
	require.NoError(t, lake.Close())
	require.NoError(t, store.Close())

	store = openBlockStore(t, dir)
	defer func() { require.NoError(t, store.Close()) }()
	writeRoads(t, rng, store, 4, 8)
	lake, err = openTestGigaDataLake(t, blockConfigs(config), store, 1)
	require.NoError(t, err)
	writeRoads(t, rng, store, 8, 9)
	require.NoError(t, lake.Close())
	requireRecords(t, config, store, 1, 9)
}

func TestRefusesToOpenWhenARecordItLacksWasPruned(t *testing.T) {
	rng := utils.TestRng()
	dir := t.TempDir()
	config := cdkdatalake.DefaultTestDataLakeConfig(t.TempDir())
	store := openBlockStore(t, dir)
	lake, err := openTestGigaDataLake(t, blockConfigs(config), store, 1)
	require.NoError(t, err)
	writeRoads(t, rng, store, 1, 4)
	require.NoError(t, lake.Close())
	require.NoError(t, store.Close())

	store = openBlockStore(t, dir)
	defer func() { require.NoError(t, store.Close()) }()
	writeRoads(t, rng, store, 4, 10)
	require.NoError(t, store.PruneBefore(7))
	_, err = openTestGigaDataLake(t, blockConfigs(config), store, 1)
	require.ErrorContains(t, err, "would be missing from the data lake")
}

func TestRollsTheStoresBackToTheBlockStore(t *testing.T) {
	config := cdkdatalake.DefaultTestDataLakeConfig(t.TempDir())
	ahead := blockstore.NewTestStore(t)
	writeRoads(t, utils.TestRng(), ahead, 1, 9)
	lake, err := openTestGigaDataLake(t, blockConfigs(config), ahead, 1)
	require.NoError(t, err)
	require.NoError(t, lake.Close())

	rng := utils.TestRng()
	store := blockstore.NewTestStore(t)
	writeRoads(t, rng, store, 1, 6)
	lake, err = openTestGigaDataLake(t, blockConfigs(config), store, 1)
	require.NoError(t, err)
	writeRoads(t, rng, store, 6, 7)
	require.NoError(t, lake.Close())
	requireStoreRange(t, config, blocklake.BlocksStoreName, 1, 7)
	requireStoreRange(t, config, blocklake.AppQCsStoreName, 1, 7)
}

func TestRollsTheAppQCsBackToTheBlockStoresAppQCs(t *testing.T) {
	config := cdkdatalake.DefaultTestDataLakeConfig(t.TempDir())
	ahead := blockstore.NewTestStore(t)
	writeRoads(t, utils.TestRng(), ahead, 1, 9)
	lake, err := openTestGigaDataLake(t, blockConfigs(config), ahead, 1)
	require.NoError(t, err)
	require.NoError(t, lake.Close())

	rng := utils.TestRng()
	store := blockstore.NewTestStore(t)
	writeRoads(t, rng, store, 1, 6)
	writeBlocks(t, rng, store, 6, 9)
	lake, err = openTestGigaDataLake(t, blockConfigs(config), store, 1)
	require.NoError(t, err)
	require.NoError(t, lake.Close())
	requireStoreRange(t, config, blocklake.BlocksStoreName, 1, 9)
	requireStoreRange(t, config, blocklake.AppQCsStoreName, 1, 6)
}

func TestKeepsAppQCsBehindTheBlocks(t *testing.T) {
	rng := utils.TestRng()
	store := blockstore.NewTestStore(t)
	writeRoads(t, rng, store, 1, 6)
	writeBlocks(t, rng, store, 6, 9)
	config := cdkdatalake.DefaultTestDataLakeConfig(t.TempDir())

	lake, err := openTestGigaDataLake(t, blockConfigs(config), store, 1)
	require.NoError(t, err)
	require.NoError(t, lake.Close())
	requireStoreRecords(t, config, blocklake.BlocksStoreName, store.ReadBlockRecord, 1, 9)
	requireStoreRecords(t, config, blocklake.AppQCsStoreName, store.ReadAppQCRecord, 1, 6)
}

func TestAnEmptyBlockStoreRollsTheStoresBackToTheInitialHeight(t *testing.T) {
	config := cdkdatalake.DefaultTestDataLakeConfig(t.TempDir())
	rng := utils.TestRng()
	full := blockstore.NewTestStore(t)
	writeRoads(t, rng, full, 1, 4)
	lake, err := openTestGigaDataLake(t, blockConfigs(config), full, 1)
	require.NoError(t, err)
	require.NoError(t, lake.Close())

	empty := blockstore.NewTestStore(t)
	lake, err = openTestGigaDataLake(t, blockConfigs(config), empty, 1)
	require.NoError(t, err)
	require.NoError(t, empty.WriteBlock(t.Context(), genRoadBlock(rng, 1)))
	require.NoError(t, lake.Close())
	requireStoreRange(t, config, blocklake.BlocksStoreName, 1, 2)
	requireEmptyStore(t, config, blocklake.AppQCsStoreName)
}

func TestAnEmptyBlockStoreContinuesTheStoresAtTheInitialHeight(t *testing.T) {
	config := cdkdatalake.DefaultTestDataLakeConfig(t.TempDir())
	rng := utils.TestRng()
	full := blockstore.NewTestStore(t)
	writeRoads(t, rng, full, 1, 6)
	lake, err := openTestGigaDataLake(t, blockConfigs(config), full, 1)
	require.NoError(t, err)
	require.NoError(t, lake.Close())

	empty := blockstore.NewTestStore(t)
	lake, err = openTestGigaDataLake(t, blockConfigs(config), empty, 6)
	require.NoError(t, err)
	require.NoError(t, empty.WriteBlock(t.Context(), genRoadBlock(rng, 6)))
	require.NoError(t, lake.Close())
	requireStoreRange(t, config, blocklake.BlocksStoreName, 1, 7)
	requireStoreRange(t, config, blocklake.AppQCsStoreName, 1, 6)
}

func TestAnEmptyBlockStoreMustStartAtTheInitialHeight(t *testing.T) {
	config := cdkdatalake.DefaultTestDataLakeConfig(t.TempDir())
	rng := utils.TestRng()
	full := blockstore.NewTestStore(t)
	writeRoads(t, rng, full, 1, 6)
	lake, err := openTestGigaDataLake(t, blockConfigs(config), full, 1)
	require.NoError(t, err)
	require.NoError(t, lake.Close())

	empty := blockstore.NewTestStore(t)
	lake, err = openTestGigaDataLake(t, blockConfigs(config), empty, 6)
	require.NoError(t, err)
	defer func() { require.NoError(t, lake.Close()) }()
	require.ErrorContains(t, empty.WriteBlock(t.Context(), genRoadBlock(rng, 9)), "gap")
}

func TestWritesOnlyTheStoresThatAreOn(t *testing.T) {
	rng := utils.TestRng()
	store := blockstore.NewTestStore(t)
	writeRoads(t, rng, store, 1, 4)
	config := cdkdatalake.DefaultTestDataLakeConfig(t.TempDir())

	gigaConfig := DefaultGigaDataLakeConfig()
	gigaConfig.BlockConfig = config
	lake, err := openTestGigaDataLake(t, gigaConfig, store, 1)
	require.NoError(t, err)
	writeRoads(t, rng, store, 4, 6)
	require.NoError(t, lake.Close())
	requireStoreRecords(t, config, blocklake.BlocksStoreName, store.ReadBlockRecord, 1, 6)
	requireNoStore(t, config, blocklake.AppQCsStoreName)
}

func TestWritesEachStoreToItsOwnBucket(t *testing.T) {
	rng := utils.TestRng()
	store := blockstore.NewTestStore(t)
	writeRoads(t, rng, store, 1, 4)
	blocksConfig := cdkdatalake.DefaultTestDataLakeConfig(t.TempDir())
	appQCsConfig := cdkdatalake.DefaultTestDataLakeConfig(t.TempDir())
	config := DefaultGigaDataLakeConfig()
	config.BlockConfig = blocksConfig
	config.AppQCConfig = appQCsConfig

	lake, err := openTestGigaDataLake(t, config, store, 1)
	require.NoError(t, err)
	require.NoError(t, lake.Close())
	requireStoreRecords(t, blocksConfig, blocklake.BlocksStoreName, store.ReadBlockRecord, 1, 4)
	requireStoreRecords(t, appQCsConfig, blocklake.AppQCsStoreName, store.ReadAppQCRecord, 1, 4)
	requireNoStore(t, blocksConfig, blocklake.AppQCsStoreName)
	requireNoStore(t, appQCsConfig, blocklake.BlocksStoreName)
}

// The collector keeps the block store's records the data lake could still lose only if it is handed the data lake.
func TestTheBlockDataLakeIsReportedOnlyWhenItIsOn(t *testing.T) {
	without, err := NewGigaDataLake(t.Context(), DefaultGigaDataLakeConfig(), 0, 0, 0)
	require.NoError(t, err)
	require.Nil(t, without.BlockDataLake())
	require.NoError(t, without.Close())

	config := cdkdatalake.DefaultTestDataLakeConfig(t.TempDir())
	with, err := NewGigaDataLake(t.Context(), blockConfigs(config), 1, 1, 0)
	require.NoError(t, err)
	defer func() { require.NoError(t, with.Close()) }()
	require.Same(t, with.blockDataLake, with.BlockDataLake())
}

// openSeededBlockStore opens a block store that starts from a seed at road.
func openSeededBlockStore(t *testing.T, rng utils.Rng, road types.RoadHeight) *blockstore.Store {
	t.Helper()
	config, err := blockstore.DefaultConfig(t.TempDir())
	require.NoError(t, err)
	config.Seed = utils.Some(blockstore.Seed{
		CommitQC: genRoadBlock(rng, road).QC().QC(),
		AppQC:    types.GenAppQCFor(rng, types.GenAppProposalAt(rng, road)),
	})
	store, err := blockstore.New(config)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, store.Close()) })
	return store
}

func TestSeededBlockStoreRepairsAndWritesNextRoad(t *testing.T) {
	rng := utils.TestRng()
	store := openSeededBlockStore(t, rng, 5)

	config := cdkdatalake.DefaultTestDataLakeConfig(t.TempDir())
	lake, err := openTestGigaDataLake(t, blockConfigs(config), store, 1)
	require.NoError(t, err)
	writeRoads(t, rng, store, 6, 8)
	require.NoError(t, lake.Close())

	requireRecords(t, config, store, 6, 8)
}

// TestSeededBlockStoreContinuesAnExistingDataLake opens a data lake that another block store wrote over a block
// store seeded at road 5, which holds no block at road 5.
func TestSeededBlockStoreContinuesAnExistingDataLake(t *testing.T) {
	for _, tc := range []struct {
		name string
		// next is the road after the last one in the data lake.
		next    types.RoadHeight
		wantErr string
	}{
		{name: "ends below the seed", next: 5, wantErr: "heights 5 to 5 would be missing from the data lake"},
		{name: "ends at the seed", next: 6},
		{name: "ends above the seed", next: 9},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rng := utils.TestRng()
			earlierConfig, err := blockstore.DefaultConfig(t.TempDir())
			require.NoError(t, err)
			earlier, err := blockstore.New(earlierConfig)
			require.NoError(t, err)
			defer func() { require.NoError(t, earlier.Close()) }()
			writeRoads(t, rng, earlier, 1, tc.next)
			config := cdkdatalake.DefaultTestDataLakeConfig(t.TempDir())
			lake, err := openTestGigaDataLake(t, blockConfigs(config), earlier, 1)
			require.NoError(t, err)
			require.NoError(t, lake.Close())

			lake, err = openTestGigaDataLake(t, blockConfigs(config), openSeededBlockStore(t, rng, 5), 1)
			if tc.wantErr != "" {
				require.ErrorContains(t, err, tc.wantErr)
				return
			}
			require.NoError(t, err)
			require.NoError(t, lake.Close())
			// The roads above the seed are rolled back, and the seeded store writes them again.
			requireRecords(t, config, earlier, 1, 6)
		})
	}
}
