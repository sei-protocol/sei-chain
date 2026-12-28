package crypto

import (
	"bytes"
	"encoding/json"
	"fmt"

	"github.com/sei-protocol/sei-chain/sei-tendermint/crypto/ed25519"
	"github.com/sei-protocol/sei-chain/sei-tendermint/crypto/mldsa44"
	"github.com/sei-protocol/sei-chain/sei-tendermint/crypto/mldsa65"
	"github.com/sei-protocol/sei-chain/sei-tendermint/crypto/mldsa87"
	"github.com/sei-protocol/sei-chain/sei-tendermint/crypto/slhdsasha2128s"
	"github.com/sei-protocol/sei-chain/sei-tendermint/internal/jsontypes"
	tmbytes "github.com/sei-protocol/sei-chain/sei-tendermint/libs/bytes"
	"github.com/sei-protocol/sei-chain/sei-tendermint/libs/utils"
)

// KeyType is the name of a consensus key scheme, as listed in
// ConsensusParams.Validator.PubKeyTypes.
type KeyType string

// Consensus key types.
const (
	KeyTypeEd25519        KeyType = ed25519.KeyType
	KeyTypeMLDSA44        KeyType = mldsa44.KeyType
	KeyTypeMLDSA65        KeyType = mldsa65.KeyType
	KeyTypeMLDSA87        KeyType = mldsa87.KeyType
	KeyTypeSLHDSASHA2128s KeyType = slhdsasha2128s.KeyType
)

// Reserved consensus key type names. The SLH-DSA parameter sets may be added
// under their names:
//
//	slh_dsa_sha2_128f, slh_dsa_sha2_192f, slh_dsa_sha2_192s, slh_dsa_sha2_256f,
//	slh_dsa_sha2_256s, slh_dsa_shake_128f, slh_dsa_shake_128s, slh_dsa_shake_192f,
//	slh_dsa_shake_192s, slh_dsa_shake_256f, slh_dsa_shake_256s
//
// The curves are reserved, unlikely to be implemented: ed448, ecdsa_p384, ecdsa_p521.

// KeyTypes lists every supported consensus key type.
var KeyTypes = []KeyType{KeyTypeEd25519, KeyTypeMLDSA44, KeyTypeMLDSA65, KeyTypeMLDSA87, KeyTypeSLHDSASHA2128s}

// ErrBadSig is returned for a signature that does not verify. Idx is the
// position of the first invalid signature in a batch, and 0 otherwise.
type ErrBadSig = ed25519.ErrBadSig

// pubKey is the scheme-specific public key inside a PubKey.
type pubKey interface {
	Bytes() []byte
	Address() tmbytes.HexBytes
	Type() string
	TypeTag() string
	String() string
}

// PubKey is a consensus public key of any supported scheme. The zero value is
// the all-zero ed25519 key. PubKeys are comparable.
type PubKey struct {
	utils.ReadOnly
	k pubKey
}

// Sig is a signature of any supported scheme.
type Sig struct {
	utils.ReadOnly
	s interface {
		Bytes() []byte
		String() string
	}
}

// PrivKey is a consensus secret key of any supported scheme.
type PrivKey struct {
	_ utils.NoCompare
	k interface {
		Type() string
		TypeTag() string
		String() string
		SecretBytes() []byte
	}
}

// PubKeyFromEd25519 wraps an ed25519 public key.
func PubKeyFromEd25519(k ed25519.PublicKey) PubKey { return edPubKey(k) }

// PrivKeyFromEd25519 wraps an ed25519 secret key.
func PrivKeyFromEd25519(k ed25519.SecretKey) PrivKey { return PrivKey{k: k} }

// PubKeyFromBytes constructs a public key of keyType from its encoding.
func PubKeyFromBytes(keyType KeyType, b []byte) (PubKey, error) {
	switch keyType {
	case KeyTypeEd25519:
		k, err := ed25519.PublicKeyFromBytes(b)
		return edPubKey(k), err
	case KeyTypeMLDSA44:
		k, err := mldsa44.PublicKeyFromBytes(b)
		return PubKey{k: k}, err
	case KeyTypeMLDSA65:
		k, err := mldsa65.PublicKeyFromBytes(b)
		return PubKey{k: k}, err
	case KeyTypeMLDSA87:
		k, err := mldsa87.PublicKeyFromBytes(b)
		return PubKey{k: k}, err
	case KeyTypeSLHDSASHA2128s:
		k, err := slhdsasha2128s.PublicKeyFromBytes(b)
		return PubKey{k: k}, err
	default:
		return PubKey{}, fmt.Errorf("unsupported key type %q", keyType)
	}
}

// GeneratePrivKey generates a new secret key of keyType.
func GeneratePrivKey(keyType KeyType) (PrivKey, error) {
	switch keyType {
	case KeyTypeEd25519:
		return PrivKey{k: ed25519.GenerateSecretKey()}, nil
	case KeyTypeMLDSA44:
		return PrivKey{k: mldsa44.GenerateSecretKey()}, nil
	case KeyTypeMLDSA65:
		return PrivKey{k: mldsa65.GenerateSecretKey()}, nil
	case KeyTypeMLDSA87:
		return PrivKey{k: mldsa87.GenerateSecretKey()}, nil
	case KeyTypeSLHDSASHA2128s:
		return PrivKey{k: slhdsasha2128s.GenerateSecretKey()}, nil
	default:
		return PrivKey{}, fmt.Errorf("unsupported key type %q", keyType)
	}
}

// TestPrivKey generates a test-only secret key of keyType from seed.
func TestPrivKey(keyType KeyType, seed []byte) PrivKey {
	switch keyType {
	case KeyTypeEd25519:
		return PrivKey{k: ed25519.TestSecretKey(seed)}
	case KeyTypeMLDSA44:
		return PrivKey{k: mldsa44.TestSecretKey(seed)}
	case KeyTypeMLDSA65:
		return PrivKey{k: mldsa65.TestSecretKey(seed)}
	case KeyTypeMLDSA87:
		return PrivKey{k: mldsa87.TestSecretKey(seed)}
	case KeyTypeSLHDSASHA2128s:
		return PrivKey{k: slhdsasha2128s.TestSecretKey(seed)}
	default:
		panic(fmt.Sprintf("unsupported key type %q", keyType))
	}
}

// TestEd25519PrivKey generates a test-only ed25519 secret key from seed.
func TestEd25519PrivKey(seed []byte) PrivKey { return PrivKey{k: ed25519.TestSecretKey(seed)} }

// GenerateEd25519PrivKey generates a new ed25519 secret key.
func GenerateEd25519PrivKey() PrivKey { return PrivKey{k: ed25519.GenerateSecretKey()} }

// SigFromBytes constructs a signature, identifying its scheme by length.
// Each SHA2 and SHAKE pair of SLH-DSA parameter sets shares a signature size,
// so adding the second of a pair needs decoding by key type.
func SigFromBytes(raw []byte) (Sig, error) {
	switch len(raw) {
	case len(ed25519.Signature{}.Bytes()):
		s, err := ed25519.SignatureFromBytes(raw)
		return edSig(s), err
	case mldsa44.SignatureSize:
		s, err := mldsa44.SignatureFromBytes(raw)
		return Sig{s: s}, err
	case mldsa65.SignatureSize:
		s, err := mldsa65.SignatureFromBytes(raw)
		return Sig{s: s}, err
	case mldsa87.SignatureSize:
		s, err := mldsa87.SignatureFromBytes(raw)
		return Sig{s: s}, err
	case slhdsasha2128s.SignatureSize:
		s, err := slhdsasha2128s.SignatureFromBytes(raw)
		return Sig{s: s}, err
	default:
		return Sig{}, fmt.Errorf("bad signature length %d", len(raw))
	}
}

// SignatureSize returns the signature size of keyType, or 0 if it is unknown.
func SignatureSize(keyType KeyType) int {
	switch keyType {
	case KeyTypeEd25519:
		return len(ed25519.Signature{}.Bytes())
	case KeyTypeMLDSA44:
		return mldsa44.SignatureSize
	case KeyTypeMLDSA65:
		return mldsa65.SignatureSize
	case KeyTypeMLDSA87:
		return mldsa87.SignatureSize
	case KeyTypeSLHDSASHA2128s:
		return slhdsasha2128s.SignatureSize
	default:
		return 0
	}
}

// edPubKey wraps an ed25519 key. The all-zero key is stored as the zero
// PubKey, so that it compares equal to PubKey{}.
func edPubKey(k ed25519.PublicKey) PubKey {
	if k == (ed25519.PublicKey{}) {
		return PubKey{}
	}
	return PubKey{k: k}
}

// edSig wraps an ed25519 signature. The all-zero signature is stored as the
// zero Sig, so that it compares equal to Sig{}.
func edSig(s ed25519.Signature) Sig {
	if s == (ed25519.Signature{}) {
		return Sig{}
	}
	return Sig{s: s}
}

func (k PubKey) inner() pubKey {
	if k.k == nil {
		return ed25519.PublicKey{}
	}
	return k.k
}

// Ed25519 returns the ed25519 key inside k, and false if k is of another scheme.
func (k PubKey) Ed25519() (ed25519.PublicKey, bool) {
	e, ok := k.inner().(ed25519.PublicKey)
	return e, ok
}

func (k PubKey) Bytes() []byte             { return k.inner().Bytes() }
func (k PubKey) Address() tmbytes.HexBytes { return k.inner().Address() }
func (k PubKey) Type() KeyType             { return KeyType(k.inner().Type()) }
func (k PubKey) TypeTag() string           { return k.inner().TypeTag() }
func (k PubKey) String() string            { return k.inner().String() }
func (k PubKey) GoString() string          { return k.String() }

// Compare defines a total order on public keys: by type, then by bytes.
func (k PubKey) Compare(other PubKey) int {
	if c := bytes.Compare([]byte(k.Type()), []byte(other.Type())); c != 0 {
		return c
	}
	return bytes.Compare(k.Bytes(), other.Bytes())
}

// Verify verifies sig over msg, which every scheme but ed25519 signs as its
// ValidatorSignMessage. It returns ErrBadSig when sig is invalid or of another scheme.
func (k PubKey) Verify(msg []byte, sig Sig) error {
	return k.VerifyRaw(signedMessage(k.Type(), msg), sig)
}

// VerifyRaw verifies sig over msg itself, for messages that carry their own
// SIP-5 authorization kind. It returns ErrBadSig when sig is invalid or of
// another scheme.
func (k PubKey) VerifyRaw(msg []byte, sig Sig) error {
	var err error
	switch k := k.inner().(type) {
	case ed25519.PublicKey:
		s, ok := sig.inner().(ed25519.Signature)
		if !ok {
			return ErrBadSig{}
		}
		err = k.Verify(msg, s)
	case mldsa44.PublicKey:
		s, ok := sig.s.(mldsa44.Signature)
		if !ok {
			return ErrBadSig{}
		}
		err = k.Verify(msg, s)
	case mldsa65.PublicKey:
		s, ok := sig.s.(mldsa65.Signature)
		if !ok {
			return ErrBadSig{}
		}
		err = k.Verify(msg, s)
	case mldsa87.PublicKey:
		s, ok := sig.s.(mldsa87.Signature)
		if !ok {
			return ErrBadSig{}
		}
		err = k.Verify(msg, s)
	case slhdsasha2128s.PublicKey:
		s, ok := sig.s.(slhdsasha2128s.Signature)
		if !ok {
			return ErrBadSig{}
		}
		err = k.Verify(msg, s)
	default:
		return ErrBadSig{}
	}
	if err != nil {
		return ErrBadSig{}
	}
	return nil
}

func (k PubKey) MarshalJSON() ([]byte, error) { return json.Marshal(k.inner()) }

func (s Sig) inner() interface {
	Bytes() []byte
	String() string
} {
	if s.s == nil {
		return ed25519.Signature{}
	}
	return s.s
}

func (s Sig) Bytes() []byte                { return s.inner().Bytes() }
func (s Sig) String() string               { return s.inner().String() }
func (s Sig) GoString() string             { return s.String() }
func (s Sig) MarshalJSON() ([]byte, error) { return json.Marshal(s.Bytes()) }

func (s *Sig) UnmarshalJSON(j []byte) error {
	var raw []byte
	if err := json.Unmarshal(j, &raw); err != nil {
		return err
	}
	x, err := SigFromBytes(raw)
	if err != nil {
		return err
	}
	*s = x
	return nil
}

func (k PrivKey) inner() interface {
	Type() string
	TypeTag() string
	String() string
	SecretBytes() []byte
} {
	if k.k == nil {
		panic("crypto: use of an uninitialized PrivKey")
	}
	return k.k
}

// Public returns the public key of k.
func (k PrivKey) Public() PubKey {
	switch k := k.inner().(type) {
	case ed25519.SecretKey:
		return edPubKey(k.Public())
	case mldsa44.SecretKey:
		return PubKey{k: k.Public()}
	case mldsa65.SecretKey:
		return PubKey{k: k.Public()}
	case mldsa87.SecretKey:
		return PubKey{k: k.Public()}
	case slhdsasha2128s.SecretKey:
		return PubKey{k: k.Public()}
	}
	panic("unreachable")
}

// Sign signs msg, as its ValidatorSignMessage for every scheme but ed25519.
func (k PrivKey) Sign(msg []byte) Sig {
	return k.SignRaw(signedMessage(k.Type(), msg))
}

// SignRaw signs msg itself, for messages that carry their own SIP-5
// authorization kind.
func (k PrivKey) SignRaw(msg []byte) Sig {
	switch k := k.inner().(type) {
	case ed25519.SecretKey:
		return edSig(k.Sign(msg))
	case mldsa44.SecretKey:
		return Sig{s: k.Sign(msg)}
	case mldsa65.SecretKey:
		return Sig{s: k.Sign(msg)}
	case mldsa87.SecretKey:
		return Sig{s: k.Sign(msg)}
	case slhdsasha2128s.SecretKey:
		return Sig{s: k.Sign(msg)}
	}
	panic("unreachable")
}

// Ed25519 returns the ed25519 key inside k, and false if k is of another scheme.
func (k PrivKey) Ed25519() (ed25519.SecretKey, bool) {
	e, ok := k.k.(ed25519.SecretKey)
	return e, ok
}

func (k PrivKey) Type() KeyType    { return KeyType(k.inner().Type()) }
func (k PrivKey) TypeTag() string  { return k.inner().TypeTag() }
func (k PrivKey) String() string   { return k.inner().String() }
func (k PrivKey) GoString() string { return k.String() }

// SecretBytes returns the secret key encoding.
// WARNING: only for persisting the key; the caller must zero the returned slice.
func (k PrivKey) SecretBytes() []byte { return k.inner().SecretBytes() }

// MarshalJSON encodes the secret key.
// WARNING: embedding a secret key in a struct and marshaling it leaks the secret.
func (k PrivKey) MarshalJSON() ([]byte, error) { return json.Marshal(k.inner()) }

func init() {
	registerPubKey(ed25519.PublicKeyName, edPubKey)
	registerPubKey(mldsa44.PublicKeyName, func(k mldsa44.PublicKey) PubKey { return PubKey{k: k} })
	registerPubKey(mldsa65.PublicKeyName, func(k mldsa65.PublicKey) PubKey { return PubKey{k: k} })
	registerPubKey(mldsa87.PublicKeyName, func(k mldsa87.PublicKey) PubKey { return PubKey{k: k} })
	registerPubKey(slhdsasha2128s.PublicKeyName, func(k slhdsasha2128s.PublicKey) PubKey { return PubKey{k: k} })
	registerPrivKey(ed25519.SecretKeyName, func(k ed25519.SecretKey) PrivKey { return PrivKey{k: k} })
	registerPrivKey(mldsa44.SecretKeyName, func(k mldsa44.SecretKey) PrivKey { return PrivKey{k: k} })
	registerPrivKey(mldsa65.SecretKeyName, func(k mldsa65.SecretKey) PrivKey { return PrivKey{k: k} })
	registerPrivKey(mldsa87.SecretKeyName, func(k mldsa87.SecretKey) PrivKey { return PrivKey{k: k} })
	registerPrivKey(slhdsasha2128s.SecretKeyName, func(k slhdsasha2128s.SecretKey) PrivKey { return PrivKey{k: k} })
}

func registerPubKey[T any](tag string, wrap func(T) PubKey) {
	jsontypes.MustRegisterDecoder(tag, func(data json.RawMessage) (PubKey, error) {
		var k T
		if err := json.Unmarshal(data, &k); err != nil {
			return PubKey{}, err
		}
		return wrap(k), nil
	})
}

func registerPrivKey[T any](tag string, wrap func(T) PrivKey) {
	jsontypes.MustRegisterDecoder(tag, func(data json.RawMessage) (PrivKey, error) {
		var k T
		if err := json.Unmarshal(data, &k); err != nil {
			return PrivKey{}, err
		}
		return wrap(k), nil
	})
}
