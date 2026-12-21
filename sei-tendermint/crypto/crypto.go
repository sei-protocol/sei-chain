package crypto

import (
	"crypto/sha256"

	ed25519 "github.com/sei-protocol/sei-chain/sei-tendermint/crypto/ed25519"
	"github.com/sei-protocol/sei-chain/sei-tendermint/libs/bytes"
	"github.com/sei-protocol/sei-chain/sei-tendermint/libs/utils"
)

const (
	// HashSize is the size in bytes of an AddressHash.
	HashSize = sha256.Size

	// AddressSize is the size of a pubkey address.
	AddressSize = 20
)

// An address is a []byte, but hex-encoded even in JSON.
// []byte leaves us the option to change the address length.
// Use an alias so Unmarshal methods (with ptr receivers) are available too.
type Address = bytes.HexBytes

// AddressHash computes a truncated SHA-256 hash of bz for use as
// a peer address.
//
// See: https://docs.tendermint.com/master/spec/core/data_structures.html#address
func AddressHash(bz []byte) Address {
	h := sha256.Sum256(bz)
	return Address(h[:AddressSize])
}

type Hash [sha256.Size]byte

func (h Hash) Bytes() bytes.HexBytes {
	return bytes.HexBytes(h[:])
}

// Checksum returns the SHA256 of the bz.
func Checksum(bz []byte) Hash { return Hash(sha256.Sum256(bz)) }

// BatchVerifier verifies many signatures at once. It batches ed25519
// signatures and verifies those of other schemes one by one.
type BatchVerifier struct {
	ed    *ed25519.BatchVerifier
	edIdx []int
	rest  []batchEntry
	n     int
}

type batchEntry struct {
	idx int
	key PubKey
	msg []byte
	sig Sig
}

func NewBatchVerifier() *BatchVerifier {
	return &BatchVerifier{ed: ed25519.NewBatchVerifier()}
}

// Add queues sig over msg by key for verification.
func (b *BatchVerifier) Add(key PubKey, msg []byte, sig Sig) {
	defer func() { b.n++ }()
	if k, ok := key.Ed25519(); ok {
		if s, ok := sig.inner().(ed25519.Signature); ok {
			b.ed.Add(k, msg, s)
			b.edIdx = append(b.edIdx, b.n)
			return
		}
	}
	b.rest = append(b.rest, batchEntry{idx: b.n, key: key, msg: msg, sig: sig})
}

// Verify verifies every queued signature. If any is invalid, it returns
// ErrBadSig with the index of the first invalid one, in the order added.
func (b *BatchVerifier) Verify() error {
	first := -1
	if len(b.edIdx) > 0 {
		if err := b.ed.Verify(); err != nil {
			first = b.edIdx[utils.ErrorAs[ErrBadSig](err).OrPanic("unexpected error type").Idx]
		}
	}
	for _, e := range b.rest {
		if first >= 0 && e.idx > first {
			break
		}
		if e.key.Verify(e.msg, e.sig) != nil {
			first = e.idx
			break
		}
	}
	if first >= 0 {
		return ErrBadSig{Idx: first}
	}
	return nil
}
