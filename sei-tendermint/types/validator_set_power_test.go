package types_test

import (
	"math"
	"testing"

	"github.com/sei-protocol/sei-chain/sei-tendermint/crypto"
	"github.com/sei-protocol/sei-chain/sei-tendermint/internal/test/factory"
	"github.com/sei-protocol/sei-chain/sei-tendermint/libs/utils/require"
	tmproto "github.com/sei-protocol/sei-chain/sei-tendermint/proto/tendermint/types"
	"github.com/sei-protocol/sei-chain/sei-tendermint/types"
)

// excessivePowerValSetProto returns the proto of a validator set whose total
// voting power exceeds MaxTotalVotingPower while every single validator is within it.
func excessivePowerValSetProto(t testing.TB) *tmproto.ValidatorSet {
	valSet, _ := types.RandValidatorSet(3, 1)
	pb, err := valSet.ToProto()
	require.NoError(t, err)
	for _, v := range pb.Validators {
		v.VotingPower = types.MaxTotalVotingPower / 2
	}
	return pb
}

func TestValidatorSetFromProtoRejectsExcessiveTotalPower(t *testing.T) {
	_, err := types.ValidatorSetFromProto(excessivePowerValSetProto(t))
	require.ErrorIs(t, err, types.ErrTotalVotingPowerOverflow)
}

func TestValidatorSetFromProtoRejectsInvalidPower(t *testing.T) {
	for name, power := range map[string]int64{
		"above max": types.MaxTotalVotingPower + 1,
		"max int64": math.MaxInt64,
		"negative":  -1,
		"min int64": math.MinInt64,
	} {
		t.Run(name, func(t *testing.T) {
			valSet, _ := types.RandValidatorSet(3, 10)
			pb, err := valSet.ToProto()
			require.NoError(t, err)
			pb.Validators[0].VotingPower = power
			_, err = types.ValidatorSetFromProto(pb)
			require.Error(t, err)
		})
	}
}

func TestValidatorSetFromProtoAcceptsMaxTotalPower(t *testing.T) {
	valSet, _ := types.RandValidatorSet(1, types.MaxTotalVotingPower)
	pb, err := valSet.ToProto()
	require.NoError(t, err)
	got, err := types.ValidatorSetFromProto(pb)
	require.NoError(t, err)
	require.Equal(t, valSet.TotalVotingPower(), got.TotalVotingPower())
}

func TestValidatorSetFromExistingValidatorsRejectsExcessiveTotalPower(t *testing.T) {
	valSet, _ := types.RandValidatorSet(3, 1)
	for _, v := range valSet.Validators {
		v.VotingPower = types.MaxTotalVotingPower / 2
	}
	_, err := types.ValidatorSetFromExistingValidators(valSet.Validators)
	require.ErrorIs(t, err, types.ErrTotalVotingPowerOverflow)
}

func TestValidatorSetFromExistingValidatorsRejectsDuplicateAddress(t *testing.T) {
	// The second entry has the address of the first, another public key, and the same proposer
	// priority. findPreviousProposer cannot order that pair, and a check keyed on the public key
	// does not catch it.
	val, _ := types.RandValidator(false, 10)
	dup, _ := types.RandValidator(false, 10)
	dup.Address = val.Address
	vals, err := types.ValidatorSetFromExistingValidators([]*types.Validator{val, dup})
	require.ErrorIs(t, err, types.ErrDuplicateValidatorAddress)
	require.Nil(t, vals)
}

func TestValidatorSetFromExistingValidatorsRejectsNilEntry(t *testing.T) {
	val, _ := types.RandValidator(false, 10)
	vals, err := types.ValidatorSetFromExistingValidators([]*types.Validator{val, nil})
	require.ErrorIs(t, err, types.ErrNilValidator)
	require.Nil(t, vals)
}

func TestValidatorValidateBasicRejectsPowerAboveMax(t *testing.T) {
	valSet, _ := types.RandValidatorSet(1, 1)
	val := valSet.Validators[0]
	val.VotingPower = types.MaxTotalVotingPower + 1
	require.ErrorIs(t, val.ValidateBasic(), types.ErrVotingPowerTooHigh)
}

func TestEvidenceFromProtoRejectsExcessiveTotalPower(t *testing.T) {
	pb := factory.ExcessivePowerEvidence(t)
	_, err := types.EvidenceFromProto(&pb)
	require.ErrorIs(t, err, types.ErrTotalVotingPowerOverflow)
}

func TestBlockFromProtoRejectsExcessiveTotalPowerEvidence(t *testing.T) {
	block := types.MakeBlock(1, []types.Tx{types.Tx("tx")}, &types.Commit{Signatures: []types.CommitSig{}}, []types.Evidence{})
	block.ProposerAddress = make([]byte, crypto.AddressSize)
	bp, err := block.ToProto()
	require.NoError(t, err)
	bp.Evidence = tmproto.EvidenceList{Evidence: []tmproto.Evidence{factory.ExcessivePowerEvidence(t)}}
	_, err = types.BlockFromProto(bp)
	require.ErrorIs(t, err, types.ErrTotalVotingPowerOverflow)
}

// FuzzValidatorSetFromProto checks that ValidatorSetFromProto, for any input that unmarshals into a
// proto validator set, returns either an error and no set, or a set whose total voting power is at
// most MaxTotalVotingPower.
func FuzzValidatorSetFromProto(f *testing.F) {
	valid, _ := types.RandValidatorSet(3, 10)
	validPB, err := valid.ToProto()
	require.NoError(f, err)
	atMax, _ := types.RandValidatorSet(1, types.MaxTotalVotingPower)
	atMaxPB, err := atMax.ToProto()
	require.NoError(f, err)
	for _, pb := range []*tmproto.ValidatorSet{validPB, atMaxPB, excessivePowerValSetProto(f)} {
		bz, err := pb.Marshal()
		require.NoError(f, err)
		f.Add(bz)
	}

	f.Fuzz(func(t *testing.T, bz []byte) {
		var pb tmproto.ValidatorSet
		if err := pb.Unmarshal(bz); err != nil {
			return
		}
		vals, err := types.ValidatorSetFromProto(&pb)
		if err != nil {
			require.Nil(t, vals)
			return
		}
		require.LessOrEqual(t, vals.TotalVotingPower(), types.MaxTotalVotingPower)
	})
}
