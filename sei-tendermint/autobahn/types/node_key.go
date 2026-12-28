package types

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/cloudflare/circl/sign"

	"github.com/sei-protocol/sei-chain/sei-tendermint/autobahn/pqsig"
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

// pqNodeScheme is the scheme of nodes' PQ keys.
var pqNodeScheme = pqsig.MLDSA65

// PQNodeKeyHash is the SHA-256 of a node's encoded PQ public key.
type PQNodeKeyHash [sha256.Size]byte

// MarshalText implements the encoding.TextMarshaler interface.
func (h PQNodeKeyHash) MarshalText() ([]byte, error) { return hex.AppendEncode(nil, h[:]), nil }

// UnmarshalText implements the encoding.TextUnmarshaler interface.
func (h *PQNodeKeyHash) UnmarshalText(text []byte) error {
	raw, err := hex.DecodeString(string(text))
	if err != nil {
		return err
	}
	if len(raw) != len(h) {
		return fmt.Errorf("PQ node key hash: %d bytes, want %d", len(raw), len(h))
	}
	copy(h[:], raw)
	return nil
}

// derivePQ derives the node's PQ key from its Ed25519 seed.
func (k NodeSecretKey) derivePQ() (public []byte, secret sign.PrivateKey) {
	seed := sha256.Sum256(append([]byte("sei_giga_pq_node_seed"), k.key.SecretBytes()[:32]...))
	pk, sk := pqNodeScheme.DeriveKey(seed[:])
	return utils.OrPanic1(pk.MarshalBinary()), sk
}

// PQKeyHash returns what peers pin to authenticate the node by its PQ key.
func (k NodeSecretKey) PQKeyHash() PQNodeKeyHash {
	public, _ := k.derivePQ()
	return sha256.Sum256(public)
}

// pqNodeMessage returns what a node's PQ key signs to authenticate it as key in a session.
func pqNodeMessage(key NodePublicKey, sessionKey SessionKey) []byte {
	digest := sha256.Sum256(slices.Concat([]byte("sei_giga_pq_node_auth"), key.Bytes(), sessionKey[:]))
	return digest[:]
}

// PQNodeSig is a node's encoded PQ public key and its signature over a session.
type PQNodeSig struct {
	Key []byte
	Sig []byte
}

// NodeChallengeSig is a signature by a node's p2p key over a connection's SessionKey, and on a chain with a PQ
// committee also one by the node's PQ key.
type NodeChallengeSig struct {
	utils.ReadOnly
	key NodePublicKey
	sig ed25519.Signature
	pq  utils.Option[PQNodeSig]
}

// NewNodeChallengeSig returns the signature of key over a session key, as received on the wire.
func NewNodeChallengeSig(key NodePublicKey, sig ed25519.Signature, pq utils.Option[PQNodeSig]) NodeChallengeSig {
	return NodeChallengeSig{key: key, sig: sig, pq: pq}
}

// SignNodeChallenge signs the session key with the node key.
func SignNodeChallenge(k NodeSecretKey, sessionKey SessionKey) NodeChallengeSig {
	// Challenge signatures omit a domain separation tag (DST) for compatibility with sei-v2.
	s := NodeChallengeSig{key: k.Public(), sig: k.key.Sign(sessionKey[:])}
	if committee.Load() != nil {
		public, secret := k.derivePQ()
		s.pq = utils.Some(PQNodeSig{Key: public, Sig: pqNodeScheme.Sign(secret, pqNodeMessage(s.key, sessionKey))})
	}
	return s
}

// Key returns the public key that produced the signature.
func (s NodeChallengeSig) Key() NodePublicKey { return s.key }

// Signature returns the signature bytes.
func (s NodeChallengeSig) Signature() ed25519.Signature { return s.sig }

// PQ returns the signature by the node's PQ key, if it has one.
func (s NodeChallengeSig) PQ() utils.Option[PQNodeSig] { return s.pq }

// Verify checks that the signature is by Key over sessionKey. On a chain with a PQ committee it also requires a
// signature by the node's PQ key, which must be the pinned one if Key has a pin.
func (s NodeChallengeSig) Verify(sessionKey SessionKey) error {
	if err := s.key.key.Verify(sessionKey[:], s.sig); err != nil {
		return err
	}
	c := committee.Load()
	if c == nil {
		return nil
	}
	pq, ok := s.pq.Get()
	if !ok {
		return fmt.Errorf("%v sent no PQ signature", s.key)
	}
	if pin, ok := c.nodeKeys[s.key]; ok && pin != sha256.Sum256(pq.Key) {
		return fmt.Errorf("%v has another PQ key than the pinned one", s.key)
	}
	key, err := pqNodeScheme.UnmarshalBinaryPublicKey(pq.Key)
	if err != nil {
		return fmt.Errorf("PQ key of %v: %w", s.key, err)
	}
	if len(pq.Sig) != pqNodeScheme.SignatureSize() || !pqNodeScheme.Verify(key, pqNodeMessage(s.key, sessionKey), pq.Sig) {
		return fmt.Errorf("%v: %w", s.key, errPQSignature)
	}
	return nil
}
