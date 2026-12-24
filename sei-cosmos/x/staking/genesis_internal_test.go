package staking

import (
	"testing"

	"github.com/stretchr/testify/require"

	codectypes "github.com/sei-protocol/sei-chain/sei-cosmos/codec/types"
	"github.com/sei-protocol/sei-chain/sei-cosmos/crypto/keys/ed25519"
	sdk "github.com/sei-protocol/sei-chain/sei-cosmos/types"
	"github.com/sei-protocol/sei-chain/sei-cosmos/x/staking/types"
)

// TestGenesisCommitmentToASharedKeyFailsInValidatorOrder covers two genesis
// validators with one consensus key, which InitGenesis does not reject before
// checking commitments: the first validator owns the key, every time.
func TestGenesisCommitmentToASharedKeyFailsInValidatorOrder(t *testing.T) {
	pk := ed25519.GenPrivKey().PubKey()
	first, err := types.NewValidator(sdk.ValAddress("first_______________"), pk, types.Description{})
	require.NoError(t, err)
	second, err := types.NewValidator(sdk.ValAddress("second______________"), pk, types.Description{})
	require.NoError(t, err)
	pkAny, err := codectypes.NewAnyWithValue(pk)
	require.NoError(t, err)
	commitments := []types.ValidatorConsPubKeyCommitments{{
		ValidatorAddress: second.OperatorAddress,
		Commitments:      []types.ConsPubKeyCommitment{{Pubkey: pkAny}},
	}}

	for range 20 {
		err := validateGenesisCommitments([]types.Validator{first, second}, commitments)
		require.Error(t, err)
		require.Contains(t, err.Error(), "used by "+first.OperatorAddress)
	}
}
