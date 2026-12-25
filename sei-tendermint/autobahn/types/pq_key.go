package types

import (
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"fmt"
	"sync/atomic"

	"github.com/cloudflare/circl/sign/mldsa/mldsa44"
	"github.com/ethereum/go-ethereum/crypto"

	"github.com/sei-protocol/sei-chain/sei-tendermint/crypto/ed25519"
	"github.com/sei-protocol/sei-chain/sei-tendermint/internal/autobahn/pb"
	"github.com/sei-protocol/sei-chain/sei-tendermint/internal/hashable"
)

// pqSignKind is SIP-5's AUTH_KIND_VAL_SIGN.
const pqSignKind = 0x05

var (
	// pqContext is SIP-5's ML-DSA context.
	pqContext = []byte("SEI_SIP_5_V1")
	// pqAuthPrefix is SIP-5's SIP5_AUTH_PREFIX.
	pqAuthPrefix = append(append([]byte{0x19, 0x00}, make([]byte, 20)...), "SEI_SIP_5_AUTH_V1"...)

	errNotPQSignature = errors.New("the committee signs with ML-DSA-44 only")
	errPQSignature    = errors.New("invalid PQ signature")
)

// pqCommittee is the PQ keys that validators sign with on one chain.
type pqCommittee struct {
	evmChainID uint64
	keys       map[PublicKey]*mldsa44.PublicKey
}

// committee is what SetPQCommittee set.
var committee atomic.Pointer[pqCommittee]

// SetPQCommittee makes this process sign validator messages with ML-DSA-44 in place of Ed25519, and accept only
// signatures of keys, the validators' encoded ML-DSA-44 keys. Every node of the chain must set the same keys,
// before it signs or verifies anything. Empty keys restore Ed25519.
func SetPQCommittee(evmChainID uint64, keys map[PublicKey][]byte) error {
	if len(keys) == 0 {
		committee.Store(nil)
		return nil
	}
	c := &pqCommittee{evmChainID: evmChainID, keys: make(map[PublicKey]*mldsa44.PublicKey, len(keys))}
	owners := make(map[string]PublicKey, len(keys))
	for validator, raw := range keys {
		key := new(mldsa44.PublicKey)
		if err := key.UnmarshalBinary(raw); err != nil {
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

// derivePQKey derives a validator's ML-DSA-44 key from its Ed25519 seed, as Axion does. Breaking Ed25519 reveals
// the scalar hashed from the seed, never the seed.
func derivePQKey(key ed25519.SecretKey) *mldsa44.PrivateKey {
	seed := sha256.Sum256(append([]byte("sei_giga_pq_hot_seed"), key.SecretBytes()[:32]...))
	_, sk := mldsa44.NewKeyFromSeed(&seed)
	return sk
}

// PQPublicKey returns the encoded ML-DSA-44 public key of the validator.
func (k SecretKey) PQPublicKey() []byte {
	raw, err := k.pq.Public().(*mldsa44.PublicKey).MarshalBinary()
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
	if key, ok := c.keys[k.Public()]; ok && !key.Equal(k.pq.Public()) {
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

func (c *pqCommittee) sign(key *mldsa44.PrivateKey, message [32]byte) []byte {
	sig := make([]byte, mldsa44.SignatureSize)
	if err := mldsa44.SignTo(key, message[:], pqContext, false, sig); err != nil {
		panic(fmt.Sprintf("sign with the validator PQ key: %v", err))
	}
	return sig
}

func (c *pqCommittee) verify(validator PublicKey, message [32]byte, sig []byte) error {
	if len(sig) != mldsa44.SignatureSize {
		return errNotPQSignature
	}
	key, ok := c.keys[validator]
	if !ok {
		return fmt.Errorf("no PQ key for %s", validator)
	}
	if !mldsa44.Verify(key, message[:], pqContext, sig) {
		return errPQSignature
	}
	return nil
}
