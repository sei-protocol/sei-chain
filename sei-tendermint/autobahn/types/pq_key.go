package types

import (
	"crypto/hkdf"
	"crypto/sha256"
	"errors"
	"fmt"
	"sync/atomic"

	"github.com/cloudflare/circl/sign/mldsa/mldsa44"

	"github.com/sei-protocol/sei-chain/sei-tendermint/crypto/ed25519"
)

const (
	edSignatureSize     = 64
	hybridSignatureSize = edSignatureSize + mldsa44.SignatureSize
)

var (
	pqSignatureContext = []byte("sei_giga_autobahn_pq")

	errNoPQSignature = errors.New("missing PQ signature")
	errPQSignature   = errors.New("invalid PQ signature")
)

// validatorPQKeys is what SetValidatorPQKeys set.
var validatorPQKeys atomic.Pointer[map[PublicKey]*mldsa44.PublicKey]

// SetValidatorPQKeys makes this process sign validator messages with ML-DSA-44 beside Ed25519, and accept only
// messages that keys, the validators' encoded PQ keys, verify both ways. Every node of the chain must set the
// same keys, before it signs or verifies anything. An empty keys leaves Ed25519 alone.
func SetValidatorPQKeys(keys map[PublicKey][]byte) error {
	if len(keys) == 0 {
		validatorPQKeys.Store(nil)
		return nil
	}
	parsed := make(map[PublicKey]*mldsa44.PublicKey, len(keys))
	for validator, raw := range keys {
		key := new(mldsa44.PublicKey)
		if err := key.UnmarshalBinary(raw); err != nil {
			return fmt.Errorf("PQ key of %s: %w", validator, err)
		}
		parsed[validator] = key
	}
	validatorPQKeys.Store(&parsed)
	return nil
}

// derivePQKey derives a validator's ML-DSA-44 key from its Ed25519 seed. Breaking Ed25519 reveals the scalar
// hashed from the seed, never the seed.
func derivePQKey(key ed25519.SecretKey) *mldsa44.PrivateKey {
	seed, err := hkdf.Key(sha256.New, key.SecretBytes()[:32], nil, "sei_giga_validator_ml_dsa_44", mldsa44.SeedSize)
	if err != nil {
		panic(fmt.Sprintf("derive the validator PQ key: %v", err))
	}
	_, sk := mldsa44.NewKeyFromSeed((*[mldsa44.SeedSize]byte)(seed))
	return sk
}

// PQPublicKey returns the encoded ML-DSA-44 public key of the validator, for the chain's genesis.
func (k SecretKey) PQPublicKey() []byte {
	raw, err := k.pq.Public().(*mldsa44.PublicKey).MarshalBinary()
	if err != nil {
		panic(fmt.Sprintf("encode the validator PQ key: %v", err))
	}
	return raw
}

// signPQ returns the PQ signature of hash, nil on a chain without validator PQ keys.
func (k SecretKey) signPQ(hash []byte) []byte {
	if validatorPQKeys.Load() == nil {
		return nil
	}
	sig := make([]byte, mldsa44.SignatureSize)
	if err := mldsa44.SignTo(k.pq, hash, pqSignatureContext, true, sig); err != nil {
		panic(fmt.Sprintf("sign with the validator PQ key: %v", err))
	}
	return sig
}

// verifyPQ verifies the PQ signature of hash when the chain requires one.
func (k PublicKey) verifyPQ(hash, sig []byte) error {
	keys := validatorPQKeys.Load()
	switch {
	case keys == nil && len(sig) == 0:
		return nil
	case keys == nil:
		return errors.New("PQ signature on a chain without validator PQ keys")
	case len(sig) == 0:
		return errNoPQSignature
	}
	key, ok := (*keys)[k]
	if !ok {
		return fmt.Errorf("no PQ key for %s", k)
	}
	if !mldsa44.Verify(key, hash, pqSignatureContext, sig) {
		return errPQSignature
	}
	return nil
}
