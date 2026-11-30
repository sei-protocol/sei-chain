package blocklake

import (
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	datalaketypes "github.com/sei-protocol/sei-chain/sei-db/datalake/types"
	"github.com/sei-protocol/sei-chain/sei-db/db_engine/cdkdatalake"
	"github.com/sei-protocol/sei-chain/sei-tendermint/autobahn/blockstore"
	"github.com/sei-protocol/sei-chain/sei-tendermint/autobahn/types"
	"github.com/sei-protocol/sei-chain/sei-tendermint/libs/utils"
)

// writeRoads writes the block, AppProposal and AppQC of roads [from, to) to store, then flushes it.
func writeRoads(t *testing.T, rng utils.Rng, store *blockstore.Store, from, to types.RoadHeight) {
	t.Helper()
	for road := from; road < to; road++ {
		laneBlock := types.GenLaneBlock(rng)
		qc := types.GenFullCommitQCAt(rng, road, 1)
		qc = types.NewFullCommitQC(qc.QC(), []*types.LaneBlockHeader{laneBlock.Header()})
		require.NoError(t, store.WriteBlock(types.NewRoadBlock(qc, []*types.LaneBlock{laneBlock})))
		appProposal := types.GenAppProposalAt(rng, road)
		require.NoError(t, store.WriteAppProposal(appProposal))
		require.NoError(t, store.WriteAppQC(types.GenAppQCFor(rng, appProposal)))
	}
	require.NoError(t, store.Flush())
}

// waitForRecords waits until lake has made every block and AppQC below next durable.
func waitForRecords(t *testing.T, lake *BlockDataLake, next types.RoadHeight) {
	t.Helper()
	require.Eventually(t, func() bool {
		return lake.blocks.GetDurableWatermark() >= uint64(next) && lake.appQCs.GetDurableWatermark() >= uint64(next)
	}, time.Minute, time.Millisecond)
}

// requireRecords checks that lake holds exactly the blocks and AppQCs of roads [first, next), each as store encodes it.
func requireRecords(t *testing.T, lake *BlockDataLake, store *blockstore.Store, first, next types.RoadHeight) {
	t.Helper()
	for name, stored := range map[string]datalaketypes.DataLake{blocksStoreName: lake.blocks, appQCsStoreName: lake.appQCs} {
		firstKey, ok := stored.GetFirstKey()
		require.True(t, ok, name)
		require.Equal(t, uint64(first), firstKey, name)
		require.Equal(t, uint64(next), stored.GetDurableWatermark(), name)
	}
	for road := first; road < next; road++ {
		block, err := store.ReadBlock(road)
		require.NoError(t, err)
		gotBlock, ok, err := lake.blocks.Get(t.Context(), uint64(road))
		require.NoError(t, err)
		require.True(t, ok, "block %d", road)
		require.Equal(t, blockstore.EncodeBlock(block.OrPanic("stored block")), gotBlock, "block %d", road)
		decodedBlock, err := blockstore.DecodeBlock(gotBlock)
		require.NoError(t, err)
		require.Equal(t, road, decodedBlock.QC().Height())

		appQC, err := store.ReadAppQC(road)
		require.NoError(t, err)
		gotAppQC, ok, err := lake.appQCs.Get(t.Context(), uint64(road))
		require.NoError(t, err)
		require.True(t, ok, "AppQC %d", road)
		require.Equal(t, types.AppQCConv.Marshal(appQC.OrPanic("stored AppQC")), gotAppQC, "AppQC %d", road)
		decodedAppQC, err := types.AppQCConv.Unmarshal(gotAppQC)
		require.NoError(t, err)
		require.Equal(t, road, decodedAppQC.Proposal().Height())
	}
}

func TestWritesEveryBlockAndAppQC(t *testing.T) {
	rng := utils.TestRng()
	store := blockstore.NewTestStore(t)
	writeRoads(t, rng, store, 1, 4)

	lake, err := New(t.Context(), cdkdatalake.DefaultTestDataLakeConfig(t.TempDir()), store)
	require.NoError(t, err)
	defer func() { require.NoError(t, lake.Close()) }()
	writeRoads(t, rng, store, 4, 8)

	waitForRecords(t, lake, 8)
	requireRecords(t, lake, store, 1, 8)
}

func TestWaitsForAnEmptyBlockStore(t *testing.T) {
	rng := utils.TestRng()
	store := blockstore.NewTestStore(t)
	lake, err := New(t.Context(), cdkdatalake.DefaultTestDataLakeConfig(t.TempDir()), store)
	require.NoError(t, err)
	defer func() { require.NoError(t, lake.Close()) }()

	writeRoads(t, rng, store, 5, 9)
	waitForRecords(t, lake, 9)
	requireRecords(t, lake, store, 5, 9)
}

func TestStartsAtTheLowestRetainedRoad(t *testing.T) {
	rng := utils.TestRng()
	store := blockstore.NewTestStore(t)
	writeRoads(t, rng, store, 1, 8)
	require.NoError(t, store.PruneBefore(5))

	lake, err := New(t.Context(), cdkdatalake.DefaultTestDataLakeConfig(t.TempDir()), store)
	require.NoError(t, err)
	defer func() { require.NoError(t, lake.Close()) }()

	waitForRecords(t, lake, 8)
	requireRecords(t, lake, store, 5, 8)
}

func TestResumesAfterTheHighestWrittenRoad(t *testing.T) {
	rng := utils.TestRng()
	store := blockstore.NewTestStore(t)
	config := cdkdatalake.DefaultTestDataLakeConfig(t.TempDir())
	writeRoads(t, rng, store, 1, 4)
	lake, err := New(t.Context(), config, store)
	require.NoError(t, err)
	waitForRecords(t, lake, 4)
	require.NoError(t, lake.Close())

	writeRoads(t, rng, store, 4, 8)
	lake, err = New(t.Context(), config, store)
	require.NoError(t, err)
	defer func() { require.NoError(t, lake.Close()) }()

	waitForRecords(t, lake, 8)
	requireRecords(t, lake, store, 1, 8)
}

func TestWritingStopsAtABlockPrunedBeforeItWasWritten(t *testing.T) {
	rng := utils.TestRng()
	store := blockstore.NewTestStore(t)
	config := cdkdatalake.DefaultTestDataLakeConfig(t.TempDir())
	writeRoads(t, rng, store, 1, 4)
	lake, err := New(t.Context(), config, store)
	require.NoError(t, err)
	waitForRecords(t, lake, 4)
	require.NoError(t, lake.Close())

	writeRoads(t, rng, store, 4, 10)
	require.NoError(t, store.PruneBefore(7))
	blocks, err := cdkdatalake.NewCDKDataLake(t.Context(), blocksStoreName, false, config)
	require.NoError(t, err)
	appQCs, err := cdkdatalake.NewCDKDataLake(t.Context(), appQCsStoreName, false, config)
	require.NoError(t, err)
	stopped := &BlockDataLake{store: store, blocks: blocks, appQCs: appQCs}
	require.ErrorIs(t, stopped.writeRecords(t.Context()), types.ErrPruned)
	require.Equal(t, uint64(4), blocks.GetDurableWatermark())
	require.NoError(t, blocks.Close())
	require.NoError(t, appQCs.Close())
}
