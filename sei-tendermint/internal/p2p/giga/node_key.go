package giga

import (
	"fmt"

	atypes "github.com/sei-protocol/sei-chain/sei-tendermint/autobahn/types"
	"github.com/sei-protocol/sei-chain/sei-tendermint/crypto/ed25519"
	"github.com/sei-protocol/sei-chain/sei-tendermint/internal/p2p/conn"
	p2ppb "github.com/sei-protocol/sei-chain/sei-tendermint/internal/p2p/pb"
	"github.com/sei-protocol/sei-chain/sei-tendermint/internal/protoutils"
	"github.com/sei-protocol/sei-chain/sei-tendermint/libs/utils"
	"github.com/sei-protocol/sei-chain/sei-tendermint/types"
)

// NodeChallengeSig is a signature by a node's p2p key over a connection challenge.
type NodeChallengeSig struct {
	utils.ReadOnly
	key atypes.NodePublicKey
	sig ed25519.Signature
}

// NewNodeChallengeSig returns the signature of key over a challenge, as received on the wire.
func NewNodeChallengeSig(key atypes.NodePublicKey, sig ed25519.Signature) NodeChallengeSig {
	return NodeChallengeSig{key: key, sig: sig}
}

// SignChallenge signs challenge with the node key.
func SignChallenge(k atypes.NodeSecretKey, challenge conn.Challenge) NodeChallengeSig {
	return NodeChallengeSig{key: k.Public(), sig: ed25519.SecretKey(k).Sign(challenge[:])}
}

// Key returns the public key that produced the signature.
func (s NodeChallengeSig) Key() atypes.NodePublicKey { return s.key }

// Signature returns the signature bytes.
func (s NodeChallengeSig) Signature() ed25519.Signature { return s.sig }

// Verify checks that the signature is by Key over challenge.
func (s NodeChallengeSig) Verify(challenge conn.Challenge) error {
	return ed25519.PublicKey(s.key).Verify(challenge[:], s.sig)
}

// NodeIDOf returns the peer ID derived from the public key.
func NodeIDOf(k atypes.NodePublicKey) types.NodeID {
	return types.NodeIDFromPubKey(ed25519.PublicKey(k))
}

// NodePublicKeyConv is the protobuf converter for NodePublicKey.
var NodePublicKeyConv = protoutils.Conv[atypes.NodePublicKey, *p2ppb.NodePublicKey]{
	Encode: func(k atypes.NodePublicKey) *p2ppb.NodePublicKey {
		return &p2ppb.NodePublicKey{Ed25519: k.Bytes()}
	},
	Decode: func(p *p2ppb.NodePublicKey) (atypes.NodePublicKey, error) {
		k, err := ed25519.PublicKeyFromBytes(p.Ed25519)
		if err != nil {
			return atypes.NodePublicKey{}, fmt.Errorf("ed25519: %w", err)
		}
		return atypes.NodePublicKey(k), nil
	},
}
