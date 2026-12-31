package validatorset

import (
	"fmt"

	"github.com/sei-protocol/sei-chain/sei-tendermint/crypto/ed25519"
)

// SignatureScheme identifies how a validator's key signs and how its signatures are verified.
type SignatureScheme uint8

const (
	// SchemeAutobahnEd25519 is the scheme Autobahn validators sign votes with: Ed25519ctx (RFC 8032) with the
	// context "sei_giga_autobahn", verified under ZIP-215 rules. Its public keys are 32 bytes and its signatures
	// 64 bytes.
	SchemeAutobahnEd25519 SignatureScheme = 0
)

// autobahnTag is the Ed25519ctx context of SchemeAutobahnEd25519.
var autobahnTag = mustNewTag("sei_giga_autobahn")

// mustNewTag returns the Ed25519ctx context tag, panicking when tag is too long to be one.
func mustNewTag(
	// The context string.
	tag string,
) ed25519.Tag {
	t, err := ed25519.NewTag(tag)
	if err != nil {
		panic(fmt.Sprintf("invalid Ed25519 context %q: %v", tag, err))
	}
	return t
}

// publicKeySize returns the length of a public key under scheme, or an error for an unsupported scheme.
func publicKeySize(
	// The scheme of the key.
	scheme SignatureScheme,
) (int, error) {
	switch scheme {
	case SchemeAutobahnEd25519:
		return 32, nil
	default:
		return 0, fmt.Errorf("unsupported signature scheme %d", scheme)
	}
}

// signatureSize returns the length of a signature under scheme, or an error for an unsupported scheme.
func signatureSize(
	// The scheme of the signature.
	scheme SignatureScheme,
) (int, error) {
	switch scheme {
	case SchemeAutobahnEd25519:
		return 64, nil
	default:
		return 0, fmt.Errorf("unsupported signature scheme %d", scheme)
	}
}

// verifySignature returns an error unless signature is a valid signature of message by publicKey under scheme.
func verifySignature(
	// The scheme of the key and the signature.
	scheme SignatureScheme,
	// The signer's public key.
	publicKey []byte,
	// The signed message.
	message []byte,
	// The signature to verify.
	signature []byte,
) error {
	switch scheme {
	case SchemeAutobahnEd25519:
		key, err := ed25519.PublicKeyFromBytes(publicKey)
		if err != nil {
			return fmt.Errorf("decoding public key: %w", err)
		}
		sig, err := ed25519.SignatureFromBytes(signature)
		if err != nil {
			return fmt.Errorf("decoding signature: %w", err)
		}
		if err := key.VerifyWithTag(autobahnTag, message, sig); err != nil {
			return fmt.Errorf("verifying signature of %x: %w", publicKey, err)
		}
		return nil
	default:
		return fmt.Errorf("unsupported signature scheme %d", scheme)
	}
}
