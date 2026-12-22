// Package schemetest tests a consensus key scheme package against the behavior
// every scheme shares.
package schemetest

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"os"
	"strings"
	"testing"

	tmbytes "github.com/sei-protocol/sei-chain/sei-tendermint/libs/bytes"
	"github.com/sei-protocol/sei-chain/sei-tendermint/libs/utils/require"
)

// VectorSeed is the seed of the vector key, made with the scheme's TestSecretKey.
var VectorSeed = []byte("schemetest vector key")

// VectorMessage is the message signed in a scheme's testdata/signature.hex.
var VectorMessage = []byte("schemetest vector message")

// SignatureFile holds the hex of a signature by the vector key over VectorMessage.
const SignatureFile = "testdata/signature.hex"

// Signature is a scheme's signature.
type Signature interface {
	Bytes() []byte
	String() string
}

// PublicKey is a scheme's public key.
type PublicKey[S Signature] interface {
	Bytes() []byte
	Address() tmbytes.HexBytes
	Type() string
	TypeTag() string
	String() string
	Verify(msg []byte, sig S) error
}

// SecretKey is a scheme's secret key.
type SecretKey[P PublicKey[S], S Signature] interface {
	Public() P
	Sign(msg []byte) S
	SecretBytes() []byte
	Type() string
	TypeTag() string
	String() string
}

// Scheme describes a scheme package.
type Scheme[P PublicKey[S], S Signature, K SecretKey[P, S]] struct {
	KeyType       string
	PublicKeyTag  string
	SecretKeyTag  string
	PublicKeySize int
	SignatureSize int
	SecretSize    int

	PublicKeyFromBytes       func([]byte) (P, error)
	SignatureFromBytes       func([]byte) (S, error)
	SecretKeyFromSecretBytes func([]byte) (K, error)
	GenerateSecretKey        func() K
	TestSecretKey            func(seed []byte) K

	// VectorPublicKeyHash is the hex SHA-256 of the vector key's public key.
	VectorPublicKeyHash string
	// VectorAddress is the hex address of the vector key.
	VectorAddress string
}

// Run tests s.
func Run[P PublicKey[S], S Signature, K SecretKey[P, S]](t *testing.T, s Scheme[P, S, K]) {
	t.Run("Vector", func(t *testing.T) { s.testVector(t) })
	t.Run("SignVerify", func(t *testing.T) { s.testSignVerify(t) })
	t.Run("FromBytes", func(t *testing.T) { s.testFromBytes(t) })
	t.Run("RejectsBadLengths", func(t *testing.T) { s.testRejectsBadLengths(t) })
	t.Run("JSON", func(t *testing.T) { s.testJSON(t) })
	t.Run("Names", func(t *testing.T) { s.testNames(t) })
}

// testVector checks the vector key and a stored signature, which fix the key
// derivation, the encodings, the address and verification.
func (s Scheme[P, S, K]) testVector(t *testing.T) {
	pk := s.TestSecretKey(VectorSeed).Public()
	sum := sha256.Sum256(pk.Bytes())
	require.Equal(t, s.VectorPublicKeyHash, hex.EncodeToString(sum[:]))
	require.Equal(t, s.VectorAddress, hex.EncodeToString(pk.Address()))
	require.Equal(t, tmbytes.HexBytes(sum[:20]), pk.Address())

	raw, err := os.ReadFile(SignatureFile)
	require.NoError(t, err)
	sigBytes, err := hex.DecodeString(strings.TrimSpace(string(raw)))
	require.NoError(t, err)
	sig, err := s.SignatureFromBytes(sigBytes)
	require.NoError(t, err)
	require.NoError(t, pk.Verify(VectorMessage, sig))
	require.Error(t, pk.Verify([]byte("another message"), sig))

	for _, i := range []int{0, len(sigBytes) / 2, len(sigBytes) - 1} {
		flipped := bytes.Clone(sigBytes)
		flipped[i] ^= 1
		bad, err := s.SignatureFromBytes(flipped)
		require.NoError(t, err)
		require.Error(t, pk.Verify(VectorMessage, bad), "signature with byte %d flipped", i)
	}
}

func (s Scheme[P, S, K]) testSignVerify(t *testing.T) {
	sk, other := s.GenerateSecretKey(), s.GenerateSecretKey()
	pk := sk.Public()
	require.Equal(t, s.PublicKeySize, len(pk.Bytes()))
	require.NotEqual(t, pk.Bytes(), other.Public().Bytes())

	msg := []byte("vote sign bytes")
	sig := sk.Sign(msg)
	require.Equal(t, s.SignatureSize, len(sig.Bytes()))
	require.NoError(t, pk.Verify(msg, sig))
	require.Error(t, pk.Verify([]byte("other"), sig))
	require.Error(t, other.Public().Verify(msg, sig))
	require.NoError(t, pk.Verify(msg, sk.Sign(msg)), "a second signature over the same message verifies")
}

func (s Scheme[P, S, K]) testFromBytes(t *testing.T) {
	sk := s.TestSecretKey([]byte("from bytes"))
	secret := sk.SecretBytes()
	require.Equal(t, s.SecretSize, len(secret))
	restored, err := s.SecretKeyFromSecretBytes(secret)
	require.NoError(t, err)
	require.Equal(t, make([]byte, s.SecretSize), secret, "the input is zeroed")
	require.Equal(t, sk.Public().Bytes(), restored.Public().Bytes())

	pk, err := s.PublicKeyFromBytes(sk.Public().Bytes())
	require.NoError(t, err)
	require.Equal(t, sk.Public().Bytes(), pk.Bytes())

	sig := sk.Sign([]byte("msg"))
	parsed, err := s.SignatureFromBytes(sig.Bytes())
	require.NoError(t, err)
	require.Equal(t, sig.Bytes(), parsed.Bytes())
}

func (s Scheme[P, S, K]) testRejectsBadLengths(t *testing.T) {
	for _, n := range []int{0, s.PublicKeySize - 1, s.PublicKeySize + 1} {
		_, err := s.PublicKeyFromBytes(make([]byte, n))
		require.Error(t, err, "public key of %d bytes", n)
	}
	for _, n := range []int{0, s.SignatureSize - 1, s.SignatureSize + 1} {
		_, err := s.SignatureFromBytes(make([]byte, n))
		require.Error(t, err, "signature of %d bytes", n)
	}
	for _, n := range []int{0, s.SecretSize - 1, s.SecretSize + 1} {
		_, err := s.SecretKeyFromSecretBytes(make([]byte, n))
		require.Error(t, err, "secret of %d bytes", n)
	}
}

func (s Scheme[P, S, K]) testJSON(t *testing.T) {
	sk := s.TestSecretKey([]byte("json"))
	pk := sk.Public()

	raw, err := json.Marshal(pk)
	require.NoError(t, err)
	var gotPub P
	require.NoError(t, json.Unmarshal(raw, &gotPub))
	require.Equal(t, pk.Bytes(), gotPub.Bytes())

	raw, err = json.Marshal(sk)
	require.NoError(t, err)
	var gotSecret K
	require.NoError(t, json.Unmarshal(raw, &gotSecret))
	require.Equal(t, pk.Bytes(), gotSecret.Public().Bytes())

	short, err := json.Marshal(make([]byte, 3))
	require.NoError(t, err)
	for name, j := range map[string][]byte{"short": short, "not base64": []byte(`"!!"`), "not a string": []byte(`7`)} {
		require.Error(t, json.Unmarshal(j, new(P)), "public key, %s", name)
		require.Error(t, json.Unmarshal(j, new(K)), "secret key, %s", name)
	}
}

func (s Scheme[P, S, K]) testNames(t *testing.T) {
	sk := s.TestSecretKey([]byte("names"))
	pk := sk.Public()
	require.Equal(t, s.KeyType, pk.Type())
	require.Equal(t, s.KeyType, sk.Type())
	require.Equal(t, s.PublicKeyTag, pk.TypeTag())
	require.Equal(t, s.SecretKeyTag, sk.TypeTag())
	require.True(t, strings.HasPrefix(pk.String(), s.KeyType+":public:"), pk.String())
	require.True(t, strings.HasPrefix(sk.Sign(nil).String(), s.KeyType+":sig:"))

	secret := sk.SecretBytes()
	require.False(t, strings.Contains(strings.ToLower(sk.String()), hex.EncodeToString(secret)), "String reveals the secret")
	require.Equal(t, sk.String(), fmtGo(sk))
}

// fmtGo returns v's GoString, which a secret key must keep as log-safe as String.
func fmtGo(v any) string {
	if g, ok := v.(interface{ GoString() string }); ok {
		return g.GoString()
	}
	return ""
}
