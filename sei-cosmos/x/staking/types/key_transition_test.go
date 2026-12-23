package types_test

import (
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	tmcrypto "github.com/sei-protocol/sei-chain/sei-tendermint/crypto"

	"github.com/sei-protocol/sei-chain/sei-cosmos/x/staking/types"
)

func TestKeyTransitionProposal(t *testing.T) {
	switchTime := time.Unix(1_800_000_000, 0)
	p := types.NewKeyTransitionProposal("Retire ed25519", "description", []string{string(tmcrypto.KeyTypeMLDSA44)}, switchTime)
	require.NoError(t, p.ValidateBasic())
	require.False(t, p.IsWithdrawal())
	require.Equal(t, "Retire ed25519", p.GetTitle())
	require.Equal(t, "description", p.GetDescription())
	require.Equal(t, types.RouterKey, p.ProposalRoute())
	require.Equal(t, types.ProposalTypeKeyTransition, p.ProposalType())
	require.Contains(t, p.String(), string(tmcrypto.KeyTypeMLDSA44))
	require.Contains(t, p.String(), switchTime.UTC().Format(time.RFC3339))

	withdrawal := types.NewKeyTransitionProposal("Withdraw", "description", nil, time.Time{})
	require.True(t, withdrawal.IsWithdrawal())
	require.NoError(t, withdrawal.ValidateBasic())

	for name, tc := range map[string]*types.KeyTransitionProposal{
		"empty title":            types.NewKeyTransitionProposal(" ", "description", []string{string(tmcrypto.KeyTypeMLDSA44)}, switchTime),
		"long title":             types.NewKeyTransitionProposal(strings.Repeat("t", 141), "description", []string{string(tmcrypto.KeyTypeMLDSA44)}, switchTime),
		"empty description":      types.NewKeyTransitionProposal("title", "", []string{string(tmcrypto.KeyTypeMLDSA44)}, switchTime),
		"long description":       types.NewKeyTransitionProposal("title", strings.Repeat("d", 10001), []string{string(tmcrypto.KeyTypeMLDSA44)}, switchTime),
		"withdrawal switch time": types.NewKeyTransitionProposal("title", "description", nil, switchTime),
		"no switch time":         types.NewKeyTransitionProposal("title", "description", []string{string(tmcrypto.KeyTypeMLDSA44)}, time.Time{}),
		"unknown key type":       types.NewKeyTransitionProposal("title", "description", []string{"rsa"}, switchTime),
		"duplicate key type":     types.NewKeyTransitionProposal("title", "description", []string{string(tmcrypto.KeyTypeMLDSA44), string(tmcrypto.KeyTypeMLDSA44)}, switchTime),
	} {
		require.ErrorIs(t, tc.ValidateBasic(), types.ErrInvalidKeyTransition, name)
	}
}

func TestConsPubKeyTypeClasses(t *testing.T) {
	require.ErrorIs(t, types.ValidatePubKeyTypes(nil), types.ErrInvalidKeyTransition)
	allTypes := make([]string, 0, len(tmcrypto.KeyTypes))
	for _, kt := range tmcrypto.KeyTypes {
		allTypes = append(allTypes, string(kt))
	}
	require.NoError(t, types.ValidatePubKeyTypes(allTypes))

	require.True(t, types.IsClassicalConsPubKeyType(string(tmcrypto.KeyTypeEd25519)))
	require.False(t, types.IsClassicalConsPubKeyType(string(tmcrypto.KeyTypeSLHDSASHA2128s)))
	require.True(t, types.KeepsActivatableConsPubKeyType([]string{string(tmcrypto.KeyTypeEd25519), string(tmcrypto.KeyTypeMLDSA87)}))
	require.False(t, types.KeepsActivatableConsPubKeyType([]string{string(tmcrypto.KeyTypeEd25519)}))
}

func TestKeyTransitionNoticeParams(t *testing.T) {
	const day = 24 * time.Hour
	require.Equal(t, types.DefaultMinKeyTransitionNotice, types.MinKeyTransitionNotice(0))
	require.Equal(t, 3*day, types.MinKeyTransitionNotice(3*day))

	require.Equal(t, 5*day, types.KeyTransitionNotice(5*day, 21*day), "a set notice")
	require.Equal(t, 7*day, types.KeyTransitionNotice(0, day), "twice the unbonding time, at least seven days")
	require.Equal(t, 10*day, types.KeyTransitionNotice(0, 5*day))
	require.Equal(t, 22*day, types.KeyTransitionNotice(0, 21*day), "twice the unbonding time, at most 22 days")

	p := types.DefaultParams()
	p.KeyTransitionNotice = -time.Hour
	require.Error(t, p.Validate())
	for _, pair := range p.ParamSetPairs() {
		if string(pair.Key) == string(types.KeyKeyTransitionNotice) {
			require.Error(t, pair.ValidatorFn("1h"), "a notice that is not a duration")
			require.NoError(t, pair.ValidatorFn(time.Hour))
		}
	}
}
