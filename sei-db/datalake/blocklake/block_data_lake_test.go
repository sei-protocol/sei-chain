package blocklake

import (
	"bytes"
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

// openDataLakes opens the block and AppQC data lakes of store in the bucket config names, and closes them when the
// test finishes.
func openDataLakes(t *testing.T, config cdkdatalake.DataLakeConfig, store *blockstore.Store) (blocks, appQCs *BlockDataLake) {
	t.Helper()
	blocks, err := NewBlockDataLake(t.Context(), config, store)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, blocks.Close()) })
	appQCs, err = NewAppQCDataLake(t.Context(), config, store)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, appQCs.Close()) })
	return blocks, appQCs
}

// writeRoads writes the block, AppProposal and AppQC of roads [from, to) to store, then flushes it.
func writeRoads(t *testing.T, rng utils.Rng, store *blockstore.Store, from, to types.RoadHeight) {
	t.Helper()
	for road := from; road < to; road++ {
		require.NoError(t, writeRoad(rng, store, road))
	}
	require.NoError(t, store.Flush())
}

// writeRoad writes the block, AppProposal and AppQC of road to store.
func writeRoad(rng utils.Rng, store *blockstore.Store, road types.RoadHeight) error {
	laneBlock := types.GenLaneBlock(rng)
	qc := types.GenFullCommitQCAt(rng, road, 1)
	qc = types.NewFullCommitQC(qc.QC(), []*types.LaneBlockHeader{laneBlock.Header()})
	if err := store.WriteBlock(types.NewRoadBlock(qc, []*types.LaneBlock{laneBlock})); err != nil {
		return err
	}
	appProposal := types.GenAppProposalAt(rng, road)
	if err := store.WriteAppProposal(appProposal); err != nil {
		return err
	}
	return store.WriteAppQC(types.GenAppQCFor(rng, appProposal))
}

// requireRecords checks that blocks and appQCs hold exactly the block and AppQC records of roads [first, next), each
// as the bytes store holds.
func requireRecords(
	t *testing.T,
	blocks, appQCs *BlockDataLake,
	store *blockstore.Store,
	first, next types.RoadHeight,
) {
	t.Helper()
	for _, lake := range []*BlockDataLake{blocks, appQCs} {
		require.NoError(t, lake.Flush(t.Context()))
		firstKey, ok := lake.GetFirstKey()
		require.True(t, ok, lake.name)
		require.Equal(t, uint64(first), firstKey, lake.name)
		require.Equal(t, uint64(next), lake.GetDurableWatermark(), lake.name)
		for road := first; road < next; road++ {
			stored, err := lake.read(road)
			require.NoError(t, err)
			got, ok, err := lake.Get(t.Context(), uint64(road))
			require.NoError(t, err)
			require.True(t, ok, "%s road %d", lake.name, road)
			require.Equal(t, stored.OrPanic("stored record"), got, "%s road %d", lake.name, road)
		}
	}
	for road := first; road < next; road++ {
		gotBlock, _, err := blocks.Get(t.Context(), uint64(road))
		require.NoError(t, err)
		block, err := blockstore.DecodeBlock(gotBlock)
		require.NoError(t, err)
		require.Equal(t, road, block.QC().Height())
		gotAppQC, _, err := appQCs.Get(t.Context(), uint64(road))
		require.NoError(t, err)
		appQC, err := types.AppQCConv.Unmarshal(gotAppQC)
		require.NoError(t, err)
		require.Equal(t, road, appQC.Proposal().Height())
	}
}

func TestWritesEachRecordAsTheBlockStoreWritesIt(t *testing.T) {
	rng := utils.TestRng()
	store := blockstore.NewTestStore(t)
	blocks, appQCs := openDataLakes(t, cdkdatalake.DefaultTestDataLakeConfig(t.TempDir()), store)
	store.SetDataLakes(blocks, appQCs)

	writeRoads(t, rng, store, 1, 8)
	requireRecords(t, blocks, appQCs, store, 1, 8)
}

func TestWritesTheRecordsWrittenBeforeItOpened(t *testing.T) {
	rng := utils.TestRng()
	store := blockstore.NewTestStore(t)
	writeRoads(t, rng, store, 1, 4)

	blocks, appQCs := openDataLakes(t, cdkdatalake.DefaultTestDataLakeConfig(t.TempDir()), store)
	store.SetDataLakes(blocks, appQCs)
	writeRoads(t, rng, store, 4, 8)
	requireRecords(t, blocks, appQCs, store, 1, 8)
}

func TestStartsAtTheLowestRetainedRoad(t *testing.T) {
	rng := utils.TestRng()
	store := blockstore.NewTestStore(t)
	writeRoads(t, rng, store, 1, 8)
	require.NoError(t, store.PruneBefore(5))

	blocks, appQCs := openDataLakes(t, cdkdatalake.DefaultTestDataLakeConfig(t.TempDir()), store)
	store.SetDataLakes(blocks, appQCs)
	writeRoads(t, rng, store, 8, 9)
	requireRecords(t, blocks, appQCs, store, 5, 9)
}

func TestResumesAfterARestart(t *testing.T) {
	rng := utils.TestRng()
	dir := t.TempDir()
	config := cdkdatalake.DefaultTestDataLakeConfig(t.TempDir())
	store := openBlockStore(t, dir)
	blocks, appQCs := openDataLakes(t, config, store)
	store.SetDataLakes(blocks, appQCs)
	writeRoads(t, rng, store, 1, 4)
	require.NoError(t, blocks.Close())
	require.NoError(t, appQCs.Close())
	require.NoError(t, store.Close())

	store = openBlockStore(t, dir)
	defer func() { require.NoError(t, store.Close()) }()
	writeRoads(t, rng, store, 4, 8)
	blocks, appQCs = openDataLakes(t, config, store)
	store.SetDataLakes(blocks, appQCs)
	writeRoads(t, rng, store, 8, 9)
	requireRecords(t, blocks, appQCs, store, 1, 9)
}

func TestAWriteFailsAtARoadPrunedBeforeItWasWritten(t *testing.T) {
	rng := utils.TestRng()
	dir := t.TempDir()
	config := cdkdatalake.DefaultTestDataLakeConfig(t.TempDir())
	store := openBlockStore(t, dir)
	blocks, appQCs := openDataLakes(t, config, store)
	store.SetDataLakes(blocks, appQCs)
	writeRoads(t, rng, store, 1, 4)
	require.NoError(t, blocks.Close())
	require.NoError(t, appQCs.Close())
	require.NoError(t, store.Close())

	store = openBlockStore(t, dir)
	defer func() { require.NoError(t, store.Close()) }()
	writeRoads(t, rng, store, 4, 10)
	require.NoError(t, store.PruneBefore(7))
	blocks, appQCs = openDataLakes(t, config, store)
	store.SetDataLakes(blocks, appQCs)
	require.ErrorIs(t, writeRoad(rng, store, 10), types.ErrPruned)
	require.NoError(t, blocks.Flush(t.Context()))
	require.Equal(t, uint64(4), blocks.GetDurableWatermark())
}

func TestIgnoresARoadItAlreadyHolds(t *testing.T) {
	rng := utils.TestRng()
	store := blockstore.NewTestStore(t)
	writeRoads(t, rng, store, 1, 6)
	blocks, _ := openDataLakes(t, cdkdatalake.DefaultTestDataLakeConfig(t.TempDir()), store)
	stored := func(road types.RoadHeight) []byte {
		return utils.OrPanic1(store.ReadBlockRecord(road)).OrPanic("stored block")
	}

	require.NoError(t, blocks.Put(t.Context(), 5, stored(5)))
	require.NoError(t, blocks.Put(t.Context(), 2, []byte("another")))
	require.NoError(t, blocks.Flush(t.Context()))
	got, ok, err := blocks.Get(t.Context(), 2)
	require.NoError(t, err)
	require.True(t, ok)
	require.Equal(t, stored(2), got)
	require.Equal(t, uint64(6), blocks.GetDurableWatermark())
}

// bytesStream is a DataLakeStream over a byte slice that records whether it was closed.
type bytesStream struct {
	*bytes.Reader
	data   []byte
	closed bool
}

func newBytesStream(data []byte) *bytesStream {
	return &bytesStream{Reader: bytes.NewReader(data), data: data}
}

func (s *bytesStream) Reset() error {
	s.Reader.Reset(s.data)
	return nil
}

func (s *bytesStream) Close() error {
	s.closed = true
	return nil
}

func TestPutStreamWritesAsPutDoes(t *testing.T) {
	rng := utils.TestRng()
	store := blockstore.NewTestStore(t)
	writeRoads(t, rng, store, 1, 6)
	blocks, _ := openDataLakes(t, cdkdatalake.DefaultTestDataLakeConfig(t.TempDir()), store)
	latest := utils.OrPanic1(store.ReadBlockRecord(5)).OrPanic("stored block")

	require.NoError(t, blocks.PutStream(t.Context(), 5, newBytesStream(latest)))
	held := newBytesStream([]byte("another"))
	require.NoError(t, blocks.PutStream(t.Context(), 3, held))
	require.True(t, held.closed, "a stream of a held road is closed without being written")
	require.NoError(t, blocks.Flush(t.Context()))
	got, ok, err := blocks.Get(t.Context(), 5)
	require.NoError(t, err)
	require.True(t, ok)
	require.Equal(t, latest, got)
	require.Equal(t, uint64(6), blocks.GetDurableWatermark())
}
