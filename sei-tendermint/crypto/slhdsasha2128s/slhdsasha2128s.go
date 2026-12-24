// Package slhdsasha2128s implements SLH-DSA-SHA2-128s (FIPS 205) consensus keys:
// pure SLH-DSA with an empty context, hedged signing.
package slhdsasha2128s

import (
	"crypto/rand"
	"crypto/sha256"
	"crypto/sha3"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"runtime"

	"github.com/cloudflare/circl/sign/slhdsa"

	tmbytes "github.com/sei-protocol/sei-chain/sei-tendermint/libs/bytes"
	"github.com/sei-protocol/sei-chain/sei-tendermint/libs/utils"
)

const (
	// KeyType is the consensus parameter name of the scheme.
	KeyType = "slh_dsa_sha2_128s"
	// PublicKeyName is the JSON type tag of a public key.
	PublicKeyName = "sei-tendermint/PubKeySlhDsaSha2128s"
	// SecretKeyName is the JSON type tag of a secret key.
	SecretKeyName = "sei-tendermint/PrivKeySlhDsaSha2128s" //nolint:gosec

	PublicKeySize = 32
	SignatureSize = 7856
	// SecretKeySize is the size of the FIPS 205 secret key encoding.
	SecretKeySize = 64
)

const id = slhdsa.SHA2_128s

// PublicKey is an SLH-DSA-SHA2-128s public key.
type PublicKey struct {
	utils.ReadOnly
	key [PublicKeySize]byte
}

// Signature is an SLH-DSA-SHA2-128s signature.
type Signature struct {
	utils.ReadOnly
	sig [SignatureSize]byte
}

// SecretKey is an SLH-DSA-SHA2-128s secret key. It is not comparable; compare public keys instead.
type SecretKey struct {
	// A closure, so that reflection-based traversal (such as the default
	// stringer) cannot reach the secret.
	key func() *slhdsa.PrivateKey
}

// PublicKeyFromBytes constructs a public key from its FIPS 205 encoding.
func PublicKeyFromBytes(b []byte) (PublicKey, error) {
	if got, want := len(b), PublicKeySize; got != want {
		return PublicKey{}, fmt.Errorf("slh_dsa_sha2_128s: bad public key length: got %d, want %d", got, want)
	}
	return PublicKey{key: [PublicKeySize]byte(b)}, nil
}

// SignatureFromBytes constructs a signature from bytes.
func SignatureFromBytes(b []byte) (Signature, error) {
	if got, want := len(b), SignatureSize; got != want {
		return Signature{}, fmt.Errorf("slh_dsa_sha2_128s: bad signature length: got %d, want %d", got, want)
	}
	return Signature{sig: [SignatureSize]byte(b)}, nil
}

// SecretKeyFromSecretBytes constructs a secret key from its FIPS 205 encoding.
// WARNING: this function zeroes the content of the input slice.
func SecretKeyFromSecretBytes(b []byte) (SecretKey, error) {
	defer clear(b)
	if got, want := len(b), SecretKeySize; got != want {
		return SecretKey{}, fmt.Errorf("slh_dsa_sha2_128s: bad secret key length: got %d, want %d", got, want)
	}
	sk := &slhdsa.PrivateKey{ID: id}
	if err := sk.UnmarshalBinary(b); err != nil {
		return SecretKey{}, fmt.Errorf("slh_dsa_sha2_128s: %w", err)
	}
	return SecretKey{key: func() *slhdsa.PrivateKey { return sk }}, nil
}

// GenerateSecretKey generates a new secret key from the system's secure random source.
func GenerateSecretKey() SecretKey {
	// GenerateKey only fails when the random source does, and crypto/rand does not.
	_, sk, err := slhdsa.GenerateKey(rand.Reader, id)
	utils.OrPanic(err)
	return SecretKey{key: func() *slhdsa.PrivateKey { return &sk }}
}

// TestSecretKey generates a test-only secret key from seed.
func TestSecretKey(seed []byte) SecretKey {
	h := sha256.Sum256(seed)
	xof := sha3.NewSHAKE256()
	_, _ = xof.Write(h[:])
	_, sk, err := slhdsa.GenerateKey(xof, id)
	utils.OrPanic(err)
	return SecretKey{key: func() *slhdsa.PrivateKey { return &sk }}
}

// SecretBytes returns the FIPS 205 secret key encoding.
// WARNING: only for persisting the key; the caller must zero the returned slice.
func (k SecretKey) SecretBytes() []byte {
	defer runtime.KeepAlive(k)
	// MarshalBinary does not fail for a key with a valid ID.
	return utils.OrPanic1(k.key().MarshalBinary())
}

// Public returns the public key of k.
func (k SecretKey) Public() PublicKey {
	pub := k.key().PublicKey()
	return PublicKey{key: [PublicKeySize]byte(utils.OrPanic1(pub.MarshalBinary()))}
}

// Sign signs msg with hedged randomness.
func (k SecretKey) Sign(msg []byte) Signature {
	// SignRandomized only fails when the random source does, and crypto/rand does not.
	sig := utils.OrPanic1(slhdsa.SignRandomized(k.key(), rand.Reader, slhdsa.NewMessage(msg), nil))
	return Signature{sig: [SignatureSize]byte(sig)}
}

// Verify reports whether sig is k's signature over msg.
func (k PublicKey) Verify(msg []byte, sig Signature) error {
	pk := slhdsa.PublicKey{ID: id}
	if err := pk.UnmarshalBinary(k.key[:]); err != nil {
		return fmt.Errorf("slh_dsa_sha2_128s: %w", err)
	}
	if !slhdsa.Verify(&pk, slhdsa.NewMessage(msg), sig.sig[:], nil) {
		return fmt.Errorf("slh_dsa_sha2_128s: invalid signature")
	}
	return nil
}

// Bytes returns the FIPS 205 encoding of the public key.
func (k PublicKey) Bytes() []byte { return k.key[:] }

// Bytes returns the signature bytes.
func (s Signature) Bytes() []byte { return s.sig[:] }

// Address is the SHA256-20 of the raw public key bytes.
func (k PublicKey) Address() tmbytes.HexBytes {
	h := sha256.Sum256(k.key[:])
	return tmbytes.HexBytes(h[:20])
}

func (k PublicKey) Type() string    { return KeyType }
func (k PublicKey) TypeTag() string { return PublicKeyName }
func (k SecretKey) Type() string    { return KeyType }
func (k SecretKey) TypeTag() string { return SecretKeyName }

func (k PublicKey) String() string {
	return "slh_dsa_sha2_128s:public:" + hex.EncodeToString(k.key[:])
}
func (k PublicKey) GoString() string { return k.String() }
func (s Signature) String() string {
	return "slh_dsa_sha2_128s:sig:" + hex.EncodeToString(s.sig[:])
}
func (s Signature) GoString() string { return s.String() }

// String returns a log-safe representation of the secret key.
func (k SecretKey) String() string   { return fmt.Sprintf("<secret of %s>", k.Public()) }
func (k SecretKey) GoString() string { return k.String() }

func (k PublicKey) MarshalJSON() ([]byte, error) { return json.Marshal(k.Bytes()) }

func (k *PublicKey) UnmarshalJSON(j []byte) error {
	var raw []byte
	if err := json.Unmarshal(j, &raw); err != nil {
		return err
	}
	x, err := PublicKeyFromBytes(raw)
	if err != nil {
		return err
	}
	*k = x
	return nil
}

// MarshalJSON encodes the secret key.
// WARNING: embedding a secret key in a struct and marshaling it leaks the secret.
func (k SecretKey) MarshalJSON() ([]byte, error) {
	b := k.SecretBytes()
	defer clear(b)
	return json.Marshal(b)
}

func (k *SecretKey) UnmarshalJSON(j []byte) error {
	var raw []byte
	if err := json.Unmarshal(j, &raw); err != nil {
		return err
	}
	x, err := SecretKeyFromSecretBytes(raw)
	if err != nil {
		return err
	}
	*k = x
	return nil
}
