package types

import (
	"testing"

	"github.com/sei-protocol/sei-chain/sei-tendermint/libs/utils"
	"github.com/sei-protocol/sei-chain/sei-tendermint/libs/utils/require"
)

func TestValidatorPQSignatures(t *testing.T) {
	rng := utils.TestRng()
	key, other := GenSecretKey(rng), GenSecretKey(rng)
	msg := GenValidatorAddrAnnouncement(rng)
	classical := key.Sign(msg)
	require.NoError(t, classical.VerifySig())
	require.Equal(t, edSignatureSize, len(SignatureConv.Encode(classical.sig).Sig))

	t.Cleanup(func() { require.NoError(t, SetValidatorPQKeys(nil)) })
	require.NoError(t, SetValidatorPQKeys(map[PublicKey][]byte{key.Public(): key.PQPublicKey(), other.Public(): other.PQPublicKey()}))
	signed := key.Sign(msg)
	require.NoError(t, signed.VerifySig())

	encoded := SignatureConv.Encode(signed.sig)
	require.Equal(t, hybridSignatureSize, len(encoded.Sig))
	require.True(t, encoded.MaxSize() >= len(encoded.Sig))
	decoded, err := SignatureConv.Decode(encoded)
	require.NoError(t, err)
	require.NoError(t, newSigned(msg, decoded).VerifySig())

	// Ed25519 alone, which a quantum computer forges, is not enough.
	require.Error(t, classical.VerifySig())
	forged := *signed.sig
	forged.pq = other.signPQ(signed.hashed.hash[:])
	require.Error(t, newSigned(msg, &forged).VerifySig())
	forged = *signed.sig
	forged.sig = other.Sign(msg).sig.sig
	require.Error(t, newSigned(msg, &forged).VerifySig())
	unknown := GenSecretKey(rng)
	require.Error(t, unknown.Sign(msg).VerifySig())

	encoded.Sig = encoded.Sig[:len(encoded.Sig)-1]
	_, err = SignatureConv.Decode(encoded)
	require.Error(t, err)
}
