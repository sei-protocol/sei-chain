package types

import (
	stded25519 "crypto/ed25519"
	"testing"

	"github.com/sei-protocol/sei-chain/sei-tendermint/crypto/ed25519"
	"github.com/sei-protocol/sei-chain/sei-tendermint/libs/utils"
	"github.com/sei-protocol/sei-chain/sei-tendermint/libs/utils/require"
)

func TestNodeSignedChallenge(t *testing.T) {
	rng := utils.TestRng()
	key := NodeSecretKeyFromED25519(ed25519.TestSecretKey(utils.GenBytes(rng, 32)))
	challenge := GetChallenge(rng).SessionKey
	signed := key.SignChallenge(challenge)
	require.Equal(t, challenge, signed.Challenge())
	require.Equal(t, key.Public(), signed.Key())
	require.NoError(t, signed.Verify())
	// sei-v2 authenticates connections with plain Ed25519 over the raw challenge.
	require.True(t, stded25519.Verify(stded25519.PublicKey(key.Public().Bytes()), challenge[:], signed.SigBytes()))

	received, err := NewNodeSignedChallenge(challenge, signed.Key(), signed.SigBytes())
	require.NoError(t, err)
	require.Equal(t, signed, received)
	require.NoError(t, received.Verify())

	otherChallenge := challenge
	otherChallenge[0] ^= 1
	received, err = NewNodeSignedChallenge(otherChallenge, signed.Key(), signed.SigBytes())
	require.NoError(t, err)
	require.Error(t, received.Verify())
	otherKey := NodeSecretKeyFromED25519(ed25519.TestSecretKey(utils.GenBytes(rng, 32)))
	received, err = NewNodeSignedChallenge(challenge, otherKey.Public(), signed.SigBytes())
	require.NoError(t, err)
	require.Error(t, received.Verify())

	for _, size := range []int{0, stded25519.SignatureSize - 1, stded25519.SignatureSize + 1} {
		_, err := NewNodeSignedChallenge(challenge, signed.Key(), make([]byte, size))
		require.Error(t, err)
	}
}
