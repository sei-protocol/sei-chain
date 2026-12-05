package giga

import (
	"errors"
	"fmt"
	"strings"

	"github.com/sei-protocol/sei-chain/sei-tendermint/crypto/ed25519"
	"github.com/sei-protocol/sei-chain/sei-tendermint/internal/p2p/conn"
	p2ppb "github.com/sei-protocol/sei-chain/sei-tendermint/internal/p2p/pb"
	"github.com/sei-protocol/sei-chain/sei-tendermint/internal/protoutils"
	"github.com/sei-protocol/sei-chain/sei-tendermint/libs/utils"
	"github.com/sei-protocol/sei-chain/sei-tendermint/types"
)

// NodeSecretKey is the secret key of a node's p2p identity.
type NodeSecretKey ed25519.SecretKey

// NodePublicKey is the public key of a node's p2p identity.
type NodePublicKey ed25519.PublicKey

// NodePublicKeyFromString parses a NodePublicKey from its string representation ("node:ed25519:public:hex").
func NodePublicKeyFromString(s string) (NodePublicKey, error) {
	s2 := strings.TrimPrefix(s, "node:")
	if s == s2 {
		return NodePublicKey{}, errors.New("bad prefix")
	}
	k, err := ed25519.PublicKeyFromString(s2)
	if err != nil {
		return NodePublicKey{}, err
	}
	return NodePublicKey(k), nil
}

func (k NodePublicKey) String() string   { return fmt.Sprintf("node:%v", ed25519.PublicKey(k).String()) }
func (k NodePublicKey) GoString() string { return k.String() }

// MarshalText implements the encoding.TextMarshaler interface.
func (k NodePublicKey) MarshalText() ([]byte, error) {
	return []byte(k.String()), nil
}

// UnmarshalText implements the encoding.TextUnmarshaler interface.
func (k *NodePublicKey) UnmarshalText(b []byte) error {
	x, err := NodePublicKeyFromString(string(b))
	if err != nil {
		return err
	}
	*k = x
	return nil
}

func (k NodeSecretKey) String() string   { return fmt.Sprintf("<secret of %v>", k.Public().String()) }
func (k NodeSecretKey) GoString() string { return k.String() }

// NodeChallengeSig is a signature by a node's p2p key over a connection challenge.
type NodeChallengeSig struct {
	utils.ReadOnly
	key NodePublicKey
	sig ed25519.Signature
}

// NewNodeChallengeSig returns the signature of key over a challenge, as received on the wire.
func NewNodeChallengeSig(key NodePublicKey, sig ed25519.Signature) NodeChallengeSig {
	return NodeChallengeSig{key: key, sig: sig}
}

func (k NodePublicKey) Bytes() []byte         { return ed25519.PublicKey(k).Bytes() }
func (k NodeSecretKey) Public() NodePublicKey { return NodePublicKey(ed25519.SecretKey(k).Public()) }

// SignChallenge signs challenge with the node key.
func (k NodeSecretKey) SignChallenge(challenge conn.Challenge) NodeChallengeSig {
	return NodeChallengeSig{key: k.Public(), sig: ed25519.SecretKey(k).Sign(challenge[:])}
}

// Key returns the public key that produced the signature.
func (s NodeChallengeSig) Key() NodePublicKey { return s.key }

// Signature returns the signature bytes.
func (s NodeChallengeSig) Signature() ed25519.Signature { return s.sig }

// Verify checks that the signature is by Key over challenge.
func (s NodeChallengeSig) Verify(challenge conn.Challenge) error {
	return ed25519.PublicKey(s.key).Verify(challenge[:], s.sig)
}

// NodeID returns the peer ID derived from the public key.
func (k NodePublicKey) NodeID() types.NodeID {
	return types.NodeIDFromPubKey(ed25519.PublicKey(k))
}

// NodePublicKeyConv is the protobuf converter for NodePublicKey.
var NodePublicKeyConv = protoutils.Conv[NodePublicKey, *p2ppb.NodePublicKey]{
	Encode: func(k NodePublicKey) *p2ppb.NodePublicKey {
		return &p2ppb.NodePublicKey{Ed25519: k.Bytes()}
	},
	Decode: func(p *p2ppb.NodePublicKey) (NodePublicKey, error) {
		k, err := ed25519.PublicKeyFromBytes(p.Ed25519)
		if err != nil {
			return NodePublicKey{}, fmt.Errorf("ed25519: %w", err)
		}
		return NodePublicKey(k), nil
	},
}
