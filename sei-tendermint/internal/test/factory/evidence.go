package factory

import (
	"testing"

	"github.com/sei-protocol/sei-chain/sei-tendermint/libs/utils/require"
	tmproto "github.com/sei-protocol/sei-chain/sei-tendermint/proto/tendermint/types"
	"github.com/sei-protocol/sei-chain/sei-tendermint/types"
)

// ExcessivePowerEvidence returns the proto of a types.LightClientAttackEvidence whose conflicting
// block carries a validator set with a total voting power above types.MaxTotalVotingPower, while
// each validator stays within it.
func ExcessivePowerEvidence(t *testing.T) tmproto.Evidence {
	t.Helper()
	ctx := t.Context()
	const height = 5
	valSet, privVals := ValidatorSet(ctx, 4, 1)
	header := MakeHeader(&types.Header{Height: height, Time: DefaultTestTime, ValidatorsHash: valSet.Hash()})
	blockID := MakeBlockIDWithHash(header.Hash())
	voteSet := types.NewVoteSet(header.ChainID, height, 0, tmproto.PrecommitType, valSet)
	commit, err := MakeCommit(ctx, blockID, height, 0, voteSet, privVals, DefaultTestTime)
	require.NoError(t, err)
	pb, err := types.EvidenceToProto(&types.LightClientAttackEvidence{
		ConflictingBlock: &types.LightBlock{
			SignedHeader: &types.SignedHeader{Header: header, Commit: commit},
			ValidatorSet: valSet,
		},
		CommonHeight:        height - 1,
		TotalVotingPower:    valSet.TotalVotingPower(),
		Timestamp:           header.Time,
		ByzantineValidators: valSet.Validators,
	})
	require.NoError(t, err)
	// The unmodified encoding decodes.
	_, err = types.EvidenceFromProto(pb)
	require.NoError(t, err)
	for _, v := range pb.GetLightClientAttackEvidence().ConflictingBlock.ValidatorSet.Validators {
		v.VotingPower = types.MaxTotalVotingPower
	}
	return *pb
}
