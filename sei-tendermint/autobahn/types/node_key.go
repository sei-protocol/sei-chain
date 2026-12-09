package types

import (
	"errors"
	"fmt"
	"strings"

	"github.com/sei-protocol/sei-chain/sei-tendermint/crypto/ed25519"
	"github.com/sei-protocol/sei-chain/sei-tendermint/internal/autobahn/pb"
	"github.com/sei-protocol/sei-chain/sei-tendermint/internal/protoutils"
	"github.com/sei-protocol/sei-chain/sei-tendermint/libs/utils"
)

// NodeSecretKey is the secret key of a node's p2p identity.
type NodeSecretKey struct{ key ed25519.SecretKey }

// NodeSecretKeyFromED25519 constructs a node secret key from an Ed25519 secret key.
func NodeSecretKeyFromED25519(key ed25519.SecretKey) NodeSecretKey {
	return NodeSecretKey{key: key}
}

// NodePublicKey is the public key of a node's p2p identity.
// nolint:recvcheck
type NodePublicKey struct {
	utils.ReadOnly
	key ed25519.PublicKey
}

// ED25519 returns the underlying Ed25519 public key.
func (k NodePublicKey) ED25519() ed25519.PublicKey { return k.key }

// NodePublicKeyFromBytes constructs a node public key from bytes.
func NodePublicKeyFromBytes(b []byte) (NodePublicKey, error) {
	key, err := ed25519.PublicKeyFromBytes(b)
	if err != nil {
		return NodePublicKey{}, err
	}
	return NodePublicKey{key: key}, nil
}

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
	return NodePublicKey{key: k}, nil
}

func (k NodePublicKey) String() string   { return fmt.Sprintf("node:%v", k.key.String()) }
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

// Bytes returns the raw public key bytes.
func (k NodePublicKey) Bytes() []byte { return k.key.Bytes() }

// Public returns the public key of the node secret key.
func (k NodeSecretKey) Public() NodePublicKey { return NodePublicKey{key: k.key.Public()} }

// NodePublicKeyConv is the protobuf converter for NodePublicKey.
var NodePublicKeyConv = protoutils.Conv[NodePublicKey, *pb.NodePublicKey]{
	Encode: func(k NodePublicKey) *pb.NodePublicKey {
		return &pb.NodePublicKey{Ed25519: k.Bytes()}
	},
	Decode: func(p *pb.NodePublicKey) (NodePublicKey, error) {
		k, err := NodePublicKeyFromBytes(p.Ed25519)
		if err != nil {
			return NodePublicKey{}, fmt.Errorf("ed25519: %w", err)
		}
		return k, nil
	},
}

// NodeChallengeSig is a signature by a node's p2p key over a connection's SessionKey.
type NodeChallengeSig struct {
	utils.ReadOnly
	key NodePublicKey
	sig ed25519.Signature
}

// NewNodeChallengeSig returns the signature of key over a session key, as received on the wire.
func NewNodeChallengeSig(key NodePublicKey, sig ed25519.Signature) NodeChallengeSig {
	return NodeChallengeSig{key: key, sig: sig}
}

// SignNodeChallenge signs the session key with the node key.
func SignNodeChallenge(k NodeSecretKey, sessionKey SessionKey) NodeChallengeSig {
	// Challenge signatures omit a domain separation tag (DST) for compatibility with sei-v2.
	return NodeChallengeSig{key: k.Public(), sig: k.key.Sign(sessionKey[:])}
}

// Key returns the public key that produced the signature.
func (s NodeChallengeSig) Key() NodePublicKey { return s.key }

// Signature returns the signature bytes.
func (s NodeChallengeSig) Signature() ed25519.Signature { return s.sig }

// Verify checks that the signature is by Key over sessionKey.
func (s NodeChallengeSig) Verify(sessionKey SessionKey) error {
	return s.key.key.Verify(sessionKey[:], s.sig)
}
