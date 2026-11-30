package blockstore

import (
	"testing"

	datalaketypes "github.com/sei-protocol/sei-chain/sei-db/datalake/types"
	"github.com/sei-protocol/sei-chain/sei-db/db_engine/cdkdatalake"
	"github.com/sei-protocol/sei-chain/sei-tendermint/autobahn/types"
	"github.com/sei-protocol/sei-chain/sei-tendermint/libs/utils"
	"github.com/sei-protocol/sei-chain/sei-tendermint/libs/utils/require"
)

func TestReadRecordsReturnTheStoredBytes(t *testing.T) {
	rng := utils.TestRng()
	store := newTestStore(t)
	committee, keys := buildCommittee()
	batches := generateBatches(committee, keys)
	for _, b := range batches {
		writeBatch(t, store, b)
	}
	appQCs := []*types.AppQC{appQCForBatch(rng, keys, batches[0]), appQCForBatch(rng, keys, batches[1])}
	for _, appQC := range appQCs {
		require.NoError(t, store.WriteAppProposal(appQC.Proposal()))
		require.NoError(t, store.WriteAppQC(appQC))
	}
	appQC := appQCs[0]
	road := batches[0].first

	blockRecord, err := store.ReadBlockRecord(road)
	require.NoError(t, err)
	block := types.NewRoadBlock(batches[0].qc, batches[0].blocks)
	require.Equal(t, encodeBlock(block).Value, blockRecord.OrPanic("stored block"))
	decoded, err := DecodeBlock(blockRecord.OrPanic("stored block"))
	require.NoError(t, err)
	require.Equal(t, block.Header().Hash(), decoded.Header().Hash())

	appQCRecord, err := store.ReadAppQCRecord(road)
	require.NoError(t, err)
	require.Equal(t, types.AppQCConv.Marshal(appQC), appQCRecord.OrPanic("stored AppQC"))

	absent, err := store.ReadAppQCRecord(batches[2].first)
	require.NoError(t, err)
	require.False(t, absent.IsPresent())

	require.NoError(t, store.PruneBefore(batches[1].first))
	_, err = store.ReadBlockRecord(road)
	require.ErrorIs(t, err, types.ErrPruned)
	_, err = store.ReadAppQCRecord(road)
	require.ErrorIs(t, err, types.ErrPruned)
}

// openTestDataLakes opens a data lake for the block records and one for the AppQC records, in a fresh bucket, and
// closes them when the test finishes.
func openTestDataLakes(t *testing.T) (blocks, appQCs datalaketypes.DataLake) {
	t.Helper()
	config := cdkdatalake.DefaultTestDataLakeConfig(t.TempDir())
	blocks = utils.OrPanic1(cdkdatalake.NewCDKDataLake(t.Context(), "blocks", false, config))
	t.Cleanup(func() { utils.OrPanic(blocks.Close()) })
	appQCs = utils.OrPanic1(cdkdatalake.NewCDKDataLake(t.Context(), "app_qcs", false, config))
	t.Cleanup(func() { utils.OrPanic(appQCs.Close()) })
	return blocks, appQCs
}

// requireLakeRecords checks that lake holds, for the first road of each batch, the record read returns for it.
func requireLakeRecords(
	t *testing.T,
	lake datalaketypes.DataLake,
	batches []batch,
	read func(types.RoadHeight) (utils.Option[[]byte], error),
) {
	t.Helper()
	require.NoError(t, lake.Flush(t.Context()))
	for _, b := range batches {
		got, ok, err := lake.Get(t.Context(), uint64(b.first))
		require.NoError(t, err)
		require.True(t, ok)
		require.Equal(t, utils.OrPanic1(read(b.first)).OrPanic("stored record"), got)
	}
}

func TestWritesEachRecordToItsDataLakeOnceSet(t *testing.T) {
	rng := utils.TestRng()
	store := newTestStore(t)
	committee, keys := buildCommittee()
	batches := generateBatches(committee, keys)
	writeBatch(t, store, batches[0])

	blocks, appQCs := openTestDataLakes(t)
	store.SetDataLakes(blocks, appQCs)
	for _, b := range batches[1:] {
		writeBatch(t, store, b)
	}
	writeAppData(t, store, rng, keys, batches)

	requireLakeRecords(t, blocks, batches[1:], store.ReadBlockRecord)
	requireLakeRecords(t, appQCs, batches, store.ReadAppQCRecord)
	_, ok, err := blocks.Get(t.Context(), uint64(batches[0].first))
	require.NoError(t, err)
	require.False(t, ok, "a block written before the data lakes were set")
}

func TestAWriteFailsWhenItsDataLakeFailsIt(t *testing.T) {
	store := newTestStore(t)
	committee, keys := buildCommittee()
	batches := generateBatches(committee, keys)
	blocks, appQCs := openTestDataLakes(t)
	require.NoError(t, blocks.Close())
	store.SetDataLakes(blocks, appQCs)

	require.Error(t, store.WriteBlock(types.NewRoadBlock(batches[0].qc, batches[0].blocks)))
	stored, err := store.ReadBlockRecord(batches[0].first)
	require.NoError(t, err)
	require.True(t, stored.IsPresent(), "the record is in the store")
}
