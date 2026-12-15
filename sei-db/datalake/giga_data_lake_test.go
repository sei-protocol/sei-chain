package datalake

import (
	"testing"

	"github.com/sei-protocol/sei-chain/sei-db/common/threading"

	"github.com/stretchr/testify/require"

	"github.com/sei-protocol/sei-chain/sei-db/datalake/blocklake"
	"github.com/sei-protocol/sei-chain/sei-db/db_engine/seqlake"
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
	config seqlake.DataLakeConfig,
	name string,
	first types.RoadHeight,
	next types.RoadHeight,
) {
	t.Helper()
	lake, err := seqlake.NewDataLakeWriter(t.Context(), name, config, utils.None[threading.Pool]())
	require.NoError(t, err)
	defer func() { require.NoError(t, lake.Close()) }()
	firstKey, ok := lake.GetFirstKey()
	require.True(t, ok, name)
	require.Equal(t, uint64(first), firstKey, name)
	require.Equal(t, uint64(next), lake.GetDurableWatermark(), name)
}

// requireEmptyStore checks that the named data lake store, in the configured bucket, holds nothing.
func requireEmptyStore(t *testing.T, config seqlake.DataLakeConfig, name string) {
	t.Helper()
	lake, err := seqlake.NewDataLakeWriter(t.Context(), name, config, utils.None[threading.Pool]())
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

// newTestPool returns a compression pool that is closed when the test ends.
func newTestPool(t *testing.T) threading.Pool {
	pool := threading.NewFixedPool("test", 2, 2)
	t.Cleanup(pool.Close)
	return pool
}

// blockConfigs returns a config storing blocks and AppQCs, both in the configured bucket.
func blockConfigs(config seqlake.DataLakeConfig) GigaDataLakeConfig {
	gigaConfig := DefaultGigaDataLakeConfig()
	gigaConfig.BlockConfig = config
	gigaConfig.AppQCConfig = config
	return gigaConfig
}

// requireRecords checks that the bucket config names holds exactly the block and AppQC records of roads [first,
// next), each as the bytes store holds.
func requireRecords(
	t *testing.T,
	config seqlake.DataLakeConfig,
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
	config seqlake.DataLakeConfig,
	name string,
	read func(types.RoadHeight) (utils.Option[[]byte], error),
	first types.RoadHeight,
	next types.RoadHeight,
) {
	t.Helper()
	lake, found, err := seqlake.OpenDataLakeReader(t.Context(), name, config, utils.None[threading.Pool]())
	require.NoError(t, err)
	require.True(t, found, name)
	defer func() { require.NoError(t, lake.Close()) }()
	firstKey, ok := lake.GetFirstKey()
	require.True(t, ok, name)
	require.Equal(t, uint64(first), firstKey, name)
	highest, ok := lake.GetHighestKey()
	require.True(t, ok, name)
	require.Equal(t, uint64(next-1), highest, name)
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
func requireNoStore(t *testing.T, config seqlake.DataLakeConfig, name string) {
	t.Helper()
	_, found, err := seqlake.OpenDataLakeReader(t.Context(), name, config, utils.None[threading.Pool]())
	require.NoError(t, err)
	require.False(t, found, name)
}

func TestADisabledGigaDataLakeOpensNothing(t *testing.T) {
	config := DefaultGigaDataLakeConfig()
	lake, err := NewGigaDataLake(t.Context(), config, blockstore.NewTestStore(t), nil, 1, 0, newTestPool(t))
	require.NoError(t, err)
	require.False(t, lake.blockDataLakeEnabled)
	require.NoError(t, lake.Close())
}

func TestTheGigaDataLakeRefusesABucketItCannotOpen(t *testing.T) {
	config := seqlake.DefaultTestDataLakeConfig(t.TempDir())
	config.BucketURL = "unknown://bucket"
	_, err := NewGigaDataLake(
		t.Context(), blockConfigs(config), blockstore.NewTestStore(t), nil, 1, 0, newTestPool(t))
	require.Error(t, err)
}

func TestWritesEveryRecordTheBlockStoreHoldsAndWrites(t *testing.T) {
	rng := utils.TestRng()
	store := blockstore.NewTestStore(t)
	writeRoads(t, rng, store, 1, 4)
	config := seqlake.DefaultTestDataLakeConfig(t.TempDir())

	lake, err := NewGigaDataLake(t.Context(), blockConfigs(config), store, nil, 1, 0, newTestPool(t))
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
	config := seqlake.DefaultTestDataLakeConfig(t.TempDir())

	lake, err := NewGigaDataLake(t.Context(), blockConfigs(config), store, nil, 1, 0, newTestPool(t))
	require.NoError(t, err)
	writeRoads(t, rng, store, 8, 9)
	require.NoError(t, lake.Close())
	requireRecords(t, config, store, 5, 9)
}

func TestResumesAfterARestart(t *testing.T) {
	rng := utils.TestRng()
	dir := t.TempDir()
	config := seqlake.DefaultTestDataLakeConfig(t.TempDir())
	store := openBlockStore(t, dir)
	lake, err := NewGigaDataLake(t.Context(), blockConfigs(config), store, nil, 1, 0, newTestPool(t))
	require.NoError(t, err)
	writeRoads(t, rng, store, 1, 4)
	require.NoError(t, lake.Close())
	require.NoError(t, store.Close())

	store = openBlockStore(t, dir)
	defer func() { require.NoError(t, store.Close()) }()
	writeRoads(t, rng, store, 4, 8)
	lake, err = NewGigaDataLake(t.Context(), blockConfigs(config), store, nil, 1, 0, newTestPool(t))
	require.NoError(t, err)
	writeRoads(t, rng, store, 8, 9)
	require.NoError(t, lake.Close())
	requireRecords(t, config, store, 1, 9)
}

func TestRefusesToOpenWhenARecordItLacksWasPruned(t *testing.T) {
	rng := utils.TestRng()
	dir := t.TempDir()
	config := seqlake.DefaultTestDataLakeConfig(t.TempDir())
	store := openBlockStore(t, dir)
	lake, err := NewGigaDataLake(t.Context(), blockConfigs(config), store, nil, 1, 0, newTestPool(t))
	require.NoError(t, err)
	writeRoads(t, rng, store, 1, 4)
	require.NoError(t, lake.Close())
	require.NoError(t, store.Close())

	store = openBlockStore(t, dir)
	defer func() { require.NoError(t, store.Close()) }()
	writeRoads(t, rng, store, 4, 10)
	require.NoError(t, store.PruneBefore(7))
	_, err = NewGigaDataLake(t.Context(), blockConfigs(config), store, nil, 1, 0, newTestPool(t))
	require.ErrorContains(t, err, "would be missing from the data lake")
}

func TestKeepsStoresThatAreAheadOfTheBlockStore(t *testing.T) {
	config := seqlake.DefaultTestDataLakeConfig(t.TempDir())
	ahead := blockstore.NewTestStore(t)
	writeRoads(t, utils.TestRng(), ahead, 1, 9)
	lake, err := NewGigaDataLake(t.Context(), blockConfigs(config), ahead, nil, 1, 0, newTestPool(t))
	require.NoError(t, err)
	require.NoError(t, lake.Close())

	behind := blockstore.NewTestStore(t)
	writeRoads(t, utils.TestRng(), behind, 1, 6)
	lake, err = NewGigaDataLake(t.Context(), blockConfigs(config), behind, nil, 1, 0, newTestPool(t))
	require.NoError(t, err)
	require.NoError(t, lake.Close())
	requireStoreRange(t, config, blocklake.BlocksStoreName, 1, 9)
	requireStoreRange(t, config, blocklake.AppQCsStoreName, 1, 9)
}

func TestKeepsAppQCsThatAreAheadOfTheBlockStoresAppQCs(t *testing.T) {
	config := seqlake.DefaultTestDataLakeConfig(t.TempDir())
	ahead := blockstore.NewTestStore(t)
	writeRoads(t, utils.TestRng(), ahead, 1, 9)
	lake, err := NewGigaDataLake(t.Context(), blockConfigs(config), ahead, nil, 1, 0, newTestPool(t))
	require.NoError(t, err)
	require.NoError(t, lake.Close())

	rng := utils.TestRng()
	store := blockstore.NewTestStore(t)
	writeRoads(t, rng, store, 1, 6)
	writeBlocks(t, rng, store, 6, 9)
	lake, err = NewGigaDataLake(t.Context(), blockConfigs(config), store, nil, 1, 0, newTestPool(t))
	require.NoError(t, err)
	require.NoError(t, lake.Close())
	requireStoreRange(t, config, blocklake.BlocksStoreName, 1, 9)
	requireStoreRange(t, config, blocklake.AppQCsStoreName, 1, 9)
}

func TestKeepsAppQCsBehindTheBlocks(t *testing.T) {
	rng := utils.TestRng()
	store := blockstore.NewTestStore(t)
	writeRoads(t, rng, store, 1, 6)
	writeBlocks(t, rng, store, 6, 9)
	config := seqlake.DefaultTestDataLakeConfig(t.TempDir())

	lake, err := NewGigaDataLake(t.Context(), blockConfigs(config), store, nil, 1, 0, newTestPool(t))
	require.NoError(t, err)
	require.NoError(t, lake.Close())
	requireStoreRecords(t, config, blocklake.BlocksStoreName, store.ReadBlockRecord, 1, 9)
	requireStoreRecords(t, config, blocklake.AppQCsStoreName, store.ReadAppQCRecord, 1, 6)
}

func TestAnEmptyBlockStoreKeepsTheStores(t *testing.T) {
	config := seqlake.DefaultTestDataLakeConfig(t.TempDir())
	full := blockstore.NewTestStore(t)
	writeRoads(t, utils.TestRng(), full, 1, 4)
	lake, err := NewGigaDataLake(t.Context(), blockConfigs(config), full, nil, 1, 0, newTestPool(t))
	require.NoError(t, err)
	require.NoError(t, lake.Close())

	empty := blockstore.NewTestStore(t)
	lake, err = NewGigaDataLake(t.Context(), blockConfigs(config), empty, nil, 1, 0, newTestPool(t))
	require.NoError(t, err)
	require.NoError(t, lake.Close())
	requireStoreRange(t, config, blocklake.BlocksStoreName, 1, 4)
	requireStoreRange(t, config, blocklake.AppQCsStoreName, 1, 4)
}

func TestARecordThatDiffersFromTheStoredOneFailsTheStore(t *testing.T) {
	config := seqlake.DefaultTestDataLakeConfig(t.TempDir())
	rng := utils.TestRng()
	full := blockstore.NewTestStore(t)
	writeRoads(t, rng, full, 1, 4)
	lake, err := NewGigaDataLake(t.Context(), blockConfigs(config), full, nil, 1, 0, newTestPool(t))
	require.NoError(t, err)
	require.NoError(t, lake.Close())

	// Another block at road 1, as a block store holding another chain writes it.
	empty := blockstore.NewTestStore(t)
	lake, err = NewGigaDataLake(t.Context(), blockConfigs(config), empty, nil, 1, 0, newTestPool(t))
	require.NoError(t, err)
	require.NoError(t, empty.WriteBlock(t.Context(), genRoadBlock(rng, 1)))
	require.ErrorContains(t, lake.Close(), "key 1 was put again")
}

func TestAnEmptyBlockStoreContinuesTheStoresAtTheInitialHeight(t *testing.T) {
	config := seqlake.DefaultTestDataLakeConfig(t.TempDir())
	rng := utils.TestRng()
	full := blockstore.NewTestStore(t)
	writeRoads(t, rng, full, 1, 6)
	lake, err := NewGigaDataLake(t.Context(), blockConfigs(config), full, nil, 1, 0, newTestPool(t))
	require.NoError(t, err)
	require.NoError(t, lake.Close())

	empty := blockstore.NewTestStore(t)
	lake, err = NewGigaDataLake(t.Context(), blockConfigs(config), empty, nil, 6, 0, newTestPool(t))
	require.NoError(t, err)
	require.NoError(t, empty.WriteBlock(t.Context(), genRoadBlock(rng, 6)))
	require.NoError(t, lake.Close())
	requireStoreRange(t, config, blocklake.BlocksStoreName, 1, 7)
	requireStoreRange(t, config, blocklake.AppQCsStoreName, 1, 6)
}

func TestAnEmptyBlockStoreMustStartAtTheInitialHeight(t *testing.T) {
	config := seqlake.DefaultTestDataLakeConfig(t.TempDir())
	rng := utils.TestRng()
	full := blockstore.NewTestStore(t)
	writeRoads(t, rng, full, 1, 6)
	lake, err := NewGigaDataLake(t.Context(), blockConfigs(config), full, nil, 1, 0, newTestPool(t))
	require.NoError(t, err)
	require.NoError(t, lake.Close())

	empty := blockstore.NewTestStore(t)
	lake, err = NewGigaDataLake(t.Context(), blockConfigs(config), empty, nil, 6, 0, newTestPool(t))
	require.NoError(t, err)
	defer func() { require.NoError(t, lake.Close()) }()
	require.ErrorContains(t, empty.WriteBlock(t.Context(), genRoadBlock(rng, 9)), "gap")
}

func TestWritesOnlyTheStoresThatAreOn(t *testing.T) {
	rng := utils.TestRng()
	store := blockstore.NewTestStore(t)
	writeRoads(t, rng, store, 1, 4)
	config := seqlake.DefaultTestDataLakeConfig(t.TempDir())

	gigaConfig := DefaultGigaDataLakeConfig()
	gigaConfig.BlockConfig = config
	lake, err := NewGigaDataLake(t.Context(), gigaConfig, store, nil, 1, 0, newTestPool(t))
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
	blocksConfig := seqlake.DefaultTestDataLakeConfig(t.TempDir())
	appQCsConfig := seqlake.DefaultTestDataLakeConfig(t.TempDir())
	config := DefaultGigaDataLakeConfig()
	config.BlockConfig = blocksConfig
	config.AppQCConfig = appQCsConfig

	lake, err := NewGigaDataLake(t.Context(), config, store, nil, 1, 0, newTestPool(t))
	require.NoError(t, err)
	require.NoError(t, lake.Close())
	requireStoreRecords(t, blocksConfig, blocklake.BlocksStoreName, store.ReadBlockRecord, 1, 4)
	requireStoreRecords(t, appQCsConfig, blocklake.AppQCsStoreName, store.ReadAppQCRecord, 1, 4)
	requireNoStore(t, blocksConfig, blocklake.AppQCsStoreName)
	requireNoStore(t, appQCsConfig, blocklake.BlocksStoreName)
}
