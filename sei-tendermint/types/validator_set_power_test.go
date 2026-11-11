package types

import (
	"math"
	"testing"
	"time"

	"github.com/sei-protocol/sei-chain/sei-tendermint/crypto"
	"github.com/sei-protocol/sei-chain/sei-tendermint/libs/utils/require"
	tmproto "github.com/sei-protocol/sei-chain/sei-tendermint/proto/tendermint/types"
)

// excessivePowerValSetProto returns the proto of a validator set whose total
// voting power exceeds MaxTotalVotingPower while every single validator is within it.
func excessivePowerValSetProto(t *testing.T) *tmproto.ValidatorSet {
	valSet, _ := RandValidatorSet(3, 1)
	pb, err := valSet.ToProto()
	require.NoError(t, err)
	for _, v := range pb.Validators {
		v.VotingPower = MaxTotalVotingPower / 2
	}
	return pb
}

func TestValidatorSetFromProtoRejectsExcessiveTotalPower(t *testing.T) {
	_, err := ValidatorSetFromProto(excessivePowerValSetProto(t))
	require.ErrorIs(t, err, ErrTotalVotingPowerOverflow)
}

func TestValidatorSetFromProtoRejectsInvalidPower(t *testing.T) {
	for name, power := range map[string]int64{
		"above max": MaxTotalVotingPower + 1,
		"max int64": math.MaxInt64,
		"negative":  -1,
		"min int64": math.MinInt64,
	} {
		t.Run(name, func(t *testing.T) {
			valSet, _ := RandValidatorSet(3, 10)
			pb, err := valSet.ToProto()
			require.NoError(t, err)
			pb.Validators[0].VotingPower = power
			pb.Validators[1].VotingPower = math.MaxInt64
			_, err = ValidatorSetFromProto(pb)
			require.Error(t, err)
		})
	}
}

func TestValidatorSetFromProtoAcceptsMaxTotalPower(t *testing.T) {
	valSet, _ := RandValidatorSet(2, MaxTotalVotingPower/2)
	pb, err := valSet.ToProto()
	require.NoError(t, err)
	got, err := ValidatorSetFromProto(pb)
	require.NoError(t, err)
	require.Equal(t, valSet.TotalVotingPower(), got.TotalVotingPower())
}

func TestValidatorSetFromExistingValidatorsRejectsExcessiveTotalPower(t *testing.T) {
	valSet, _ := RandValidatorSet(3, 1)
	for _, v := range valSet.Validators {
		v.VotingPower = MaxTotalVotingPower / 2
	}
	_, err := ValidatorSetFromExistingValidators(valSet.Validators)
	require.ErrorIs(t, err, ErrTotalVotingPowerOverflow)
}

func TestValidatorValidateBasicRejectsPowerAboveMax(t *testing.T) {
	valSet, _ := RandValidatorSet(1, 1)
	val := valSet.Validators[0]
	val.VotingPower = MaxTotalVotingPower + 1
	require.ErrorIs(t, val.ValidateBasic(), ErrVotingPowerTooHigh)
}

// excessivePowerEvidenceProto returns the proto of an evidence whose conflicting block carries
// a validator set of excessive total voting power.
func excessivePowerEvidenceProto(t *testing.T) *tmproto.LightClientAttackEvidence {
	ctx := t.Context()
	height := int64(5)
	voteSet, valSet, privVals := randVoteSet(ctx, t, height, 1, tmproto.PrecommitType, 10, 1)
	header := makeHeaderRandom()
	header.Height = height
	header.ValidatorsHash = valSet.Hash()
	blockID := makeBlockID(header.Hash(), MaxBlockPartsCount, crypto.Checksum([]byte("partshash")).Bytes())
	commit, err := MakeCommit(ctx, blockID, height, 1, voteSet, privVals, time.Now())
	require.NoError(t, err)
	lcae := &LightClientAttackEvidence{
		ConflictingBlock: &LightBlock{
			SignedHeader: &SignedHeader{Header: header, Commit: commit},
			ValidatorSet: valSet,
		},
		CommonHeight:        height - 1,
		TotalVotingPower:    valSet.TotalVotingPower(),
		Timestamp:           header.Time,
		ByzantineValidators: valSet.Validators[:5],
	}
	pb, err := lcae.ToProto()
	require.NoError(t, err)
	// The unmodified encoding decodes.
	_, err = LightClientAttackEvidenceFromProto(pb)
	require.NoError(t, err)
	for _, v := range pb.ConflictingBlock.ValidatorSet.Validators {
		v.VotingPower = MaxTotalVotingPower
	}
	return pb
}

func TestEvidenceFromProtoRejectsExcessiveTotalPower(t *testing.T) {
	pb := excessivePowerEvidenceProto(t)
	_, err := EvidenceFromProto(&tmproto.Evidence{
		Sum: &tmproto.Evidence_LightClientAttackEvidence{LightClientAttackEvidence: pb},
	})
	require.ErrorIs(t, err, ErrTotalVotingPowerOverflow)
}

func TestBlockFromProtoRejectsExcessiveTotalPowerEvidence(t *testing.T) {
	pb := excessivePowerEvidenceProto(t)
	block := MakeBlock(1, []Tx{Tx("tx")}, &Commit{Signatures: []CommitSig{}}, []Evidence{})
	block.ProposerAddress = make([]byte, crypto.AddressSize)
	bp, err := block.ToProto()
	require.NoError(t, err)
	bp.Evidence = tmproto.EvidenceList{Evidence: []tmproto.Evidence{{
		Sum: &tmproto.Evidence_LightClientAttackEvidence{LightClientAttackEvidence: pb},
	}}}
	_, err = BlockFromProto(bp)
	require.ErrorIs(t, err, ErrTotalVotingPowerOverflow)
}
