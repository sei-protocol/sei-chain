// Package mldsa65 implements ML-DSA-65 (FIPS 204) consensus keys: pure ML-DSA
// with an empty context, hedged signing.
package mldsa65

import (
	"crypto/mldsa"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"runtime"
	"unique"

	tmbytes "github.com/sei-protocol/sei-chain/sei-tendermint/libs/bytes"
	"github.com/sei-protocol/sei-chain/sei-tendermint/libs/utils"
)

const (
	// KeyType is the consensus parameter name of the scheme.
	KeyType = "ml_dsa_65"
	// PublicKeyName is the JSON type tag of a public key.
	PublicKeyName = "sei-tendermint/PubKeyMlDsa65"
	// SecretKeyName is the JSON type tag of a secret key.
	SecretKeyName = "sei-tendermint/PrivKeyMlDsa65" //nolint:gosec

	PublicKeySize = mldsa.MLDSA65PublicKeySize
	SignatureSize = mldsa.MLDSA65SignatureSize
	// SeedSize is the size of the secret material: the FIPS 204 key generation seed.
	SeedSize = mldsa.PrivateKeySize
)

var params = mldsa.MLDSA65()

// PublicKey is an ML-DSA-65 public key.
type PublicKey struct {
	utils.ReadOnly
	key unique.Handle[[PublicKeySize]byte]
}

// Signature is an ML-DSA-65 signature.
type Signature struct {
	utils.ReadOnly
	sig [SignatureSize]byte
}

// SecretKey is an ML-DSA-65 secret key. It is not comparable; compare public keys instead.
type SecretKey struct {
	// A closure, so that reflection-based traversal (such as the default
	// stringer) cannot reach the secret.
	key func() *mldsa.PrivateKey
}

// PublicKeyFromBytes constructs a public key from its FIPS 204 encoding.
func PublicKeyFromBytes(b []byte) (PublicKey, error) {
	if _, err := mldsa.NewPublicKey(params, b); err != nil {
		return PublicKey{}, fmt.Errorf("ml_dsa_65: %w", err)
	}
	return PublicKey{key: unique.Make([PublicKeySize]byte(b))}, nil
}

// SignatureFromBytes constructs a signature from bytes.
func SignatureFromBytes(b []byte) (Signature, error) {
	if got, want := len(b), SignatureSize; got != want {
		return Signature{}, fmt.Errorf("ml_dsa_65: bad signature length: got %d, want %d", got, want)
	}
	return Signature{sig: [SignatureSize]byte(b)}, nil
}

// SecretKeyFromSecretBytes constructs a secret key from its seed.
// WARNING: this function zeroes the content of the input slice.
func SecretKeyFromSecretBytes(b []byte) (SecretKey, error) {
	defer clear(b)
	if got, want := len(b), SeedSize; got != want {
		return SecretKey{}, fmt.Errorf("ml_dsa_65: bad seed length: got %d, want %d", got, want)
	}
	sk, err := mldsa.NewPrivateKey(params, b)
	if err != nil {
		return SecretKey{}, fmt.Errorf("ml_dsa_65: %w", err)
	}
	return SecretKey{key: func() *mldsa.PrivateKey { return sk }}, nil
}

// GenerateSecretKey generates a new secret key from the system's secure random source.
func GenerateSecretKey() SecretKey {
	// GenerateKey only fails for parameters the module does not support.
	sk := utils.OrPanic1(mldsa.GenerateKey(params))
	return SecretKey{key: func() *mldsa.PrivateKey { return sk }}
}

// TestSecretKey generates a test-only secret key from seed.
func TestSecretKey(seed []byte) SecretKey {
	h := sha256.Sum256(seed)
	return utils.OrPanic1(SecretKeyFromSecretBytes(h[:]))
}

// SecretBytes returns the seed.
// WARNING: only for persisting the key; the caller must zero the returned slice.
func (k SecretKey) SecretBytes() []byte {
	defer runtime.KeepAlive(k)
	return k.key().Bytes()
}

// Public returns the public key of k.
func (k SecretKey) Public() PublicKey {
	return PublicKey{key: unique.Make([PublicKeySize]byte(k.key().PublicKey().Bytes()))}
}

// Sign signs msg with hedged randomness.
func (k SecretKey) Sign(msg []byte) Signature {
	// Sign only fails for a context longer than 255 bytes.
	return Signature{sig: [SignatureSize]byte(utils.OrPanic1(k.key().Sign(nil, msg, nil)))}
}

// Verify reports whether sig is k's signature over msg.
func (k PublicKey) Verify(msg []byte, sig Signature) error {
	pk, err := mldsa.NewPublicKey(params, k.Bytes())
	if err != nil {
		return fmt.Errorf("ml_dsa_65: %w", err)
	}
	return mldsa.Verify(pk, msg, sig.sig[:], nil)
}

// Bytes returns the FIPS 204 encoding of the public key.
func (k PublicKey) Bytes() []byte {
	if k.key == (unique.Handle[[PublicKeySize]byte]{}) {
		return nil
	}
	b := k.key.Value()
	return b[:]
}

// Bytes returns the signature bytes.
func (s Signature) Bytes() []byte { return s.sig[:] }

// Address is the SHA256-20 of the raw public key bytes.
func (k PublicKey) Address() tmbytes.HexBytes {
	h := sha256.Sum256(k.Bytes())
	return tmbytes.HexBytes(h[:20])
}

func (k PublicKey) Type() string    { return KeyType }
func (k PublicKey) TypeTag() string { return PublicKeyName }
func (k SecretKey) Type() string    { return KeyType }
func (k SecretKey) TypeTag() string { return SecretKeyName }

func (k PublicKey) String() string   { return "ml_dsa_65:public:" + hex.EncodeToString(k.Bytes()) }
func (k PublicKey) GoString() string { return k.String() }
func (s Signature) String() string   { return "ml_dsa_65:sig:" + hex.EncodeToString(s.sig[:]) }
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

// MarshalJSON encodes the seed.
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
