package blockstore

import (
	"encoding/binary"
	"strconv"
	"testing"

	litttypes "github.com/sei-protocol/sei-chain/sei-db/db_engine/litt/types"

	"github.com/sei-protocol/sei-chain/sei-tendermint/autobahn/types"
	"github.com/sei-protocol/sei-chain/sei-tendermint/libs/utils"
	"github.com/sei-protocol/sei-chain/sei-tendermint/libs/utils/require"
)

func TestLaneBlockRoundTrip(t *testing.T) {
	rng := utils.TestRngFromSeed(1)
	for range 16 {
		blk := types.GenLaneBlock(rng)
		value := types.LaneBlockConv.Marshal(blk)
		decoded, err := types.LaneBlockConv.Unmarshal(value)
		require.NoError(t, err)
		// Header hash uniquely identifies a block; equal hash => same block.
		require.Equal(t, blk.Header().Hash(), decoded.Header().Hash())
		// Re-encoding the decoded block must reproduce the same bytes.
		require.Equal(t, value, types.LaneBlockConv.Marshal(decoded))
	}
}

func TestQCRoundTrip(t *testing.T) {
	rng := utils.TestRngFromSeed(2)
	for range 16 {
		qc := types.GenFullCommitQC(rng)
		value := types.FullCommitQCConv.Marshal(qc)
		decoded, err := types.FullCommitQCConv.Unmarshal(value)
		require.NoError(t, err)
		// Re-encoding the decoded QC must reproduce the same bytes.
		require.Equal(t, value, types.FullCommitQCConv.Marshal(decoded))
	}
}

func TestDecodeRejectsGarbage(t *testing.T) {
	// Invalid bytes must surface an error rather than a partial value.
	garbage := []byte{0xff, 0xff, 0xff, 0xff}
	_, blockErr := types.LaneBlockConv.Unmarshal(garbage)
	require.Error(t, blockErr)
	_, qcErr := types.FullCommitQCConv.Unmarshal(garbage)
	require.Error(t, qcErr)
}

func TestDecodeBlockRejectsInconsistentMetadata(t *testing.T) {
	for _, field := range []string{"index", "hash"} {
		t.Run(field, func(t *testing.T) {
			rng := utils.TestRngFromSeed(3)
			lane := types.GenLaneBlock(rng)
			qc := types.GenFullCommitQCAt(rng, 3, 1)
			qc = types.NewFullCommitQC(qc.QC(), []*types.LaneBlockHeader{lane.Header()})
			record := encodeBlock(types.NewRoadBlock(qc, []*types.LaneBlock{lane}))
			_, err := decodeBlock(record.Value)
			require.NoError(t, err)
			switch field {
			case "index":
				record.Value[7]++
			case "hash":
				record.Value[8] ^= 1
			}
			_, err = decodeBlock(record.Value)
			require.ErrorIs(t, err, types.ErrQCBlocksMismatch)
		})
	}
}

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

func TestBlockEncodingMatchesPersistedLayout(t *testing.T) {
	for _, count := range []int{0, 1, 3} {
		t.Run(strconv.Itoa(count), func(t *testing.T) {
			rng := utils.TestRng()
			lanes := make([]*types.LaneBlock, count)
			headers := make([]*types.LaneBlockHeader, count)
			for i := range lanes {
				lanes[i] = types.GenLaneBlock(rng)
				headers[i] = lanes[i].Header()
			}
			qc := types.GenFullCommitQCAt(rng, 7, count)
			qc = types.NewFullCommitQC(qc.QC(), headers)
			block := types.NewRoadBlock(qc, lanes)
			hash := block.Header().Hash()
			want := record{Key: (blockKey{Height: qc.Height()}).encode()}
			want.Value = binary.BigEndian.AppendUint64(want.Value, uint64(qc.Height()))
			want.Value = append(want.Value, hash[:]...)
			appendValue := func(value []byte, key ledgerKey) {
				want.Value = binary.BigEndian.AppendUint32(want.Value, uint32(len(value)))
				offset := uint32(len(want.Value))
				want.Value = append(want.Value, value...)
				want.Aliases = append(want.Aliases, &litttypes.SecondaryKey{Key: key.bytes(), Offset: offset, Length: uint32(len(value))})
			}
			appendValue(types.FullCommitQCConv.Marshal(qc), (qcKey{Height: qc.Height()}).encode())
			for i, lane := range lanes {
				appendValue(types.LaneBlockConv.Marshal(lane), (laneBlockKey{Height: qc.Height(), Offset: uint64(i)}).encode())
			}
			want.Aliases = append(want.Aliases, &litttypes.SecondaryKey{Key: (blockHashKey{Hash: hash}).encode().bytes(), Length: uint32(len(want.Value))})
			got := encodeBlock(block)
			require.Equal(t, want, got)
			decoded, err := decodeBlock(got.Value)
			require.NoError(t, err)
			require.Equal(t, block.Header().Hash(), decoded.Header().Hash())
			require.Equal(t, got, encodeBlock(decoded))
		})
	}
}
