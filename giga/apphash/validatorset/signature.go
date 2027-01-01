package validatorset

import (
	"bytes"
	"fmt"
)

// Signature is one validator's signature, with the scheme it was made under and the public key that made it.
type Signature struct {
	// The scheme of publicKey and signature.
	scheme SignatureScheme

	// The signer's public key.
	publicKey []byte

	// The signature bytes.
	signature []byte
}

// NewSignature returns a signature, or an error when scheme is unsupported or a length does not match it.
func NewSignature(
	// The scheme of publicKey and signature.
	scheme SignatureScheme,
	// The signer's public key. Retained, so it must not be mutated afterward.
	publicKey []byte,
	// The signature bytes. Retained, so it must not be mutated afterward.
	signature []byte,
) (Signature, error) {
	keySize, err := publicKeySize(scheme)
	if err != nil {
		return Signature{}, fmt.Errorf("creating signature: %w", err)
	}
	if len(publicKey) != keySize {
		return Signature{}, fmt.Errorf("creating signature: public key is %d bytes, want %d",
			len(publicKey), keySize)
	}
	sigSize, err := signatureSize(scheme)
	if err != nil {
		return Signature{}, fmt.Errorf("creating signature: %w", err)
	}
	if len(signature) != sigSize {
		return Signature{}, fmt.Errorf("creating signature: signature is %d bytes, want %d",
			len(signature), sigSize)
	}
	return Signature{scheme: scheme, publicKey: publicKey, signature: signature}, nil
}

// ReadSignature parses the serialized signature at the start of data, returning it and the bytes after it. The
// serialization is the scheme byte, then the public key and the signature, each the length the scheme defines.
func ReadSignature(
	// Bytes that start with a serialized signature.
	data []byte,
) (Signature, []byte, error) {
	if len(data) < 1 {
		return Signature{}, nil, fmt.Errorf("serialized signature ends before its scheme")
	}
	scheme := SignatureScheme(data[0])
	data = data[1:]
	keySize, err := publicKeySize(scheme)
	if err != nil {
		return Signature{}, nil, fmt.Errorf("reading signature: %w", err)
	}
	sigSize, err := signatureSize(scheme)
	if err != nil {
		return Signature{}, nil, fmt.Errorf("reading signature: %w", err)
	}
	if len(data) < keySize+sigSize {
		return Signature{}, nil, fmt.Errorf("serialized signature has %d bytes after its scheme, want %d",
			len(data), keySize+sigSize)
	}
	publicKey := bytes.Clone(data[:keySize])
	signature := bytes.Clone(data[keySize : keySize+sigSize])
	return Signature{scheme: scheme, publicKey: publicKey, signature: signature}, data[keySize+sigSize:], nil
}

// Scheme returns the scheme the signature was made under.
func (s Signature) Scheme() SignatureScheme {
	return s.scheme
}

// PublicKey returns the signer's public key. The caller must not mutate it.
func (s Signature) PublicKey() []byte {
	return s.publicKey
}

// Bytes returns the signature bytes. The caller must not mutate them.
func (s Signature) Bytes() []byte {
	return s.signature
}

// AppendSerialized appends the signature's serialization, as ReadSignature() reads it, to dst and returns the
// extended slice.
func (s Signature) AppendSerialized(
	// The bytes to append to.
	dst []byte,
) []byte {
	dst = append(dst, byte(s.scheme))
	dst = append(dst, s.publicKey...)
	return append(dst, s.signature...)
}
