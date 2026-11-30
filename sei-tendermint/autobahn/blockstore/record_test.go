package blockstore

import (
	"testing"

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

// sunkRecord is a record a RecordSink received.
type sunkRecord struct {
	road   types.RoadHeight
	record []byte
}

// recordingSink is a RecordSink that keeps the records it receives.
type recordingSink struct {
	blocks []sunkRecord
	appQCs []sunkRecord
}

func (s *recordingSink) BlockWritten(road types.RoadHeight, record []byte) {
	s.blocks = append(s.blocks, sunkRecord{road: road, record: record})
}

func (s *recordingSink) AppQCWritten(road types.RoadHeight, record []byte) {
	s.appQCs = append(s.appQCs, sunkRecord{road: road, record: record})
}

// storedRecords returns the records read returns for the first road of each batch.
func storedRecords(
	batches []batch,
	read func(types.RoadHeight) (utils.Option[[]byte], error),
) []sunkRecord {
	records := make([]sunkRecord, 0, len(batches))
	for _, b := range batches {
		records = append(records, sunkRecord{road: b.first, record: utils.OrPanic1(read(b.first)).OrPanic("stored record")})
	}
	return records
}

func TestRecordSinkReceivesEachRecordWrittenAfterItIsSet(t *testing.T) {
	rng := utils.TestRng()
	store := newTestStore(t)
	committee, keys := buildCommittee()
	batches := generateBatches(committee, keys)
	writeBatch(t, store, batches[0])

	sink := &recordingSink{}
	store.SetRecordSink(sink)
	for _, b := range batches[1:] {
		writeBatch(t, store, b)
	}
	writeAppData(t, store, rng, keys, batches)

	require.Equal(t, storedRecords(batches[1:], store.ReadBlockRecord), sink.blocks)
	require.Equal(t, storedRecords(batches, store.ReadAppQCRecord), sink.appQCs)
}
