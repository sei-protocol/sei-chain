package types

import (
	stded25519 "crypto/ed25519"
	"testing"

	"github.com/sei-protocol/sei-chain/sei-tendermint/autobahn/pqsig"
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

	received := NewNodeChallengeSig(signed.Key(), signed.Signature(), signed.PQ())
	require.Equal(t, signed, received)
	require.NoError(t, received.Verify(challenge))

	otherChallenge := challenge
	otherChallenge[0] ^= 1
	require.Error(t, received.Verify(otherChallenge))
	otherKey := NodeSecretKeyFromED25519(ed25519.TestSecretKey(utils.GenBytes(rng, 32)))
	received = NewNodeChallengeSig(otherKey.Public(), signed.Signature(), signed.PQ())
	require.Error(t, received.Verify(challenge))
}

func TestNodeChallengeSigNeedsThePQKeyOnAPQChain(t *testing.T) {
	rng := utils.TestRng()
	genKey := func() NodeSecretKey {
		return NodeSecretKeyFromED25519(ed25519.TestSecretKey(utils.GenBytes(rng, 32)))
	}
	key, other := genKey(), genKey()
	challenge := GetChallenge(rng).SessionKey
	classical := SignNodeChallenge(key, challenge)
	require.False(t, classical.PQ().IsPresent())

	validator := GenSecretKey(rng)
	setPins := func(pins map[NodePublicKey]PQNodeKeyHash) {
		require.NoError(t, SetPQCommittee(utils.Some(PQCommittee{
			EVMChainID: pqTestEVMChainID, Schedule: []PQStage{{Scheme: pqsig.MLDSA65}}, NodeKeys: pins,
			Keys: map[PublicKey][][]byte{validator.Public(): {validator.PQPublicKey(pqsig.MLDSA65)}},
		})))
	}
	t.Cleanup(func() { require.NoError(t, SetPQCommittee(utils.None[PQCommittee]())) })
	setPins(nil)
	signed := SignNodeChallenge(key, challenge)
	require.NoError(t, signed.Verify(challenge))
	require.Error(t, classical.Verify(challenge), "Ed25519 alone")
	// Who breaks Ed25519 can sign as key, but has to present a PQ key of its own.
	forged := NewNodeChallengeSig(key.Public(), signed.Signature(), SignNodeChallenge(other, challenge).PQ())
	require.Error(t, forged.Verify(challenge), "a PQ signature that names another node")
	public, secret := other.derivePQ()
	forged = NewNodeChallengeSig(key.Public(), signed.Signature(), utils.Some(PQNodeSig{Key: public, Sig: pqNodeScheme.Sign(secret, pqNodeMessage(key.Public(), challenge))}))
	require.NoError(t, forged.Verify(challenge), "without a pin any PQ key will do")
	setPins(map[NodePublicKey]PQNodeKeyHash{key.Public(): key.PQKeyHash()})
	require.NoError(t, signed.Verify(challenge))
	require.Error(t, forged.Verify(challenge), "another PQ key than the pinned one")

	text, err := key.PQKeyHash().MarshalText()
	require.NoError(t, err)
	var parsed PQNodeKeyHash
	require.NoError(t, parsed.UnmarshalText(text))
	require.Equal(t, key.PQKeyHash(), parsed)
	require.Error(t, parsed.UnmarshalText(text[2:]))
}
