package bud

import (
	"bytes"
	"encoding/binary"
	"fmt"
	"math/rand"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/sei-protocol/sei-chain/giga/apphash"
)

func TestBUDProofVerifiesEveryLeaf(t *testing.T) {
	rng := rand.New(rand.NewSource(2))
	for count := 1; count <= 17; count++ {
		budlets := randomBudlets(t, rng, count)
		budHash := budHashOf(t, budlets)

		for index, budlet := range budlets {
			proof := mustNewBUDProof(t, budlets, budlet.Key())
			require.Equal(t, budlet, proof.Budlet())
			require.Equal(t, uint64(count), proof.Count())
			require.Equal(t, uint64(index), proof.Index())
			proofHash, err := proof.ComputeBUDHash()
			require.NoError(t, err, "count %d index %d", count, index)
			require.Equal(t, budHash, proofHash, "count %d index %d", count, index)

			deserialized, err := DeserializeBUDProof(proof.Serialize())
			require.NoError(t, err, "count %d index %d", count, index)
			require.Equal(t, proof, deserialized, "count %d index %d", count, index)
		}
	}
}

func TestNewBUDProofOfAbsentKey(t *testing.T) {
	proof, found, err := NewBUDProof(threeBudlets(t), []byte("evm/bb"), RawValue, RawValue)
	require.NoError(t, err)
	require.False(t, found)
	require.Nil(t, proof)
}

// TestBUDProofRejectsTampering requires every single-field alteration of a serialized BUD proof either to fail to
// deserialize or to compute a BUD hash other than the one claimed.
func TestBUDProofRejectsTampering(t *testing.T) {
	rng := rand.New(rand.NewSource(3))
	for _, count := range []int{1, 2, 3, 5, 8, 13} {
		budlets := randomBudlets(t, rng, count)
		budHash := budHashOf(t, budlets)

		for index, budlet := range budlets {
			proof := mustNewBUDProof(t, budlets, budlet.Key())
			claims := tamperedBUDProofClaims(budHash, proof)
			hashedProof := mustNewHashedBUDProof(t, budlets, budlet.Key())
			for name, claim := range tamperedBUDProofClaims(budHash, hashedProof) {
				claims["hashed "+name] = claim
			}
			for name, tampered := range claims {
				deserialized, err := DeserializeBUDProof(tampered.proof.Serialize())
				if err != nil {
					continue
				}
				proofHash, err := deserialized.ComputeBUDHash()
				require.NoError(t, err, "count %d index %d: %s", count, index, name)
				require.NotEqual(t, tampered.budHash, proofHash,
					"count %d index %d: %s", count, index, name)
			}
		}
	}
}

// budProofClaim is a BUD proof and the BUD hash it is claimed to compute.
type budProofClaim struct {
	// The BUD hash the proof's budlet is claimed to be under.
	budHash apphash.BUDHash

	// The proof of the claim.
	proof *BUDProof
}

// tamperedBUDProofClaims returns, by name, every single-field alteration of a valid claim.
func tamperedBUDProofClaims(budHash apphash.BUDHash, proof *BUDProof) map[string]budProofClaim {
	claims := make(map[string]budProofClaim)
	alter := func(name string, change func(claim *budProofClaim)) {
		proofCopy := *proof
		proofCopy.budlet.key = bytes.Clone(proof.budlet.key)
		proofCopy.budlet.value.payload = bytes.Clone(proof.budlet.value.payload)
		proofCopy.budlet.previousValue.payload = bytes.Clone(proof.budlet.previousValue.payload)
		proofCopy.siblings = append([][32]byte(nil), proof.siblings...)
		claim := budProofClaim{budHash: budHash, proof: &proofCopy}
		change(&claim)
		claims[name] = claim
	}

	alter("BUD hash", func(claim *budProofClaim) { claim.budHash[0] ^= 1 })
	alter("key", func(claim *budProofClaim) { claim.proof.budlet.key[0] ^= 1 })
	alter("not-modified-since height", func(claim *budProofClaim) { claim.proof.budlet.notModifiedSince ^= 1 })
	alter("value", func(claim *budProofClaim) { tamperBudletValue(&claim.proof.budlet.value) })
	alter("previous value", func(claim *budProofClaim) { tamperBudletValue(&claim.proof.budlet.previousValue) })
	alter("count up", func(claim *budProofClaim) { claim.proof.count++ })
	if proof.count > proof.index+1 {
		alter("count down", func(claim *budProofClaim) { claim.proof.count-- })
		alter("index up", func(claim *budProofClaim) { claim.proof.index++ })
	}
	if proof.index > 0 {
		alter("index down", func(claim *budProofClaim) { claim.proof.index-- })
	}
	for i := range proof.siblings {
		alter(fmt.Sprintf("sibling %d", i), func(claim *budProofClaim) { claim.proof.siblings[i][0] ^= 1 })
	}
	alter("extra sibling", func(claim *budProofClaim) {
		claim.proof.siblings = append(claim.proof.siblings, [32]byte{})
	})
	if len(proof.siblings) > 0 {
		alter("missing sibling", func(claim *budProofClaim) {
			claim.proof.siblings = claim.proof.siblings[:len(claim.proof.siblings)-1]
		})
	}
	return claims
}

// tamperBudletValue changes a budlet value: it extends a payload by one byte, or flips a bit of a hash.
func tamperBudletValue(value *budletValue) {
	if value.form == HashedValue {
		value.hash[0] ^= 1
		return
	}
	value.payload = append(value.payload, 0)
}

func TestDeserializeBUDProofRejectsMalformedInput(t *testing.T) {
	budlet := newTestBudlet(t, "evm/a", []byte{0x01}, []byte{}, 0).Serialize()
	serialize := func(version uint8, budVersion uint8, count uint64, index uint64, siblings int) []byte {
		data := append([]byte{version, budVersion}, budlet...)
		data = binary.BigEndian.AppendUint64(data, count)
		data = binary.BigEndian.AppendUint64(data, index)
		return append(data, make([]byte, 32*siblings)...)
	}
	valid := serialize(budProofVersion, budVersion, 3, 0, 2)
	_, err := DeserializeBUDProof(valid)
	require.NoError(t, err)

	testCases := map[string][]byte{
		"empty":                   nil,
		"unsupported version":     serialize(budProofVersion+1, budVersion, 3, 0, 2),
		"unsupported BUD version": serialize(budProofVersion, budVersion+1, 3, 0, 2),
		"malformed budlet":        append([]byte{budProofVersion, budVersion}, 0xff, 0xff, 0xff, 0xff),
		"index equals count":      serialize(budProofVersion, budVersion, 3, 3, 2),
		"zero count":              serialize(budProofVersion, budVersion, 0, 0, 0),
		"missing sibling":         serialize(budProofVersion, budVersion, 3, 0, 1),
		"extra sibling":           serialize(budProofVersion, budVersion, 3, 0, 3),
		"partial sibling":         valid[:len(valid)-1],
	}
	for length := 0; length < budProofBudletOffset+len(budlet)+budProofPositionSize; length++ {
		testCases[fmt.Sprintf("truncated to %d bytes", length)] = valid[:length]
	}
	for name, data := range testCases {
		t.Run(name, func(t *testing.T) {
			_, err := DeserializeBUDProof(data)
			require.Error(t, err)
		})
	}
}
