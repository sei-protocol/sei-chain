package blocklake

import (
	"testing"
	"testing/synctest"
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
		return lake.blocks.lake.GetDurableWatermark() >= uint64(next) &&
			lake.appQCs.lake.GetDurableWatermark() >= uint64(next)
	}, time.Minute, time.Millisecond)
}

// requireRecords checks that lake holds exactly the blocks and AppQCs of roads [first, next), each as the bytes store
// holds.
func requireRecords(t *testing.T, lake *BlockDataLake, store *blockstore.Store, first, next types.RoadHeight) {
	t.Helper()
	for name, stored := range map[string]datalaketypes.DataLake{
		blocksStoreName: lake.blocks.lake,
		appQCsStoreName: lake.appQCs.lake,
	} {
		firstKey, ok := stored.GetFirstKey()
		require.True(t, ok, name)
		require.Equal(t, uint64(first), firstKey, name)
		require.Equal(t, uint64(next), stored.GetDurableWatermark(), name)
	}
	for road := first; road < next; road++ {
		blockRecord, err := store.ReadBlockRecord(road)
		require.NoError(t, err)
		gotBlock, ok, err := lake.blocks.lake.Get(t.Context(), uint64(road))
		require.NoError(t, err)
		require.True(t, ok, "block %d", road)
		require.Equal(t, blockRecord.OrPanic("stored block"), gotBlock, "block %d", road)
		decodedBlock, err := blockstore.DecodeBlock(gotBlock)
		require.NoError(t, err)
		require.Equal(t, road, decodedBlock.QC().Height())

		appQCRecord, err := store.ReadAppQCRecord(road)
		require.NoError(t, err)
		gotAppQC, ok, err := lake.appQCs.lake.Get(t.Context(), uint64(road))
		require.NoError(t, err)
		require.True(t, ok, "AppQC %d", road)
		require.Equal(t, appQCRecord.OrPanic("stored AppQC"), gotAppQC, "AppQC %d", road)
		decodedAppQC, err := types.AppQCConv.Unmarshal(gotAppQC)
		require.NoError(t, err)
		require.Equal(t, road, decodedAppQC.Proposal().Height())
	}
}

func TestWritesEachRecordAsTheBlockStoreWritesIt(t *testing.T) {
	rng := utils.TestRng()
	store := blockstore.NewTestStore(t)
	lake, err := New(t.Context(), cdkdatalake.DefaultTestDataLakeConfig(t.TempDir()), store)
	require.NoError(t, err)
	defer func() { require.NoError(t, lake.Close()) }()

	writeRoads(t, rng, store, 1, 8)
	waitForRecords(t, lake, 8)
	requireRecords(t, lake, store, 1, 8)
}

func TestWritesTheRecordsWrittenBeforeItStarted(t *testing.T) {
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

func TestStartsAtTheLowestRetainedRoad(t *testing.T) {
	rng := utils.TestRng()
	store := blockstore.NewTestStore(t)
	writeRoads(t, rng, store, 1, 8)
	require.NoError(t, store.PruneBefore(5))

	lake, err := New(t.Context(), cdkdatalake.DefaultTestDataLakeConfig(t.TempDir()), store)
	require.NoError(t, err)
	defer func() { require.NoError(t, lake.Close()) }()
	writeRoads(t, rng, store, 8, 9)

	waitForRecords(t, lake, 9)
	requireRecords(t, lake, store, 5, 9)
}

func TestResumesAfterTheHighestWrittenRoad(t *testing.T) {
	rng := utils.TestRng()
	store := blockstore.NewTestStore(t)
	config := cdkdatalake.DefaultTestDataLakeConfig(t.TempDir())
	lake, err := New(t.Context(), config, store)
	require.NoError(t, err)
	writeRoads(t, rng, store, 1, 4)
	waitForRecords(t, lake, 4)
	require.NoError(t, lake.Close())

	writeRoads(t, rng, store, 4, 8)
	lake, err = New(t.Context(), config, store)
	require.NoError(t, err)
	defer func() { require.NoError(t, lake.Close()) }()
	writeRoads(t, rng, store, 8, 9)

	waitForRecords(t, lake, 9)
	requireRecords(t, lake, store, 1, 9)
}

func TestWritingStopsAtARoadPrunedBeforeItWasWritten(t *testing.T) {
	rng := utils.TestRng()
	store := blockstore.NewTestStore(t)
	config := cdkdatalake.DefaultTestDataLakeConfig(t.TempDir())
	lake, err := New(t.Context(), config, store)
	require.NoError(t, err)
	writeRoads(t, rng, store, 1, 4)
	waitForRecords(t, lake, 4)
	require.NoError(t, lake.Close())

	writeRoads(t, rng, store, 4, 10)
	require.NoError(t, store.PruneBefore(7))
	blocks, err := cdkdatalake.NewCDKDataLake(t.Context(), blocksStoreName, false, config)
	require.NoError(t, err)
	defer func() { require.NoError(t, blocks.Close()) }()
	stream := newStream("block", blocks, store, store.ReadBlockRecord)
	latest := record{road: 9, bytes: utils.OrPanic1(store.ReadBlockRecord(9)).OrPanic("stored block")}
	_, err = stream.write(t.Context(), 4, latest)
	require.ErrorIs(t, err, types.ErrPruned)
	require.Equal(t, uint64(4), blocks.GetDurableWatermark())
}

func TestReceiveWaitsWhileTheQueueIsFull(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		stream := newStream("block", nil, nil, nil)
		for road := range types.RoadHeight(queueSize) {
			stream.receive(road, nil)
		}
		received := make(chan struct{})
		go func() {
			stream.receive(queueSize, nil)
			close(received)
		}()
		synctest.Wait()
		select {
		case <-received:
			t.Fatal("receive returned while the queue was full")
		default:
		}

		<-stream.queue
		synctest.Wait()
		select {
		case <-received:
		default:
			t.Fatal("receive still waits after the queue has room")
		}
	})
}

func TestReceiveReturnsOnceTheStreamHasStopped(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		stream := newStream("block", nil, nil, nil)
		for road := range types.RoadHeight(queueSize) {
			stream.receive(road, nil)
		}
		close(stream.stopped)
		stream.receive(queueSize, nil)
		require.Len(t, stream.queue, queueSize)
	})
}
