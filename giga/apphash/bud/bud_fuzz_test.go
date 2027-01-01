package bud

import (
	"bytes"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/sei-protocol/sei-chain/giga/apphash"
	"github.com/sei-protocol/sei-chain/giga/apphash/validatorset"
)

// budFuzzSeeds holds serialized objects of each kind, built from the bud_spec.md test vectors.
type budFuzzSeeds struct {
	// Serialized budlets.
	budlets [][]byte

	// Serialized BUD proofs.
	proofs [][]byte

	// Serialized BUD state proofs.
	stateProofs [][]byte

	// Serialized signed state proofs.
	signedStateProofs [][]byte
}

// newBUDFuzzSeeds returns the serialized budlets, BUD proofs, and BUD state proofs of the bud_spec.md
// test vectors.
func newBUDFuzzSeeds(f *testing.F) budFuzzSeeds {
	f.Helper()

	newBudlet := func(key string, value []byte, previousValue []byte, notModifiedSince uint64) *Budlet {
		budlet, err := NewBudlet([]byte(key), value, previousValue, notModifiedSince)
		require.NoError(f, err)
		return budlet
	}
	buildProof := func(budlets []*Budlet, key string) *BUDProof {
		proof, found, err := NewBUDProof(budlets, []byte(key), RawValue, RawValue)
		require.NoError(f, err)
		require.True(f, found)
		return proof
	}
	filled := func(b byte) [32]byte {
		return [32]byte(bytes.Repeat([]byte{b}, 32))
	}

	budlets := []*Budlet{
		newBudlet("evm/a", []byte{0x00, 0xaa, 0xbb}, []byte{0x00, 0xaa}, 0),
		newBudlet("evm/b", []byte{0x00, 0xbb, 0xcc}, []byte{0x00, 0xbb}, 7),
		newBudlet("evm/c", []byte{0x00, 0xcc}, []byte{}, 8),
	}
	treeHash, err := ComputeBUDTreeHash(budlets)
	require.NoError(f, err)
	budHash := ComputeBUDHash(uint64(len(budlets)), treeHash)
	appHashData := apphash.NewAppHashData(
		0x1112131415161718, 9, 4, filled(0xa9), filled(0xb9), budHash, filled(0xd9), filled(0xe9))
	stateProof, err := NewBUDStateProof(appHashData, buildProof(budlets, "evm/b"))
	require.NoError(f, err)

	var seeds budFuzzSeeds
	for _, budlet := range budlets {
		seeds.budlets = append(seeds.budlets, budlet.Serialize())
		seeds.proofs = append(seeds.proofs, buildProof(budlets, string(budlet.Key())).Serialize())
	}
	seeds.stateProofs = [][]byte{mustSerializeBUDStateProof(f, stateProof)}

	hashedProof, found, err := NewBUDProof(budlets, []byte("evm/b"), RawValue, HashedValue)
	require.NoError(f, err)
	require.True(f, found)
	seeds.proofs = append(seeds.proofs, hashedProof.Serialize())
	seeds.budlets = append(seeds.budlets, hashedProof.Budlet().Serialize())
	hashedStateProof, err := NewBUDStateProof(appHashData, hashedProof)
	require.NoError(f, err)
	seeds.stateProofs = append(seeds.stateProofs, mustSerializeBUDStateProof(f, hashedStateProof))

	digest := AppVoteDigest(appHashData)
	signature := validatorset.NewTestSigner(1).Sign(digest[:])
	signedStateProof, err := NewSignedStateProof(stateProof, []validatorset.Signature{signature})
	require.NoError(f, err)
	serializedSignedStateProof, err := signedStateProof.Serialize()
	require.NoError(f, err)
	seeds.signedStateProofs = [][]byte{serializedSignedStateProof}
	return seeds
}

// FuzzDeserializeBudlet requires DeserializeBudlet() never to panic, and every budlet it accepts to serialize back
// to the same bytes.
func FuzzDeserializeBudlet(f *testing.F) {
	for _, seed := range newBUDFuzzSeeds(f).budlets {
		f.Add(seed)
	}
	f.Fuzz(func(t *testing.T, data []byte) {
		budlet, err := DeserializeBudlet(data)
		if err != nil {
			return
		}
		require.Equal(t, data, budlet.Serialize())
	})
}

// FuzzDeserializeBUDProof requires DeserializeBUDProof() never to panic, and every BUD proof it accepts to
// serialize back to the same bytes and compute a BUD hash.
func FuzzDeserializeBUDProof(f *testing.F) {
	for _, seed := range newBUDFuzzSeeds(f).proofs {
		f.Add(seed)
	}
	f.Fuzz(func(t *testing.T, data []byte) {
		proof, err := DeserializeBUDProof(data)
		if err != nil {
			return
		}
		require.Equal(t, data, proof.Serialize())
		_, err = proof.ComputeBUDHash()
		require.NoError(t, err)
	})
}

// FuzzDeserializeBUDStateProof requires DeserializeBUDStateProof() never to panic, and every BUD state proof it
// accepts to serialize back to the same bytes and answer for the heights it covers.
func FuzzDeserializeBUDStateProof(f *testing.F) {
	for _, seed := range newBUDFuzzSeeds(f).stateProofs {
		f.Add(seed)
	}
	f.Fuzz(func(t *testing.T, data []byte) {
		stateProof, err := DeserializeBUDStateProof(data)
		if err != nil {
			return
		}
		require.Equal(t, data, mustSerializeBUDStateProof(t, stateProof))
		_ = stateProof.AppHash()
		_, covered := stateProof.ValueAt(stateProof.EndHeight())
		_, raw := stateProof.budProof.budlet.Value()
		require.Equal(t, raw, covered)
		_, covered = stateProof.ValueAt(stateProof.StartHeight())
		_, raw = stateProof.budProof.budlet.PreviousValue()
		require.Equal(t, raw, covered)
	})
}

// FuzzDeserializeSignedStateProof requires DeserializeSignedStateProof() never to panic, and every signed state proof
// it accepts to serialize back to the same bytes and to verify, or fail to, without panicking.
func FuzzDeserializeSignedStateProof(f *testing.F) {
	for _, seed := range newBUDFuzzSeeds(f).signedStateProofs {
		f.Add(seed)
	}
	signer := validatorset.NewTestSigner(1)
	validators, err := validatorset.NewValidatorSet(4, []validatorset.Validator{signer.Validator(1)})
	require.NoError(f, err)
	f.Fuzz(func(t *testing.T, data []byte) {
		proof, err := DeserializeSignedStateProof(data)
		if err != nil {
			return
		}
		serialized, err := proof.Serialize()
		require.NoError(t, err)
		require.Equal(t, data, serialized)
		_ = proof.Verify(validators)
	})
}
