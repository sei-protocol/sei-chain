// Package consensuskeytest tests an SDK consensus public key type against the
// Tendermint key of its scheme.
package consensuskeytest

import (
	"encoding/base64"
	"fmt"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/sei-protocol/sei-chain/sei-cosmos/codec"
	codectypes "github.com/sei-protocol/sei-chain/sei-cosmos/codec/types"
	cryptocodec "github.com/sei-protocol/sei-chain/sei-cosmos/crypto/codec"
	"github.com/sei-protocol/sei-chain/sei-cosmos/crypto/keys/ed25519"
	cryptotypes "github.com/sei-protocol/sei-chain/sei-cosmos/crypto/types"
	tmcrypto "github.com/sei-protocol/sei-chain/sei-tendermint/crypto"
)

// PubKey is an SDK consensus public key type.
type PubKey interface {
	cryptotypes.PubKey
	codec.AminoMarshaler
	codectypes.UnpackInterfacesMessage
}

// Scheme describes an SDK consensus public key type.
type Scheme[P PubKey] struct {
	// KeyType is the Tendermint key type of the scheme.
	KeyType tmcrypto.KeyType
	// AminoName is the amino route of the public key.
	AminoName string
	// New returns a public key holding key, without validating it.
	New func(key []byte) P
}

// Run tests s.
func Run[P PubKey](t *testing.T, s Scheme[P]) {
	t.Run("MatchesTendermint", func(t *testing.T) { s.testMatchesTendermint(t) })
	t.Run("VerifySignature", func(t *testing.T) { s.testVerifySignature(t) })
	t.Run("Equals", func(t *testing.T) { s.testEquals(t) })
	t.Run("RejectsInvalidKeys", func(t *testing.T) { s.testRejectsInvalidKeys(t) })
	t.Run("Amino", func(t *testing.T) { s.testAmino(t) })
	t.Run("Any", func(t *testing.T) { s.testAny(t) })
	t.Run("TendermintConversion", func(t *testing.T) { s.testTendermintConversion(t) })
}

func (s Scheme[P]) key(seed string) (tmcrypto.PrivKey, P) {
	priv := tmcrypto.TestPrivKey(s.KeyType, []byte(seed))
	return priv, s.New(priv.Public().Bytes())
}

func (s Scheme[P]) testMatchesTendermint(t *testing.T) {
	priv, pk := s.key("matches")
	require.Equal(t, string(s.KeyType), pk.Type())
	require.Equal(t, priv.Public().Bytes(), pk.Bytes())
	require.Equal(t, priv.Public().Address(), pk.Address())
	require.Contains(t, pk.String(), fmt.Sprintf("%X", pk.Bytes()))
}

func (s Scheme[P]) testVerifySignature(t *testing.T) {
	priv, pk := s.key("verify")
	msg := []byte("key operation")
	sig := priv.Sign(msg).Bytes()
	require.True(t, pk.VerifySignature(msg, sig))
	require.False(t, pk.VerifySignature([]byte("other"), sig))
	require.False(t, pk.VerifySignature(msg, sig[:len(sig)-1]), "truncated signature")
	require.False(t, pk.VerifySignature(msg, nil))

	other, _ := s.key("verify-other")
	require.False(t, pk.VerifySignature(msg, other.Sign(msg).Bytes()), "another key's signature")
	ed := tmcrypto.TestEd25519PrivKey([]byte("verify-ed25519"))
	require.False(t, pk.VerifySignature(msg, ed.Sign(msg).Bytes()), "an ed25519 signature")
	require.False(t, s.New(make([]byte, 3)).VerifySignature(msg, sig), "an invalid key verifies nothing")
}

func (s Scheme[P]) testEquals(t *testing.T) {
	_, pk := s.key("equals")
	_, same := s.key("equals")
	_, other := s.key("equals-other")
	require.True(t, pk.Equals(same))
	require.False(t, pk.Equals(other))

	edKey := ed25519.GenPrivKey().PubKey()
	require.False(t, pk.Equals(edKey))
	require.False(t, edKey.Equals(pk))
}

func (s Scheme[P]) testRejectsInvalidKeys(t *testing.T) {
	_, pk := s.key("invalid")
	short := s.New(pk.Bytes()[:len(pk.Bytes())-1])
	require.Error(t, short.UnpackInterfaces(nil))
	require.Panics(t, func() { short.Address() })
	require.NoError(t, pk.UnpackInterfaces(nil))

	empty := s.New(nil)
	require.Error(t, empty.UnmarshalAmino(pk.Bytes()[1:]))
	require.Error(t, empty.UnmarshalAminoJSON(nil))
}

func (s Scheme[P]) testAmino(t *testing.T) {
	cdc := codec.NewLegacyAmino()
	cryptocodec.RegisterCrypto(cdc)
	_, pk := s.key("amino")

	bz, err := pk.MarshalAmino()
	require.NoError(t, err)
	require.Equal(t, pk.Bytes(), bz)
	got := s.New(nil)
	require.NoError(t, got.UnmarshalAmino(bz))
	require.True(t, pk.Equals(got))

	bz, err = cdc.MarshalAsJSON(pk)
	require.NoError(t, err)
	require.Contains(t, string(bz), s.AminoName)
	require.Contains(t, string(bz), base64.StdEncoding.EncodeToString(pk.Bytes()))
	var iface cryptotypes.PubKey
	require.NoError(t, cdc.UnmarshalAsJSON(bz, &iface))
	require.True(t, pk.Equals(iface))

	bz, err = cdc.Marshal(pk)
	require.NoError(t, err)
	iface = nil
	require.NoError(t, cdc.Unmarshal(bz, &iface))
	require.True(t, pk.Equals(iface))
}

func (s Scheme[P]) testAny(t *testing.T) {
	registry := codectypes.NewInterfaceRegistry()
	cryptocodec.RegisterInterfaces(registry)
	cdc := codec.NewProtoCodec(registry)
	_, pk := s.key("any")

	bz, err := cdc.MarshalInterface(pk)
	require.NoError(t, err)
	var got cryptotypes.PubKey
	require.NoError(t, cdc.UnmarshalInterface(bz, &got))
	require.True(t, pk.Equals(got))

	bz, err = cdc.MarshalInterfaceJSON(pk)
	require.NoError(t, err)
	got = nil
	require.NoError(t, cdc.UnmarshalInterfaceJSON(bz, &got))
	require.True(t, pk.Equals(got))

	bz, err = cdc.MarshalInterface(s.New(make([]byte, 3)))
	require.NoError(t, err)
	require.Error(t, cdc.UnmarshalInterface(bz, &got), "an Any holding an invalid key")
}

func (s Scheme[P]) testTendermintConversion(t *testing.T) {
	priv, pk := s.key("conversion")
	tmPk, err := cryptocodec.ToTmPubKeyInterface(pk)
	require.NoError(t, err)
	require.Equal(t, priv.Public(), tmPk)
	back, err := cryptocodec.FromTmPubKeyInterface(tmPk)
	require.NoError(t, err)
	require.True(t, pk.Equals(back))

	proto, err := cryptocodec.ToTmProtoPublicKey(pk)
	require.NoError(t, err)
	fromProto, err := cryptocodec.FromTmProtoPublicKey(proto)
	require.NoError(t, err)
	require.True(t, pk.Equals(fromProto))
}
