package types_test

import (
	"bytes"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	codectypes "github.com/sei-protocol/sei-chain/sei-cosmos/codec/types"
	cryptocodec "github.com/sei-protocol/sei-chain/sei-cosmos/crypto/codec"
	cryptotypes "github.com/sei-protocol/sei-chain/sei-cosmos/crypto/types"
	sdk "github.com/sei-protocol/sei-chain/sei-cosmos/types"
	"github.com/sei-protocol/sei-chain/sei-cosmos/types/address"
	"github.com/sei-protocol/sei-chain/sei-cosmos/x/staking/types"
	tmcrypto "github.com/sei-protocol/sei-chain/sei-tendermint/crypto"
)

func keyOpPubKey(t *testing.T, keyType, seed string) (tmcrypto.PrivKey, cryptotypes.PubKey) {
	t.Helper()
	priv := tmcrypto.TestPrivKey(tmcrypto.KeyType(keyType), []byte(seed))
	pk, err := cryptocodec.FromTmPubKeyInterface(priv.Public())
	require.NoError(t, err)
	return priv, pk
}

// keyOpMsg is a key operation message with the fields ValidateBasic checks.
type keyOpMsg interface {
	sdk.Msg
	Route() string
	Type() string
	GetSignBytes() []byte
	codectypes.UnpackInterfacesMessage
}

func TestKeyOpMsgs(t *testing.T) {
	submitter := sdk.AccAddress(bytes.Repeat([]byte{1}, 20))
	val := sdk.ValAddress(bytes.Repeat([]byte{2}, 20))
	_, pk := keyOpPubKey(t, string(tmcrypto.KeyTypeMLDSA44), "msg")
	sig := []byte("sig")
	registry := codectypes.NewInterfaceRegistry()
	cryptocodec.RegisterInterfaces(registry)

	cases := map[string]struct {
		typ   string
		build func(submitter sdk.AccAddress, val sdk.ValAddress, pk cryptotypes.PubKey, sig []byte) keyOpMsg
	}{
		"commit": {types.TypeMsgCommitConsPubKey, func(s sdk.AccAddress, v sdk.ValAddress, pk cryptotypes.PubKey, sig []byte) keyOpMsg {
			msg, err := types.NewMsgCommitConsPubKey(s, v, pk, sig, sig)
			require.NoError(t, err)
			return msg
		}},
		"decommit": {types.TypeMsgDecommitConsPubKey, func(s sdk.AccAddress, v sdk.ValAddress, pk cryptotypes.PubKey, sig []byte) keyOpMsg {
			msg, err := types.NewMsgDecommitConsPubKey(s, v, pk, sig)
			require.NoError(t, err)
			return msg
		}},
		"activate": {types.TypeMsgActivateConsPubKey, func(s sdk.AccAddress, v sdk.ValAddress, pk cryptotypes.PubKey, sig []byte) keyOpMsg {
			msg, err := types.NewMsgActivateConsPubKey(s, v, pk, sig)
			require.NoError(t, err)
			return msg
		}},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			msg := tc.build(submitter, val, pk, sig)
			require.Equal(t, types.RouterKey, msg.Route())
			require.Equal(t, tc.typ, msg.Type())
			require.Equal(t, []sdk.AccAddress{submitter}, msg.GetSigners())
			require.NotEmpty(t, msg.GetSignBytes())
			require.NoError(t, msg.ValidateBasic())
			require.NoError(t, msg.UnpackInterfaces(registry))

			require.Error(t, tc.build(submitter, val, pk, nil).ValidateBasic(), "no signature")
			require.ErrorIs(t, tc.build(submitter, sdk.ValAddress{}, pk, sig).ValidateBasic(), types.ErrEmptyValidatorAddr)
			require.Error(t, tc.build(sdk.AccAddress{}, val, pk, sig).ValidateBasic(), "no submitter")
			require.Panics(t, func() { tc.build(sdk.AccAddress{}, val, pk, sig).GetSigners() })
		})
	}

	commit, err := types.NewMsgCommitConsPubKey(submitter, val, pk, sig, nil)
	require.NoError(t, err)
	require.ErrorIs(t, commit.ValidateBasic(), types.ErrInvalidConsPubKeyProof, "no active key signature")
	commit, err = types.NewMsgCommitConsPubKey(submitter, val, pk, sig, sig)
	require.NoError(t, err)
	commit.Pubkey = nil
	require.ErrorIs(t, commit.ValidateBasic(), types.ErrEmptyValidatorPubKey)
	commit.ValidatorAddress = "not-an-address"
	require.Error(t, commit.ValidateBasic())
}

func TestKeyOpSignatures(t *testing.T) {
	val := sdk.ValAddress(bytes.Repeat([]byte{2}, 20))
	active := sdk.ConsAddress(bytes.Repeat([]byte{3}, 20))
	priv, pk := keyOpPubKey(t, string(tmcrypto.KeyTypeMLDSA65), "sig")

	msg, err := types.KeyOpMessage(tmcrypto.AuthKindValActivate, "chain", val, active, 7, pk)
	require.NoError(t, err)
	sig := priv.SignRaw(msg).Bytes()
	require.True(t, types.VerifyKeyOpSignature(pk, msg, sig))
	require.False(t, types.VerifyKeyOpSignature(pk, append([]byte{}, msg[1:]...), sig))
	require.False(t, types.VerifyKeyOpSignature(pk, msg, sig[1:]), "malformed signature")
	require.False(t, types.VerifyKeyOpSignature(pk, msg, priv.Sign(msg).Bytes()), "signed inside the consensus envelope")

	other, err := types.KeyOpMessage(tmcrypto.AuthKindValActivate, "chain", val, active, 8, pk)
	require.NoError(t, err)
	require.NotEqual(t, msg, other, "the sequence is part of the message")
}

func TestConsPubKeySchemes(t *testing.T) {
	for _, keyType := range types.CommittableConsPubKeyTypes {
		require.True(t, types.IsConsPubKeyCommittable(keyType))
		require.True(t, types.NeedsConsPubKeyProof(keyType))
	}
	require.False(t, types.IsConsPubKeyCommittable(string(tmcrypto.KeyTypeEd25519)))
	require.False(t, types.NeedsConsPubKeyProof(string(tmcrypto.KeyTypeEd25519)))

	allowed := []string{string(tmcrypto.KeyTypeMLDSA44)}
	require.True(t, types.IsConsPubKeyActivatable(string(tmcrypto.KeyTypeMLDSA44), 10, allowed, 0))
	require.True(t, types.IsConsPubKeyActivatable(string(tmcrypto.KeyTypeMLDSA44), 10, allowed, 11))
	require.False(t, types.IsConsPubKeyActivatable(string(tmcrypto.KeyTypeMLDSA44), 11, allowed, 11), "committed at the cutoff")
	require.False(t, types.IsConsPubKeyActivatable(string(tmcrypto.KeyTypeMLDSA65), 10, allowed, 0), "not allowed")
	require.False(t, types.IsConsPubKeyActivatable(string(tmcrypto.KeyTypeEd25519), 10, []string{string(tmcrypto.KeyTypeEd25519)}, 0), "not committable")
	require.True(t, types.IsConsPubKeyEligible(string(tmcrypto.KeyTypeEd25519), 10, []string{string(tmcrypto.KeyTypeEd25519)}, 0))
}

func TestConsPubKeyCommitment(t *testing.T) {
	_, pk := keyOpPubKey(t, string(tmcrypto.KeyTypeMLDSA44), "commitment")
	pkAny, err := codectypes.NewAnyWithValue(pk)
	require.NoError(t, err)
	c := types.ConsPubKeyCommitment{Pubkey: pkAny}
	got, err := c.PubKey()
	require.NoError(t, err)
	require.True(t, pk.Equals(got))

	registry := codectypes.NewInterfaceRegistry()
	cryptocodec.RegisterInterfaces(registry)
	require.NoError(t, c.UnpackInterfaces(registry))
	genesis := types.GenesisState{ConsPubKeyCommitments: []types.ValidatorConsPubKeyCommitments{{Commitments: []types.ConsPubKeyCommitment{c}}}}
	require.NoError(t, genesis.UnpackInterfaces(registry))

	_, err = types.ConsPubKeyCommitment{Pubkey: &codectypes.Any{}}.PubKey()
	require.Error(t, err)
	_, err = types.ConsPubKeyCommitment{}.PubKey()
	require.Error(t, err, "a commitment without a key")
}

func TestKeyRotationStoreKeys(t *testing.T) {
	val := sdk.ValAddress(bytes.Repeat([]byte{2}, 20))
	cons := sdk.ConsAddress(bytes.Repeat([]byte{3}, 20))
	lpVal, lpCons := address.MustLengthPrefix(val), address.MustLengthPrefix(cons)
	expiry := time.Unix(1_700_000_000, 0)
	join := func(parts ...[]byte) []byte { return bytes.Join(parts, nil) }

	require.Equal(t, join(types.ConsAddrRotationHistoryKey, lpCons), types.GetConsAddrRotationHistoryKey(cons))
	require.Equal(t, join(types.RotationHistoryQueueKey, sdk.FormatTimeBytes(expiry), lpCons), types.GetRotationHistoryQueueKey(expiry, cons))
	require.Equal(t, join(types.RotationHistoryStartKey, lpCons), types.GetRotationHistoryStartKey(cons))
	require.Equal(t, join(types.LastConsPubKeyRotationKey, lpVal), types.GetLastConsPubKeyRotationKey(val))
	require.Equal(t, join(types.PendingConsPubKeyRotationKey, lpVal), types.GetPendingConsPubKeyRotationKey(val))
	require.Equal(t, join(types.ConsPubKeyCommitmentKey, lpVal), types.GetConsPubKeyCommitmentsKey(val))
	require.Equal(t, join(types.ConsPubKeyCommitmentKey, lpVal, lpCons), types.GetConsPubKeyCommitmentKey(val, cons))
	require.Equal(t, join(types.CommittedConsAddrKey, lpCons), types.GetCommittedConsAddrKey(cons))
	require.Equal(t, join(types.ConsKeySequenceKey, lpVal), types.GetConsKeySequenceKey(val))
}

func TestConsKeyVerifyGasCoversEveryKeyType(t *testing.T) {
	for _, keyType := range tmcrypto.KeyTypes {
		require.NotZero(t, types.ConsKeyVerifyGas[string(keyType)], keyType)
	}
}
