package blockstore

import (
	"testing"
	"time"

	"github.com/sei-protocol/sei-chain/sei-db/common/threading"

	"github.com/sei-protocol/sei-chain/sei-db/datalake/blocklake"
	"github.com/sei-protocol/sei-chain/sei-db/db_engine/seqlake"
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
		require.NoError(t, store.WriteAppQC(t.Context(), appQC))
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

// requireLakeRecords checks that the data lake store named name, in the bucket config names, holds the record read
// returns for the first road of each batch.
func requireLakeRecords(
	t *testing.T,
	config seqlake.DataLakeConfig,
	name string,
	batches []batch,
	read func(types.RoadHeight) (utils.Option[[]byte], error),
) {
	t.Helper()
	lake, found, err := seqlake.OpenDataLakeReader(t.Context(), name, config, utils.None[threading.Pool]())
	require.NoError(t, err)
	require.True(t, found)
	defer func() { require.NoError(t, lake.Close()) }()
	firstKey, ok := lake.GetFirstKey()
	require.True(t, ok)
	require.Equal(t, uint64(batches[0].first), firstKey)
	for _, b := range batches {
		got, ok, err := lake.Get(t.Context(), uint64(b.first))
		require.NoError(t, err)
		require.True(t, ok)
		require.Equal(t, utils.OrPanic1(read(b.first)).OrPanic("stored record"), got)
	}
}

func TestWritesEachRecordToTheBlockDataLakeOnceSet(t *testing.T) {
	rng := utils.TestRng()
	store := newTestStore(t)
	committee, keys := buildCommittee()
	batches := generateBatches(committee, keys)
	writeBatch(t, store, batches[0])

	config := seqlake.DefaultTestDataLakeConfig(t.TempDir())
	lake, err := blocklake.NewBlockDataLake(t.Context(), config, config, utils.None[threading.Pool]())
	require.NoError(t, err)
	store.SetBlockDataLake(lake)
	for _, b := range batches[1:] {
		writeBatch(t, store, b)
	}
	writeAppData(t, store, rng, keys, batches)
	next := batches[len(batches)-1].next
	require.Eventually(t, func() bool { return lake.DurableWatermark() == next }, 5*time.Second, 5*time.Millisecond)
	require.Equal(t, utils.Some(next), lake.NextBlock())
	require.Equal(t, utils.Some(next), lake.NextAppQC())
	require.NoError(t, lake.Close())

	requireLakeRecords(t, config, "blocks", batches[1:], store.ReadBlockRecord)
	requireLakeRecords(t, config, "app_qcs", batches, store.ReadAppQCRecord)
}

func TestAWriteFailsWhenTheBlockDataLakeFailsIt(t *testing.T) {
	store := newTestStore(t)
	committee, keys := buildCommittee()
	batches := generateBatches(committee, keys)
	config := seqlake.DefaultTestDataLakeConfig(t.TempDir())
	lake, err := blocklake.NewBlockDataLake(t.Context(), config, config, utils.None[threading.Pool]())
	require.NoError(t, err)
	require.NoError(t, lake.Close())
	store.SetBlockDataLake(lake)

	require.Error(t, store.WriteBlock(t.Context(), types.NewRoadBlock(batches[0].qc, batches[0].blocks)))
	stored, err := store.ReadBlockRecord(batches[0].first)
	require.NoError(t, err)
	require.True(t, stored.IsPresent(), "the record is in the store")
}

func TestPruningKeepsRecordsTheBlockDataLakeHasNotMadeDurable(t *testing.T) {
	rng := utils.TestRng()
	store := newTestStore(t)
	committee, keys := buildCommittee()
	batches := generateBatches(committee, keys)
	for _, b := range batches[:3] {
		writeBatch(t, store, b)
	}
	writeAppData(t, store, rng, keys, batches[:3])
	config := seqlake.DefaultTestDataLakeConfig(t.TempDir())
	lake, err := blocklake.NewBlockDataLake(t.Context(), config, config, utils.None[threading.Pool]())
	require.NoError(t, err)
	defer func() { require.NoError(t, lake.Close()) }()
	store.SetBlockDataLake(lake)

	require.NoError(t, store.PruneBefore(batches[2].first))
	require.Equal(t, batches[0].first, store.First(), "the data lake holds none of the records yet")

	writeBatch(t, store, batches[3])
	writeAppData(t, store, rng, keys, batches[3:])
	next := batches[3].next
	require.Eventually(t, func() bool { return lake.DurableWatermark() == next }, 5*time.Second, 5*time.Millisecond)
	require.NoError(t, store.PruneBefore(batches[3].first))
	require.Equal(t, batches[3].first, store.First())
}
