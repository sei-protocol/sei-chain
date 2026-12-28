// Package pqsig lists the post-quantum signature schemes that accounts and validators may use.
package pqsig

import (
	"fmt"

	"github.com/cloudflare/circl/sign"
	"github.com/cloudflare/circl/sign/mldsa/mldsa44"
	"github.com/cloudflare/circl/sign/mldsa/mldsa65"
	"github.com/cloudflare/circl/sign/mldsa/mldsa87"
)

// Scheme is a signature scheme. Each has its own public key size and signature size.
type Scheme struct {
	sign.Scheme
	// ID is SIP-5's alg_id.
	ID uint8
	// VerifyGas is the gas a transaction pays for one verification.
	VerifyGas uint64
}

// context is SIP-5's signature context.
const context = "SEI_SIP_5_V1"

var (
	MLDSA44 = &Scheme{Scheme: mldsa44.Scheme(), ID: 0x01, VerifyGas: 50_000}
	MLDSA65 = &Scheme{Scheme: mldsa65.Scheme(), ID: 0x08, VerifyGas: 80_000}
	MLDSA87 = &Scheme{Scheme: mldsa87.Scheme(), ID: 0x09, VerifyGas: 130_000}

	// Schemes is every supported scheme.
	Schemes = []*Scheme{MLDSA44, MLDSA65, MLDSA87}
)

// ByID returns the scheme of an alg_id.
func ByID(id uint8) (*Scheme, bool) {
	for _, s := range Schemes {
		if s.ID == id {
			return s, true
		}
	}
	return nil, false
}

// ByName returns the scheme that name, such as "ML-DSA-65", names.
func ByName(name string) (*Scheme, bool) {
	for _, s := range Schemes {
		if s.Name() == name {
			return s, true
		}
	}
	return nil, false
}

// OfKey returns the scheme of an encoded public key, by its size.
func OfKey(key []byte) (*Scheme, error) {
	for _, s := range Schemes {
		if len(key) == s.PublicKeySize() {
			return s, nil
		}
	}
	return nil, fmt.Errorf("no PQ scheme has %d-byte public keys", len(key))
}

// OfSignature returns the scheme of an encoded signature, by its size.
func OfSignature(sig []byte) (*Scheme, bool) {
	for _, s := range Schemes {
		if len(sig) == s.SignatureSize() {
			return s, true
		}
	}
	return nil, false
}

// Of returns the scheme of key.
func Of(key sign.PrivateKey) (*Scheme, error) {
	if s, ok := ByName(key.Scheme().Name()); ok {
		return s, nil
	}
	return nil, fmt.Errorf("unsupported PQ scheme %s", key.Scheme().Name())
}

// Sign signs message deterministically with a key of the scheme.
func (s *Scheme) Sign(key sign.PrivateKey, message []byte) []byte {
	return s.Scheme.Sign(key, message, &sign.SignatureOpts{Context: context})
}

// Verify reports whether sig is key's signature of message. It is false for a key of another scheme.
func (s *Scheme) Verify(key sign.PublicKey, message, sig []byte) bool {
	return key.Scheme() == s.Scheme && s.Scheme.Verify(key, message, sig, &sign.SignatureOpts{Context: context})
}
