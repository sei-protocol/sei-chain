package p2p

import (
	"crypto/ed25519"
	"slices"
	"strings"
	"testing"

	atypes "github.com/sei-protocol/sei-chain/sei-tendermint/autobahn/types"
	apb "github.com/sei-protocol/sei-chain/sei-tendermint/internal/autobahn/pb"
	"github.com/sei-protocol/sei-chain/sei-tendermint/internal/p2p/pb"
	"github.com/sei-protocol/sei-chain/sei-tendermint/libs/utils"
	"github.com/sei-protocol/sei-chain/sei-tendermint/libs/utils/require"
	cryptopb "github.com/sei-protocol/sei-chain/sei-tendermint/proto/tendermint/crypto"
	privvalpb "github.com/sei-protocol/sei-chain/sei-tendermint/proto/tendermint/privval"
	tmtypes "github.com/sei-protocol/sei-chain/sei-tendermint/types"
)

func TestHandshakeMsgConv(t *testing.T) {
	rng := utils.TestRng()
	for range 5 {
		require.NoError(t, atypes.NodePublicKeyConv.Test(makeKey(rng).Public()))

		challenge := atypes.GetChallenge(rng)
		key := makeKey(rng)
		conv := handshakeMsgConv
		msg := &handshakeMsg{
			NodeAuth: atypes.SignNodeChallenge(key, challenge.SessionKey),
			SelfAddr: utils.Some(makeAddrFor(rng, tmtypes.NodeIDFromPubKey(key.Public()))),
			PexAddrs: rng.GenSlice(makeAddr),
		}
		require.NoError(t, conv.Test(msg))
		msg.Giga = utils.Some(gigaHandshake{})
		require.NoError(t, conv.Test(msg))
		msg.Giga = utils.Some(gigaHandshake{Validator: utils.Some(validatorHandshake{auth: atypes.GenSigned(rng, challenge), EVMRPC: testEVMRPCURL()})})
		require.NoError(t, conv.Test(msg))
	}
}

func TestHandshakeMsgConvLegacyNodeAuth(t *testing.T) {
	rng := utils.TestRng()
	challenge := atypes.GetChallenge(rng).SessionKey
	auth := atypes.SignNodeChallenge(makeKey(rng), challenge)
	legacy := &privvalpb.AuthSigMessage{
		PubKey: cryptopb.PublicKey{Sum: &cryptopb.PublicKey_Ed25519{Ed25519: auth.Key().Bytes()}},
		Sig:    auth.Signature().Bytes(),
	}
	wire, err := legacy.Marshal()
	require.NoError(t, err)
	msg, err := handshakeMsgConv.Unmarshal(wire)
	require.NoError(t, err)
	require.Equal(t, auth.Key(), msg.NodeAuth.Key())
	require.NoError(t, msg.NodeAuth.Verify(challenge))

	var decoded privvalpb.AuthSigMessage
	require.NoError(t, decoded.Unmarshal(handshakeMsgConv.Marshal(msg)))
	require.Equal(t, legacy.PubKey.GetEd25519(), decoded.PubKey.GetEd25519())
	require.Equal(t, legacy.Sig, decoded.Sig)
}

func TestHandshakeMsgConvRejectsInvalidValidatorFields(t *testing.T) {
	rng := utils.TestRng()
	key := makeKey(rng)
	challenge := atypes.Challenge{}
	msg := &handshakeMsg{
		NodeAuth: atypes.SignNodeChallenge(key, challenge.SessionKey),
		Giga: utils.Some(gigaHandshake{
			Validator: utils.Some(validatorHandshake{auth: atypes.GenSigned(rng, challenge), EVMRPC: testEVMRPCURL()}),
		}),
	}
	for _, malform := range []func(*apb.SignedChallenge){
		func(p *apb.SignedChallenge) { p.Msg.SessionKey = p.Msg.SessionKey[:31] },
		func(p *apb.SignedChallenge) { p.Msg.SessionKey = append(p.Msg.SessionKey, 0) },
	} {
		p := handshakeMsgConv.Encode(msg)
		malform(p.Giga.Validator.Auth)
		_, err := handshakeMsgConv.Decode(p)
		require.Error(t, err)
	}
	for _, malform := range []func(*pb.ValidatorHandshake){
		func(p *pb.ValidatorHandshake) { p.EvmRpcUrl = new("http://peer.example:8545") },
		func(p *pb.ValidatorHandshake) { p.EvmRpcUrl = new("https://peer.example:8545") },
		func(p *pb.ValidatorHandshake) { p.EvmRpcUrl = new("file://localhost/rpc") },
		func(p *pb.ValidatorHandshake) { p.EvmRpcUrl = new("ws://") },
		func(p *pb.ValidatorHandshake) { p.EvmRpcUrl = new("ws://u:p@peer.example:8546") },
	} {
		p := handshakeMsgConv.Encode(msg)
		malform(p.Giga.Validator)
		_, err := handshakeMsgConv.Decode(p)
		require.Error(t, err)
	}
}

func TestHandshakeMsgConvRejectsAGigaPartWithoutChainID(t *testing.T) {
	rng := utils.TestRng()
	key := makeKey(rng)
	msg := &handshakeMsg{
		NodeAuth: atypes.SignNodeChallenge(key, atypes.GetChallenge(rng).SessionKey),
		Giga:     utils.Some(gigaHandshake{ChainID: atypes.TestChainID}),
	}
	p := handshakeMsgConv.Encode(msg)
	p.Giga.ChainId = nil
	_, err := handshakeMsgConv.Decode(p)
	require.Error(t, err)
}

func TestHandshakeMsgConvVerifiesNodeAuthAgainstLocalChallenge(t *testing.T) {
	rng := utils.TestRng()
	challenge := atypes.GetChallenge(rng).SessionKey
	msg := &handshakeMsg{NodeAuth: atypes.SignNodeChallenge(makeKey(rng), challenge)}
	wire := handshakeMsgConv.Marshal(msg)
	got, err := handshakeMsgConv.Unmarshal(wire)
	require.NoError(t, err)
	require.NoError(t, got.NodeAuth.Verify(challenge))

	otherChallenge := challenge
	otherChallenge[0] ^= 1
	require.Error(t, got.NodeAuth.Verify(otherChallenge))
}

func TestHandshakeMsgConvRejectsInvalidNodeSignature(t *testing.T) {
	rng := utils.TestRng()
	challenge := atypes.GetChallenge(rng).SessionKey
	msg := &handshakeMsg{NodeAuth: atypes.SignNodeChallenge(makeKey(rng), challenge)}
	for _, size := range []int{0, ed25519.SignatureSize - 1, ed25519.SignatureSize + 1} {
		raw := handshakeMsgConv.Encode(msg)
		raw.NodeAuthSig = make([]byte, size)
		_, err := handshakeMsgConv.Decode(raw)
		require.Error(t, err)
	}
}

func TestHandshakeMsgConvRejectsInvalidSelfAddr(t *testing.T) {
	rng := utils.TestRng()
	key := makeKey(rng)
	self := makeAddrFor(rng, tmtypes.NodeIDFromPubKey(key.Public()))
	self.HostPort.Hostname = strings.Repeat("h", 254)
	msg := &handshakeMsg{
		NodeAuth: atypes.SignNodeChallenge(key, atypes.GetChallenge(rng).SessionKey),
		SelfAddr: utils.Some(self),
	}
	_, err := handshakeMsgConv.Decode(handshakeMsgConv.Encode(msg))
	require.Error(t, err)
}

func TestHandshakeMsgConvRejectsTooManyPexAddrs(t *testing.T) {
	rng := utils.TestRng()
	msg := &handshakeMsg{NodeAuth: atypes.SignNodeChallenge(makeKey(rng), atypes.GetChallenge(rng).SessionKey)}
	raw := handshakeMsgConv.Encode(msg)
	// Invalid entries still count towards the message's address budget.
	raw.PexAddrs = slices.Repeat([]string{"invalid"}, MaxPexAddrs+1)
	_, err := handshakeMsgConv.Decode(raw)
	require.Error(t, err)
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
