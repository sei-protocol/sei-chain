package validatorset

import (
	"encoding/binary"
	"fmt"

	"github.com/sei-protocol/sei-chain/sei-tendermint/crypto/ed25519"
)

// TestSigner is a validator key that signs under SchemeAutobahnEd25519. Intended for use in tests only.
type TestSigner struct {
	// The signer's secret key.
	key ed25519.SecretKey
}

// NewTestSigner returns the signer whose key is derived from seed. Intended for use in tests only.
func NewTestSigner(
	// The seed the key is derived from. Equal seeds give equal keys.
	seed uint64,
) TestSigner {
	return TestSigner{key: ed25519.TestSecretKey(binary.BigEndian.AppendUint64(nil, seed))}
}

// PublicKey returns the signer's public key.
func (s TestSigner) PublicKey() []byte {
	return s.key.Public().Bytes()
}

// Validator returns the signer as a validator of weight. It panics when weight is 0. Intended for use in tests
// only.
func (s TestSigner) Validator(
	// The validator's voting weight.
	weight uint64,
) Validator {
	validator, err := NewValidator(SchemeAutobahnEd25519, s.PublicKey(), weight)
	if err != nil {
		panic(fmt.Sprintf("test validator: %v", err))
	}
	return validator
}

// Sign returns the signer's signature of message. Intended for use in tests only.
func (s TestSigner) Sign(
	// The message to sign.
	message []byte,
) Signature {
	signed := s.key.SignWithTag(autobahnTag, message)
	signature, err := NewSignature(SchemeAutobahnEd25519, s.PublicKey(), signed.Bytes())
	if err != nil {
		panic(fmt.Sprintf("test signature: %v", err))
	}
	return signature
}
