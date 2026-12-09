package p2p

import (
	"testing"

	atypes "github.com/sei-protocol/sei-chain/sei-tendermint/autobahn/types"
	apb "github.com/sei-protocol/sei-chain/sei-tendermint/internal/autobahn/pb"
<<<<<<< HEAD
=======
	"github.com/sei-protocol/sei-chain/sei-tendermint/internal/p2p/giga"
>>>>>>> wen/validator-discovery-main
	"github.com/sei-protocol/sei-chain/sei-tendermint/internal/p2p/pb"
	"github.com/sei-protocol/sei-chain/sei-tendermint/libs/utils"
	"github.com/sei-protocol/sei-chain/sei-tendermint/libs/utils/require"
	tmtypes "github.com/sei-protocol/sei-chain/sei-tendermint/types"
)

func TestHandshakeMsgConv(t *testing.T) {
	rng := utils.TestRng()
	for range 5 {
		require.NoError(t, atypes.NodePublicKeyConv.Test(makeKey(rng).Public()))

		challenge := atypes.GetChallenge(rng)
		key := makeKey(rng)
		conv := handshakeMsgConv(challenge.SessionKey)
		msg := &handshakeMsg{
<<<<<<< HEAD
			NodeAuth: key.SignChallenge(challenge.SessionKey),
			SelfAddr: utils.Some(makeAddrFor(rng, tmtypes.NodeIDFromPubKey(key.Public()))),
=======
			NodeAuth: atypes.SignNodeChallenge(key, challenge.SessionKey),
			SelfAddr: utils.Some(makeAddrFor(rng, giga.NodeIDOf(key.Public()))),
>>>>>>> wen/validator-discovery-main
			PexAddrs: rng.GenSlice(makeAddr),
		}
		require.NoError(t, conv.Test(msg))
		msg.Giga = utils.Some(gigaHandshake{})
		require.NoError(t, conv.Test(msg))
		msg.Giga = utils.Some(gigaHandshake{Validator: utils.Some(validatorHandshake{auth: atypes.GenSigned(rng, challenge), EVMRPC: testEVMRPCURL()})})
		require.NoError(t, conv.Test(msg))
	}
}

func TestHandshakeMsgConvRejectsInvalidValidatorFields(t *testing.T) {
	rng := utils.TestRng()
	key := makeKey(rng)
	challenge := atypes.Challenge{}
	msg := &handshakeMsg{
<<<<<<< HEAD
		NodeAuth: key.SignChallenge(challenge.SessionKey),
=======
		NodeAuth: atypes.SignNodeChallenge(key, challenge.SessionKey),
>>>>>>> wen/validator-discovery-main
		Giga: utils.Some(gigaHandshake{
			Validator: utils.Some(validatorHandshake{auth: atypes.GenSigned(rng, challenge), EVMRPC: testEVMRPCURL()}),
		}),
	}
	for _, malform := range []func(*apb.SignedChallenge){
		func(p *apb.SignedChallenge) { p.Msg.SessionKey = p.Msg.SessionKey[:31] },
		func(p *apb.SignedChallenge) { p.Msg.SessionKey = append(p.Msg.SessionKey, 0) },
	} {
		p := handshakeMsgConv(challenge.SessionKey).Encode(msg)
		malform(p.Giga.Validator.Auth)
		_, err := handshakeMsgConv(challenge.SessionKey).Decode(p)
		require.Error(t, err)
	}
	for _, malform := range []func(*pb.ValidatorHandshake){
		func(p *pb.ValidatorHandshake) { p.EvmRpcUrl = new("http://peer.example:8545") },
		func(p *pb.ValidatorHandshake) { p.EvmRpcUrl = new("https://peer.example:8545") },
		func(p *pb.ValidatorHandshake) { p.EvmRpcUrl = new("file://localhost/rpc") },
		func(p *pb.ValidatorHandshake) { p.EvmRpcUrl = new("ws://") },
		func(p *pb.ValidatorHandshake) { p.EvmRpcUrl = new("ws://u:p@peer.example:8546") },
	} {
		p := handshakeMsgConv(challenge.SessionKey).Encode(msg)
		malform(p.Giga.Validator)
		_, err := handshakeMsgConv(challenge.SessionKey).Decode(p)
		require.Error(t, err)
	}
}

func TestHandshakeMsgConvBindsNodeAuthToLocalChallenge(t *testing.T) {
	rng := utils.TestRng()
	challenge := atypes.GetChallenge(rng).SessionKey
	msg := &handshakeMsg{NodeAuth: makeKey(rng).SignChallenge(challenge)}
	wire := handshakeMsgConv(challenge).Marshal(msg)
	got, err := handshakeMsgConv(challenge).Unmarshal(wire)
	require.NoError(t, err)
	require.Equal(t, challenge, got.NodeAuth.Challenge())
	require.NoError(t, got.NodeAuth.Verify())

	otherChallenge := challenge
	otherChallenge[0] ^= 1
	got, err = handshakeMsgConv(otherChallenge).Unmarshal(wire)
	require.NoError(t, err)
	require.Equal(t, otherChallenge, got.NodeAuth.Challenge())
	require.Error(t, got.NodeAuth.Verify())
}

func TestNodePublicKeyFromString(t *testing.T) {
	rng := utils.TestRng()
	key := makeKey(rng).Public()

	// Round-trip: String() -> FromString()
	s := key.String()
	parsed, err := atypes.NodePublicKeyFromString(s)
	require.NoError(t, err)
	require.Equal(t, key, parsed)

	// Round-trip: MarshalText -> UnmarshalText
	text, err := key.MarshalText()
	require.NoError(t, err)
	var unmarshaled atypes.NodePublicKey
	require.NoError(t, unmarshaled.UnmarshalText(text))
	require.Equal(t, key, unmarshaled)
}

func TestNodePublicKeyFromString_Invalid(t *testing.T) {
	// Missing prefix.
	_, err := atypes.NodePublicKeyFromString("ed25519:public:aabb")
	require.Error(t, err)

	// Wrong prefix.
	_, err = atypes.NodePublicKeyFromString("validator:ed25519:public:aabb")
	require.Error(t, err)

	// Bad hex after correct prefix.
	_, err = atypes.NodePublicKeyFromString("node:ed25519:public:not_hex")
	require.Error(t, err)

	// Empty string.
	_, err = atypes.NodePublicKeyFromString("")
	require.Error(t, err)
}
