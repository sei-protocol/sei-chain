package types

import (
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"fmt"
	"sync/atomic"

	"github.com/cloudflare/circl/sign"
	"github.com/ethereum/go-ethereum/crypto"

	"github.com/sei-protocol/sei-chain/sei-tendermint/autobahn/pqsig"
	"github.com/sei-protocol/sei-chain/sei-tendermint/crypto/ed25519"
	"github.com/sei-protocol/sei-chain/sei-tendermint/internal/autobahn/pb"
	"github.com/sei-protocol/sei-chain/sei-tendermint/internal/hashable"
)

// pqSignKind is SIP-5's AUTH_KIND_VAL_SIGN.
const pqSignKind = 0x05

var (
	// pqAuthPrefix is SIP-5's SIP5_AUTH_PREFIX.
	pqAuthPrefix = append(append([]byte{0x19, 0x00}, make([]byte, 20)...), "SEI_SIP_5_AUTH_V1"...)

	errNotPQSignature = errors.New("not a signature of the committee's PQ scheme")
	errPQSignature    = errors.New("invalid PQ signature")
)

// pqCommittee is the PQ keys that validators sign with on one chain, all of one scheme.
type pqCommittee struct {
	evmChainID uint64
	scheme     *pqsig.Scheme
	keys       map[PublicKey]sign.PublicKey
}

// committee is what SetPQCommittee set.
var committee atomic.Pointer[pqCommittee]

// SetPQCommittee makes this process sign validator messages with a PQ scheme in place of Ed25519, and accept only
// signatures of keys, the validators' encoded public keys of that scheme. Every node of the chain must set the same keys,
// before it signs or verifies anything. Empty keys restore Ed25519.
func SetPQCommittee(evmChainID uint64, keys map[PublicKey][]byte) error {
	if len(keys) == 0 {
		committee.Store(nil)
		return nil
	}
	c := &pqCommittee{evmChainID: evmChainID, keys: make(map[PublicKey]sign.PublicKey, len(keys))}
	owners := make(map[string]PublicKey, len(keys))
	for validator, raw := range keys {
		scheme, err := pqsig.OfKey(raw)
		if err != nil {
			return fmt.Errorf("PQ key of %s: %w", validator, err)
		}
		if c.scheme != nil && c.scheme != scheme {
			return fmt.Errorf("the validators have PQ keys of both %s and %s", c.scheme.Name(), scheme.Name())
		}
		c.scheme = scheme
		key, err := scheme.UnmarshalBinaryPublicKey(raw)
		if err != nil {
			return fmt.Errorf("PQ key of %s: %w", validator, err)
		}
		if owner, ok := owners[string(raw)]; ok {
			return fmt.Errorf("%s and %s have the same PQ key", owner, validator)
		}
		owners[string(raw)], c.keys[validator] = validator, key
	}
	committee.Store(c)
	return nil
}

// derivePQKeys derives a validator's key of each PQ scheme from its Ed25519 seed, as Axion does. Breaking Ed25519
// reveals the scalar hashed from the seed, never the seed.
func derivePQKeys(key ed25519.SecretKey) map[uint8]sign.PrivateKey {
	seed := sha256.Sum256(append([]byte("sei_giga_pq_hot_seed"), key.SecretBytes()[:32]...))
	keys := make(map[uint8]sign.PrivateKey, len(pqsig.Schemes))
	for _, scheme := range pqsig.Schemes {
		_, keys[scheme.ID] = scheme.DeriveKey(seed[:])
	}
	return keys
}

// PQPublicKey returns the encoded public key of the validator for scheme.
func (k SecretKey) PQPublicKey(scheme *pqsig.Scheme) []byte {
	raw, err := k.pq[scheme.ID].Public().(sign.PublicKey).MarshalBinary()
	if err != nil {
		panic(fmt.Sprintf("encode the validator PQ key: %v", err))
	}
	return raw
}

// CheckPQCommittee fails when the committee knows the validator by another PQ key than k signs with.
func (k SecretKey) CheckPQCommittee() error {
	c := committee.Load()
	if c == nil {
		return nil
	}
	if key, ok := c.keys[k.Public()]; ok && !key.Equal(k.pq[c.scheme.ID].Public().(sign.PublicKey)) {
		return fmt.Errorf("the PQ certificate of %s is not for the key this node signs with", k.Public())
	}
	return nil
}

// signMessage returns SIP-5's validator_sign_message of the canonical encoding of msg.
func (c *pqCommittee) signMessage(msg *pb.Msg) (digest [32]byte) {
	hashable.WithCanonical(msg, func(encoded []byte) {
		var chainID [8]byte
		binary.BigEndian.PutUint64(chainID[:], c.evmChainID)
		size := uint64(len(chainID) + len(encoded))
		field := rlpHeader(0x80, size)
		h := crypto.NewKeccakState()
		for _, part := range [][]byte{
			pqAuthPrefix, {pqSignKind}, rlpHeader(0xc0, uint64(len(field))+size), field, chainID[:], encoded,
		} {
			_, _ = h.Write(part)
		}
		_, _ = h.Read(digest[:])
	})
	return digest
}

// rlpHeader returns the RLP header of a payload of size bytes: a list for base 0xc0, a string for base 0x80.
func rlpHeader(base byte, size uint64) []byte {
	if size < 56 {
		return []byte{base + byte(size)}
	}
	length := binary.BigEndian.AppendUint64(nil, size)
	for length[0] == 0 {
		length = length[1:]
	}
	return append([]byte{base + 55 + byte(len(length))}, length...) //nolint:gosec // at most 8.
}

func (c *pqCommittee) verify(validator PublicKey, message [32]byte, sig []byte) error {
	if len(sig) != c.scheme.SignatureSize() {
		return errNotPQSignature
	}
	key, ok := c.keys[validator]
	if !ok {
		return fmt.Errorf("no PQ key for %s", validator)
	}
	if !c.scheme.Verify(key, message[:], sig) {
		return errPQSignature
	}
	return nil
}
