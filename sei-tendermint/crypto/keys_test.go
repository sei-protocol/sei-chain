package crypto

import (
	"errors"
	"testing"

	"github.com/sei-protocol/sei-chain/sei-tendermint/internal/jsontypes"
	tmbytes "github.com/sei-protocol/sei-chain/sei-tendermint/libs/bytes"
	"github.com/sei-protocol/sei-chain/sei-tendermint/libs/utils/require"
)

func testKeys() []PrivKey {
	keys := make([]PrivKey, 0, len(KeyTypes))
	for _, kt := range KeyTypes {
		keys = append(keys, TestPrivKey(kt, []byte("keys-test-"+kt)))
	}
	return keys
}

func TestSignVerify(t *testing.T) {
	msg := []byte("vote sign bytes")
	for _, sk := range testKeys() {
		t.Run(string(sk.Type()), func(t *testing.T) {
			pk := sk.Public()
			require.Equal(t, sk.Type(), pk.Type())
			sig := sk.Sign(msg)
			require.Equal(t, SignatureSize(pk.Type()), len(sig.Bytes()))
			require.NoError(t, pk.Verify(msg, sig))
			require.True(t, errors.As(pk.Verify([]byte("other"), sig), new(ErrBadSig)))

			parsed, err := SigFromBytes(sig.Bytes())
			require.NoError(t, err)
			require.Equal(t, sig.Bytes(), parsed.Bytes())
			require.NoError(t, pk.Verify(msg, parsed))
		})
	}
}

func TestVerifyRejectsOtherScheme(t *testing.T) {
	msg := []byte("vote sign bytes")
	keys := testKeys()
	for _, signer := range keys {
		sig := signer.Sign(msg)
		for _, verifier := range keys {
			if verifier.Type() == signer.Type() {
				continue
			}
			require.True(t, errors.As(verifier.Public().Verify(msg, sig), new(ErrBadSig)), "%s sig, %s key", signer.Type(), verifier.Type())
		}
	}
}

func TestProtoRoundTrip(t *testing.T) {
	for _, sk := range testKeys() {
		pk := sk.Public()
		got, err := PubKeyFromProto(PubKeyToProto(pk))
		require.NoError(t, err)
		require.Equal(t, pk, got)
		require.Equal(t, pk.Address(), got.Address())
	}
}

type unknownPubKey struct{}

func (unknownPubKey) Bytes() []byte             { return []byte{1} }
func (unknownPubKey) Address() tmbytes.HexBytes { return nil }
func (unknownPubKey) Type() string              { return "unknown" }
func (unknownPubKey) TypeTag() string           { return "unknown" }
func (unknownPubKey) String() string            { return "unknown" }

func TestPubKeyToProtoRejectsUnknownType(t *testing.T) {
	require.Panics(t, func() { PubKeyToProto(PubKey{k: unknownPubKey{}}) })
}

func TestZeroPubKeyProtoRoundTrip(t *testing.T) {
	got, err := PubKeyFromProto(PubKeyToProto(PubKey{}))
	require.NoError(t, err)
	require.Equal(t, PubKey{}, got)
}

func TestTaggedJSONRoundTrip(t *testing.T) {
	msg := []byte("vote sign bytes")
	for _, sk := range testKeys() {
		pk := sk.Public()
		raw, err := jsontypes.Marshal(pk)
		require.NoError(t, err)
		var gotPub PubKey
		require.NoError(t, jsontypes.Unmarshal(raw, &gotPub))
		require.Equal(t, pk, gotPub)

		raw, err = jsontypes.Marshal(sk)
		require.NoError(t, err)
		var gotPriv PrivKey
		require.NoError(t, jsontypes.Unmarshal(raw, &gotPriv))
		require.Equal(t, pk, gotPriv.Public())
		require.NoError(t, pk.Verify(msg, gotPriv.Sign(msg)))
	}
}

func TestBatchVerifierMixed(t *testing.T) {
	keys := testKeys()
	msgs := [][]byte{[]byte("a"), []byte("b"), []byte("c"), []byte("d"), []byte("e"), []byte("f")}
	sigs := make([]Sig, len(msgs))
	for i, m := range msgs {
		sigs[i] = keys[i%len(keys)].Sign(m)
	}

	bv := NewBatchVerifier()
	for i, m := range msgs {
		bv.Add(keys[i%len(keys)].Public(), m, sigs[i])
	}
	require.NoError(t, bv.Verify())

	for bad := range msgs {
		bv := NewBatchVerifier()
		for i, m := range msgs {
			if i == bad {
				m = []byte("tampered")
			}
			bv.Add(keys[i%len(keys)].Public(), m, sigs[i])
		}
		err := bv.Verify()
		var badSig ErrBadSig
		ok := errors.As(err, &badSig)
		require.True(t, ok, "error %T", err)
		require.Equal(t, bad, badSig.Idx)
	}
}

func TestZeroEd25519EqualsZeroValue(t *testing.T) {
	pk, err := PubKeyFromBytes(KeyTypeEd25519, make([]byte, 32))
	require.NoError(t, err)
	require.True(t, pk == PubKey{})

	sig, err := SigFromBytes(make([]byte, SignatureSize(KeyTypeEd25519)))
	require.NoError(t, err)
	require.True(t, sig == Sig{})
}
