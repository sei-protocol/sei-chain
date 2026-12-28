package crypto

import (
	"bytes"
	stdmldsa "crypto/mldsa"
	"encoding/hex"
	"strings"
	"testing"

	"github.com/sei-protocol/sei-chain/sei-tendermint/libs/utils/require"

	"github.com/sei-protocol/sei-chain/sei-tendermint/crypto/ed25519"
)

// Expected digests computed with Foundry's cast to-rlp and cast keccak.
func TestValidatorSignMessageVectors(t *testing.T) {
	for _, tc := range []struct {
		signBytes []byte
		digest    string
	}{
		{[]byte{}, "65dd4f37bf34526cfe3dc3ae9bd64d88f3e5cff85bd0b7349686e46597831547"},
		{[]byte{0x01}, "d572b83b3807f65904cf2a8563ed4b8cb6a984bdef0c1c1c19756c1ba5246ade"},
		{[]byte("vote"), "5719df9b13e35b4fc327e6987948799a8715149529534ce385a614f5b15fe56b"},
		// 54 and 55 bytes put the list payload on either side of 55; 56 does the same for the string.
		{[]byte(strings.Repeat("a", 54)), "4090ca5d40d0e242476f230397ed50c521c43ad75668b570ee836f4a0e802995"},
		{[]byte(strings.Repeat("a", 55)), "af2b0ec69db14cba7b5b08e7187a6d982db8219d996c50789ebe070d5fc980ed"},
		{[]byte(strings.Repeat("a", 56)), "d1718664eaf3906728548e6cce7874af45dc1a71b44ae3cf790eec1afb20b2c0"},
		{[]byte(strings.Repeat("a", 120)), "6df68d50fb98c7ed6352a92fa423df13274340e64c6dc4f5cb8142da05f298b7"},
	} {
		require.Equal(t, tc.digest, hex.EncodeToString(ValidatorSignMessage(tc.signBytes)))
	}
}

// TestMLDSA44SignsValidatorSignMessage checks the pure ML-DSA profile: the
// validator sign message, empty context.
func TestMLDSA44SignsValidatorSignMessage(t *testing.T) {
	sk, err := GeneratePrivKey(KeyTypeMLDSA44)
	require.NoError(t, err)
	msg := []byte("canonical vote sign bytes")
	sig := sk.Sign(msg)

	pk, err := stdmldsa.NewPublicKey(stdmldsa.MLDSA44(), sk.Public().Bytes())
	require.NoError(t, err)
	require.NoError(t, stdmldsa.Verify(pk, ValidatorSignMessage(msg), sig.Bytes(), nil))
	require.Error(t, stdmldsa.Verify(pk, msg, sig.Bytes(), nil))
}

func TestEd25519SignsRawMessage(t *testing.T) {
	sk := GenerateEd25519PrivKey()
	msg := []byte("canonical vote sign bytes")
	sig, err := ed25519.SignatureFromBytes(sk.Sign(msg).Bytes())
	require.NoError(t, err)
	pk, ok := sk.Public().Ed25519()
	require.True(t, ok)
	require.NoError(t, pk.Verify(msg, sig))
}

// Expected digests computed with Foundry's cast to-rlp and cast keccak, for
// operator 0x02 x20, old address 0x01 x20 (empty on creation) and the key of
// seed "vector" on chain pacific-1. The proof of possession rows pin each
// scheme's algorithm identifier.
func TestValidatorKeyMessageVectors(t *testing.T) {
	operator, old := bytes.Repeat([]byte{2}, 20), bytes.Repeat([]byte{1}, 20)
	for _, tc := range []struct {
		keyType KeyType
		kind    byte
		old     []byte
		nonce   uint64
		digest  string
	}{
		{KeyTypeMLDSA44, AuthKindValPop, nil, 0, "b96fb5905d31f4dda6492412ddf0d44d9fe95e9a890f788b7302cfbcb5a3a780"},
		{KeyTypeMLDSA44, AuthKindValRotate, old, 1, "601fec5a04005a20843db6f0834e57a15f529e43677d044cc81676dfc9718f55"},
		{KeyTypeMLDSA44, AuthKindValDecommit, old, 300, "7bd9bbe42f9f82291f9e6fad2f4200dddbc6124d45f0ae94f241bf82520a9978"},
		{KeyTypeMLDSA44, AuthKindValActivate, old, 2, "66905d95b980fde495a58f6916efdd761b5e7b0a4d806e13f5a7ab0fddbdf04b"},
		{KeyTypeMLDSA65, AuthKindValPop, nil, 0, "991c66a3ead4535a772ff696cb07e012e4471eba638f0904e39c3622bd5a061f"},
		{KeyTypeMLDSA87, AuthKindValPop, nil, 0, "7932af5397843fffe8270202036b953818244eb9d23a681db3cc928bf5348564"},
		{KeyTypeSLHDSASHA2128s, AuthKindValPop, nil, 0, "97911d0470ade460fa5c579c3e1af5063af734bbbf1ea90e68bc44d79ccf512b"},
	} {
		pk := TestPrivKey(tc.keyType, []byte("vector")).Public()
		msg, err := ValidatorKeyMessage(tc.kind, "pacific-1", operator, tc.old, tc.nonce, pk)
		require.NoError(t, err)
		require.Equal(t, tc.digest, hex.EncodeToString(msg), "%s kind %#x", tc.keyType, tc.kind)
	}
	_, err := ValidatorKeyMessage(AuthKindValPop, "pacific-1", operator, nil, 0, GenerateEd25519PrivKey().Public())
	require.Error(t, err, "ed25519 has no algorithm identifier")
}

// TestSignRawSkipsEnvelope checks that a key operation signature is pure
// ML-DSA over the message itself, and is not a consensus signature.
func TestSignRawSkipsEnvelope(t *testing.T) {
	sk, err := GeneratePrivKey(KeyTypeMLDSA44)
	require.NoError(t, err)
	msg := []byte("validator key message")
	sig := sk.SignRaw(msg)

	pk, err := stdmldsa.NewPublicKey(stdmldsa.MLDSA44(), sk.Public().Bytes())
	require.NoError(t, err)
	require.NoError(t, stdmldsa.Verify(pk, msg, sig.Bytes(), nil))
	require.NoError(t, sk.Public().VerifyRaw(msg, sig))
	require.Error(t, sk.Public().Verify(msg, sig))
}
