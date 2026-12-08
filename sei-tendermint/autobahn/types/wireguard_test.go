package types

import (
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/sei-protocol/sei-chain/sei-tendermint/internal/autobahn/pb"
	"github.com/sei-protocol/sei-chain/sei-tendermint/internal/protoutils"
	"github.com/sei-protocol/sei-chain/sei-tendermint/libs/utils"
)

func maxValidatorCommittee(t *testing.T) (*Committee, []SecretKey) {
	t.Helper()
	rng := utils.TestRng()
	committee, keys := GenCommittee(rng, MaxValidators)
	require.Len(t, keys, MaxValidators)
	return committee, keys
}

func secretKeyFor(keys []SecretKey, want PublicKey) SecretKey {
	for _, key := range keys {
		if key.Public() == want {
			return key
		}
	}
	panic("missing key")
}

func TestPayloadWireguardAcceptsSingleMaxSizedTx(t *testing.T) {
	payload, err := PayloadBuilder{
		CreatedAt:         time.Unix(1, 2),
		TotalGasWanted:    1,
		TotalGasEstimated: 1,
		Txs:               [][]byte{make([]byte, int(MaxTxsBytesPerLaneBlock))},
	}.Build()
	require.NoError(t, err)

	raw := protoutils.Marshal(PayloadConv.Encode(payload))
	decoded, err := protoutils.Unmarshal[*pb.Payload](raw)
	require.NoError(t, err)
	require.Len(t, decoded.Txs, 1)
	require.Len(t, decoded.Txs[0], int(MaxTxsBytesPerLaneBlock))
}

func TestPayloadWireguardAcceptsMaxCountRegularTxs(t *testing.T) {
	regularTxSize := int(MaxTxsBytesPerLaneBlock / MaxTxsPerLaneBlock)
	txs := make([][]byte, int(MaxTxsPerLaneBlock))
	for i := range txs {
		txs[i] = make([]byte, regularTxSize)
	}
	payload, err := PayloadBuilder{
		CreatedAt:         time.Unix(1, 2),
		TotalGasWanted:    1,
		TotalGasEstimated: 1,
		Txs:               txs,
	}.Build()
	require.NoError(t, err)

	raw := protoutils.Marshal(PayloadConv.Encode(payload))
	decoded, err := protoutils.Unmarshal[*pb.Payload](raw)
	require.NoError(t, err)
	require.Len(t, decoded.Txs, int(MaxTxsPerLaneBlock))
	for _, tx := range decoded.Txs {
		require.Len(t, tx, regularTxSize)
	}
}

func TestPayloadWireguardRejectsTooManyTxs(t *testing.T) {
	txs := make([][]byte, int(MaxTxsPerLaneBlock)+1)
	raw := protoutils.Marshal(&pb.Payload{
		CreatedAt:         TimeConv.Encode(time.Unix(1, 2)),
		TotalGasWanted:    new(uint64(1)),
		TotalGasEstimated: new(uint64(1)),
		Txs:               txs,
	})
	_, err := protoutils.Unmarshal[*pb.Payload](raw)
	require.Error(t, err)
}

func TestLaneQCWireguardAcceptsMaxValidators(t *testing.T) {
	committee, keys := maxValidatorCommittee(t)
	rng := utils.TestRng()
	lane := committee.Lane(committee.Leader(View{})).OrPanic("missing lane")
	vote := NewLaneVote(0, NewLaneBlock(TestChainID, lane, 0, GenLaneBlockHeaderHash(rng), GenPayload(rng)).Header())
	votes := make([]*Signed[*LaneVote], len(keys))
	for i, key := range keys {
		votes[i] = key.Sign(vote)
	}
	qc := NewLaneQC(votes)

	raw := protoutils.Marshal(LaneQCConv.Encode(qc))
	decoded, err := protoutils.Unmarshal[*pb.LaneQC](raw)
	require.NoError(t, err)
	require.Len(t, decoded.Sigs, MaxValidators)
}

func TestPrepareQCWireguardAcceptsMaxValidators(t *testing.T) {
	_, keys := maxValidatorCommittee(t)
	rng := utils.TestRng()
	voteProposal := GenProposalAt(rng, View{})
	vote := NewPrepareVote(voteProposal)
	votes := make([]*Signed[*PrepareVote], len(keys))
	for i, key := range keys {
		votes[i] = key.Sign(vote)
	}
	qc := NewPrepareQC(votes)

	raw := protoutils.Marshal(PrepareQCConv.Encode(qc))
	decoded, err := protoutils.Unmarshal[*pb.PrepareQC](raw)
	require.NoError(t, err)
	require.Len(t, decoded.Sigs, MaxValidators)
}

func TestCommitQCWireguardAcceptsMaxValidators(t *testing.T) {
	_, keys := maxValidatorCommittee(t)
	rng := utils.TestRng()
	voteProposal := GenProposalAt(rng, View{})
	vote := NewCommitVote(BuildPrepareQC(keys, voteProposal))
	votes := make([]*Signed[*CommitVote], len(keys))
	for i, key := range keys {
		votes[i] = key.Sign(vote)
	}
	qc := NewCommitQC(votes)

	raw := protoutils.Marshal(CommitQCConv.Encode(qc))
	decoded, err := protoutils.Unmarshal[*pb.CommitQC](raw)
	require.NoError(t, err)
	require.Len(t, decoded.Sigs, MaxValidators)
}

func TestFullCommitQCWireguardAcceptsMaxValidatorsAndHeaders(t *testing.T) {
	committee, keys := maxValidatorCommittee(t)
	rng := utils.TestRng()
	laneRanges := make([]*LaneRange, 0, MaxValidators)
	headers := make([]*LaneBlockHeader, 0, MaxValidators*MaxLaneRangeInProposal)
	for lane := range committee.Lanes().All() {
		parentHash := GenLaneBlockHeaderHash(rng)
		var lastHeader *LaneBlockHeader
		for height := range LaneHeight(MaxLaneRangeInProposal) {
			lastHeader = NewLaneBlock(TestChainID, lane, height, parentHash, GenPayload(rng)).Header()
			headers = append(headers, lastHeader)
			parentHash = lastHeader.Hash()
		}
		laneRanges = append(laneRanges, NewLaneRange(lane, 0, utils.Some(lastHeader)))
	}
	proposal := &Proposal{header: newRoadBlockHeader(TestChainID, 0, 0, utils.Some(GenRoadBlockHeaderHash(rng)), time.Unix(1, 2), laneRanges)}
	vote := NewCommitVote(BuildPrepareQC(keys, proposal))
	votes := make([]*Signed[*CommitVote], len(keys))
	for i, key := range keys {
		votes[i] = key.Sign(vote)
	}
	qc := NewFullCommitQC(NewCommitQC(votes), headers)

	raw := protoutils.Marshal(FullCommitQCConv.Encode(qc))
	_, err := protoutils.Unmarshal[*pb.FullCommitQC](raw)
	require.NoError(t, err)
}

func TestAppQCWireguardAcceptsMaxValidators(t *testing.T) {
	_, keys := maxValidatorCommittee(t)
	rng := utils.TestRng()
	vote := NewAppVote(GenAppProposal(rng))
	votes := make([]*Signed[*AppVote], len(keys))
	for i, key := range keys {
		votes[i] = key.Sign(vote)
	}
	qc := NewAppQC(votes)

	raw := protoutils.Marshal(AppQCConv.Encode(qc))
	decoded, err := protoutils.Unmarshal[*pb.AppQC](raw)
	require.NoError(t, err)
	require.Len(t, decoded.Sigs, MaxValidators)
}

func TestTimeoutQCWireguardAcceptsMaxValidators(t *testing.T) {
	_, keys := maxValidatorCommittee(t)
	votes := make([]*FullTimeoutVote, len(keys))
	for i, key := range keys {
		votes[i] = NewFullTimeoutVote(TestChainID, key, View{}, utils.None[*PrepareQC]())
	}
	qc := NewTimeoutQC(votes)

	raw := protoutils.Marshal(TimeoutQCConv.Encode(qc))
	decoded, err := protoutils.Unmarshal[*pb.TimeoutQC](raw)
	require.NoError(t, err)
	require.Len(t, decoded.VotesV2, MaxValidators)
}

func TestFullProposalWireguardAcceptsMaxValidators(t *testing.T) {
	committee, keys := maxValidatorCommittee(t)
	rng := utils.TestRng()
	laneQCs := map[LaneID]*LaneQC{}
	for lane := range committee.Lanes().All() {
		key := secretKeyFor(keys, lane.Validator)
		vote := NewLaneVote(0, NewLaneBlock(TestChainID, lane, 0, GenLaneBlockHeaderHash(rng), GenPayload(rng)).Header())
		laneQCs[lane] = NewLaneQC([]*Signed[*LaneVote]{key.Sign(vote)})
	}
	proposal, err := NewProposal(
		TestChainID,
		secretKeyFor(keys, committee.Leader(View{})),
		ViewSpec{ConsensusSpec: ConsensusSpec{Epoch: NewEpoch(0, OpenRoadRange(), committee)}},
		time.Unix(1, 2),
		laneQCs,
	)
	require.NoError(t, err)

	raw := protoutils.Marshal(FullProposalConv.Encode(proposal))
	decoded, err := protoutils.Unmarshal[*pb.FullProposal](raw)
	require.NoError(t, err)
	require.Len(t, decoded.LaneQcs, MaxValidators)
}
