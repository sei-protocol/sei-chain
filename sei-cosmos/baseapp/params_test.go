package baseapp_test

import (
	"testing"

	tmcrypto "github.com/sei-protocol/sei-chain/sei-tendermint/crypto"
	tmproto "github.com/sei-protocol/sei-chain/sei-tendermint/proto/tendermint/types"
	"github.com/stretchr/testify/require"

	"github.com/sei-protocol/sei-chain/sei-cosmos/baseapp"
)

func TestValidateBlockParams(t *testing.T) {
	testCases := []struct {
		arg       interface{}
		expectErr bool
	}{
		{nil, true},
		{&tmproto.BlockParams{}, true},
		{tmproto.BlockParams{}, true},
		{tmproto.BlockParams{MaxBytes: -1, MaxGas: -1}, true},
		{tmproto.BlockParams{MaxBytes: 2000000, MaxGas: -5}, true},
		{tmproto.BlockParams{MaxBytes: 2000000, MaxGas: 300000}, false},
	}

	for _, tc := range testCases {
		require.Equal(t, tc.expectErr, baseapp.ValidateBlockParams(tc.arg) != nil)
	}
}

func TestValidateEvidenceParams(t *testing.T) {
	testCases := []struct {
		arg       interface{}
		expectErr bool
	}{
		{nil, true},
		{&tmproto.EvidenceParams{}, true},
		{tmproto.EvidenceParams{}, true},
		{tmproto.EvidenceParams{MaxAgeNumBlocks: -1, MaxAgeDuration: 18004000, MaxBytes: 5000000}, true},
		{tmproto.EvidenceParams{MaxAgeNumBlocks: 360000, MaxAgeDuration: -1, MaxBytes: 5000000}, true},
		{tmproto.EvidenceParams{MaxAgeNumBlocks: 360000, MaxAgeDuration: 18004000, MaxBytes: -1}, true},
		{tmproto.EvidenceParams{MaxAgeNumBlocks: 360000, MaxAgeDuration: 18004000, MaxBytes: 5000000}, false},
		{tmproto.EvidenceParams{MaxAgeNumBlocks: 360000, MaxAgeDuration: 18004000, MaxBytes: 0}, false},
	}

	for _, tc := range testCases {
		require.Equal(t, tc.expectErr, baseapp.ValidateEvidenceParams(tc.arg) != nil)
	}
}

func TestValidateValidatorParams(t *testing.T) {
	testCases := []struct {
		arg       interface{}
		expectErr bool
	}{
		{nil, true},
		{&tmproto.ValidatorParams{}, true},
		{tmproto.ValidatorParams{}, true},
		{tmproto.ValidatorParams{PubKeyTypes: []string{}}, true},
		// Tendermint knows no secp256k1 consensus key, and would halt on it.
		{tmproto.ValidatorParams{PubKeyTypes: []string{"secp256k1"}}, true},
		{tmproto.ValidatorParams{PubKeyTypes: []string{"ed25519"}}, false},
		{tmproto.ValidatorParams{PubKeyTypes: []string{"ed25519", "ml_dsa_65", "slh_dsa_sha2_128s"}}, false},
		{tmproto.ValidatorParams{PubKeyTypes: []string{"ml_dsa_65"}}, false},
		{tmproto.ValidatorParams{PubKeyTypes: []string{"ed25519", "ml_dsa_33"}}, true},
		// Reserved key types are not supported.
		{tmproto.ValidatorParams{PubKeyTypes: []string{"ed25519", "slh_dsa_shake_128f"}}, true},
		{tmproto.ValidatorParams{PubKeyTypes: []string{"ed25519", "ed448"}}, true},
	}

	for _, tc := range testCases {
		require.Equal(t, tc.expectErr, baseapp.ValidateValidatorParams(tc.arg) != nil)
	}
}

func TestValidateValidatorParamsAcceptsEachKeyType(t *testing.T) {
	for _, kt := range tmcrypto.KeyTypes {
		require.NoError(t, baseapp.ValidateValidatorParams(tmproto.ValidatorParams{PubKeyTypes: []string{string(kt)}}), kt)
	}
}
