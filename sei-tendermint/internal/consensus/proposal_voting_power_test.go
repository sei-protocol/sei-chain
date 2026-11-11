package consensus

import (
	"testing"

	"github.com/gogo/protobuf/proto"

	"github.com/sei-protocol/sei-chain/sei-tendermint/libs/utils/require"
	tmproto "github.com/sei-protocol/sei-chain/sei-tendermint/proto/tendermint/types"
	"github.com/sei-protocol/sei-chain/sei-tendermint/types"
)

// TestRejectProposalBlockPartsWithExcessiveValidatorSetPower checks that block parts holding
// evidence whose validator set exceeds the maximum total voting power are rejected with an
// error.
func TestRejectProposalBlockPartsWithExcessiveValidatorSetPower(t *testing.T) {
	config := configSetup(t)
	ctx := t.Context()

	cs1, _ := makeState(ctx, t, makeStateArgs{config: config})
	height, round := cs1.roundState.Height(), cs1.roundState.Round()

	block := testBlock(t)
	block.Header.Height = height
	pbb, err := block.ToProto()
	require.NoError(t, err)

	valSet, _ := types.RandValidatorSet(3, 1)
	pbVals, err := valSet.ToProto()
	require.NoError(t, err)
	for _, v := range pbVals.Validators {
		v.VotingPower = types.MaxTotalVotingPower / 2
	}
	pbHeader := block.Header.ToProto()
	pbCommit := block.LastCommit.ToProto()
	pbb.Evidence = tmproto.EvidenceList{Evidence: []tmproto.Evidence{{
		Sum: &tmproto.Evidence_LightClientAttackEvidence{
			LightClientAttackEvidence: &tmproto.LightClientAttackEvidence{
				ConflictingBlock: &tmproto.LightBlock{
					SignedHeader: &tmproto.SignedHeader{Header: pbHeader, Commit: pbCommit},
					ValidatorSet: pbVals,
				},
				CommonHeight:     1,
				TotalVotingPower: 1,
			},
		},
	}}}
	bz, err := proto.Marshal(pbb)
	require.NoError(t, err)
	parts := types.NewPartSetFromData(bz, types.BlockPartSizeBytes)

	cs1.mtx.Lock()
	defer cs1.mtx.Unlock()
	cs1.state.ConsensusParams.Block.MaxBytes = int64(len(bz)) + 1
	cs1.roundState.SetProposalBlockParts(types.NewPartSetFromHeader(parts.Header()))

	var lastErr error
	for i := range int(parts.Total()) {
		_, lastErr = cs1.addProposalBlockPart(&BlockPartMessage{Height: height, Round: round, Part: parts.GetPart(i)}, "peer")
	}
	require.ErrorIs(t, lastErr, types.ErrTotalVotingPowerOverflow)
	require.Nil(t, cs1.roundState.ProposalBlock())
}
