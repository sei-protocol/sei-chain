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
// operator 0x02 x20, old address 0x01 x20 (empty on creation) and the
// ML-DSA-44 key of seed "vector" on chain pacific-1.
func TestValidatorKeyMessageVectors(t *testing.T) {
	pk := TestPrivKey(KeyTypeMLDSA44, []byte("vector")).Public()
	operator, old := bytes.Repeat([]byte{2}, 20), bytes.Repeat([]byte{1}, 20)
	for _, tc := range []struct {
		kind   byte
		old    []byte
		nonce  uint64
		digest string
	}{
		{AuthKindValPop, nil, 0, "b96fb5905d31f4dda6492412ddf0d44d9fe95e9a890f788b7302cfbcb5a3a780"},
		{AuthKindValRotate, old, 1, "601fec5a04005a20843db6f0834e57a15f529e43677d044cc81676dfc9718f55"},
		{AuthKindValDecommit, old, 300, "7bd9bbe42f9f82291f9e6fad2f4200dddbc6124d45f0ae94f241bf82520a9978"},
		{AuthKindValActivate, old, 2, "66905d95b980fde495a58f6916efdd761b5e7b0a4d806e13f5a7ab0fddbdf04b"},
	} {
		msg, err := ValidatorKeyMessage(tc.kind, "pacific-1", operator, tc.old, tc.nonce, pk)
		require.NoError(t, err)
		require.Equal(t, tc.digest, hex.EncodeToString(msg), "kind %#x", tc.kind)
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
