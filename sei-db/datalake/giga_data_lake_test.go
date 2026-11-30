package datalake

import (
	"testing"

	"github.com/stretchr/testify/require"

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

// writeRoads writes the block, AppProposal and AppQC of roads [from, to) to store, then flushes it.
func writeRoads(t *testing.T, rng utils.Rng, store *blockstore.Store, from, to types.RoadHeight) {
	t.Helper()
	for road := from; road < to; road++ {
		laneBlock := types.GenLaneBlock(rng)
		qc := types.GenFullCommitQCAt(rng, road, 1)
		qc = types.NewFullCommitQC(qc.QC(), []*types.LaneBlockHeader{laneBlock.Header()})
		require.NoError(t, store.WriteBlock(t.Context(), types.NewRoadBlock(qc, []*types.LaneBlock{laneBlock})))
		appProposal := types.GenAppProposalAt(rng, road)
		require.NoError(t, store.WriteAppProposal(appProposal))
		require.NoError(t, store.WriteAppQC(t.Context(), types.GenAppQCFor(rng, appProposal)))
	}
	require.NoError(t, store.Flush())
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
	for name, read := range map[string]func(types.RoadHeight) (utils.Option[[]byte], error){
		"blocks":  store.ReadBlockRecord,
		"app_qcs": store.ReadAppQCRecord,
	} {
		lake, err := cdkdatalake.NewCDKDataLake(t.Context(), name, false, config)
		require.NoError(t, err)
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
		require.NoError(t, lake.Close())
	}
}

func TestADisabledGigaDataLakeOpensNothing(t *testing.T) {
	lake, err := NewGigaDataLake(t.Context(), nil, blockstore.NewTestStore(t))
	require.NoError(t, err)
	require.Nil(t, lake.blockDataLake)
	require.NoError(t, lake.Close())
}

func TestTheGigaDataLakeRefusesABucketItCannotOpen(t *testing.T) {
	config := cdkdatalake.DefaultTestDataLakeConfig(t.TempDir())
	config.BucketURL = "unknown://bucket"
	_, err := NewGigaDataLake(t.Context(), &config, blockstore.NewTestStore(t))
	require.Error(t, err)
}

func TestWritesEveryRecordTheBlockStoreHoldsAndWrites(t *testing.T) {
	rng := utils.TestRng()
	store := blockstore.NewTestStore(t)
	writeRoads(t, rng, store, 1, 4)
	config := cdkdatalake.DefaultTestDataLakeConfig(t.TempDir())

	lake, err := NewGigaDataLake(t.Context(), &config, store)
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

	lake, err := NewGigaDataLake(t.Context(), &config, store)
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
	lake, err := NewGigaDataLake(t.Context(), &config, store)
	require.NoError(t, err)
	writeRoads(t, rng, store, 1, 4)
	require.NoError(t, lake.Close())
	require.NoError(t, store.Close())

	store = openBlockStore(t, dir)
	defer func() { require.NoError(t, store.Close()) }()
	writeRoads(t, rng, store, 4, 8)
	lake, err = NewGigaDataLake(t.Context(), &config, store)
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
	lake, err := NewGigaDataLake(t.Context(), &config, store)
	require.NoError(t, err)
	writeRoads(t, rng, store, 1, 4)
	require.NoError(t, lake.Close())
	require.NoError(t, store.Close())

	store = openBlockStore(t, dir)
	defer func() { require.NoError(t, store.Close()) }()
	writeRoads(t, rng, store, 4, 10)
	require.NoError(t, store.PruneBefore(7))
	_, err = NewGigaDataLake(t.Context(), &config, store)
	require.ErrorIs(t, err, types.ErrPruned)
}
