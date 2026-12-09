package types

import (
	stded25519 "crypto/ed25519"
	"testing"

	"github.com/sei-protocol/sei-chain/sei-tendermint/crypto/ed25519"
	"github.com/sei-protocol/sei-chain/sei-tendermint/libs/utils"
	"github.com/sei-protocol/sei-chain/sei-tendermint/libs/utils/require"
)

func TestNodeChallengeSig(t *testing.T) {
	rng := utils.TestRng()
	key := NodeSecretKeyFromED25519(ed25519.TestSecretKey(utils.GenBytes(rng, 32)))
	challenge := GetChallenge(rng).SessionKey
	signed := SignNodeChallenge(key, challenge)
	require.Equal(t, key.Public(), signed.Key())
	require.NoError(t, signed.Verify(challenge))
	// sei-v2 authenticates connections with plain Ed25519 over the raw challenge.
	require.True(t, stded25519.Verify(stded25519.PublicKey(key.Public().Bytes()), challenge[:], signed.Signature().Bytes()))

	received := NewNodeChallengeSig(signed.Key(), signed.Signature())
	require.Equal(t, signed, received)
	require.NoError(t, received.Verify(challenge))

	otherChallenge := challenge
	otherChallenge[0] ^= 1
	require.Error(t, received.Verify(otherChallenge))
	otherKey := NodeSecretKeyFromED25519(ed25519.TestSecretKey(utils.GenBytes(rng, 32)))
	received = NewNodeChallengeSig(otherKey.Public(), signed.Signature())
	require.Error(t, received.Verify(challenge))
}
