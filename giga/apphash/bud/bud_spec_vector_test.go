package bud

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/sei-protocol/sei-chain/giga/apphash"
	"github.com/sei-protocol/sei-chain/giga/apphash/merkle"
)

// TestBUDSpecVector pins every value of the budlet, BUD tree, BUD hash, and BUD proof test vectors in bud_spec.md.
func TestBUDSpecVector(t *testing.T) {
	budlets := specBudlets(t)
	serializations := []string{
		"00000005" + "65766d2f61" + "00" + "00000003" + "00aabb" + "00" + "00000002" + "00aa" +
			"0000000000000000",
		"00000005" + "65766d2f62" + "00" + "00000003" + "00bbcc" + "00" + "00000002" + "00bb" +
			"0000000000000007",
		"00000005" + "65766d2f63" + "00" + "00000002" + "00cc" + "00" + "00000000" + "" + "0000000000000008",
	}
	valueHashes := []string{
		"12cc7f777c6213cec843bd1056ed1e2e1677c8f728e0b1d28d84000f53882d7e",
		"b7def561706eb21ed28e71730eeae35d57cb6ee52f3c2bff0c72889bd1a308a7",
		"059efd932f342677da2e960ada869a7c919c33f6914b14b3e89e34ee83b082af",
	}
	previousValueHashes := []string{
		"d2c79d9973bfdaa70e406338d4f4b77e4941dbf90fa84bbbe6769808587528ad",
		"dc2c7a7769a112d344c00361fa09941de6812da7bf0c7e7d83e47ec0618cc530",
		"e3b0c44298fc1c149afbf4c8996fb92427ae41e4649b934ca495991b7852b855",
	}
	leafHashes := []string{
		"6b9f1e549e81ff7920385f3e882c1ab5b190b7be2b97c45c8d24f89ce0c8588f",
		"da968c2f42ea8d0a4bcb633cd682c82f09dd0ece9871186d9ad8eccc354bf770",
		"76612e664d90ddfd00d65c102c30b68aa3378016a88889e91ad00e071aed8957",
	}
	inner01 := "ad9dee32fa2e14c28c49decff305e3e1f01e2e6804376fd87610a4735c2209c3"
	root := "69c9690815be6fa213d24dc43e5532e605dcbacc67d530935c8d6becabce0864"
	budHash := specBUDHash
	proofs := []string{
		"01" + "01" + serializations[0] + "0000000000000003" + "0000000000000000" +
			leafHashes[1] + leafHashes[2],
		"01" + "01" + serializations[1] + "0000000000000003" + "0000000000000001" +
			leafHashes[0] + leafHashes[2],
		"01" + "01" + serializations[2] + "0000000000000003" + "0000000000000002" +
			inner01,
	}
	hashedPreviousProof := "01" + "01" +
		"00000005" + "65766d2f62" + "00" + "00000003" + "00bbcc" + "01" + previousValueHashes[1] +
		"0000000000000007" + "0000000000000003" + "0000000000000001" + leafHashes[0] + leafHashes[2]

	leaves := budLeafHashes(budlets)
	for i, budlet := range budlets {
		require.Equal(t, serializations[i], hex.EncodeToString(budlet.Serialize()),
			"budlet %d serialization", i)
		valueHash := budlet.ValueHash()
		require.Equal(t, valueHashes[i], hex.EncodeToString(valueHash[:]), "budlet %d value hash", i)
		previousValueHash := budlet.PreviousValueHash()
		require.Equal(t, previousValueHashes[i], hex.EncodeToString(previousValueHash[:]),
			"budlet %d previous value hash", i)
		require.Equal(t, leafHashes[i], hex.EncodeToString(leaves[i][:]), "budlet %d leaf hash", i)
	}
	computedInner01 := merkle.MerkleInnerHash(leaves[0], leaves[1])
	require.Equal(t, inner01, hex.EncodeToString(computedInner01[:]))
	computedRoot, err := ComputeBUDTreeHash(budlets)
	require.NoError(t, err)
	require.Equal(t, root, hex.EncodeToString(computedRoot[:]))
	computedBUDHash := ComputeBUDHash(uint64(len(budlets)), computedRoot)
	require.Equal(t, budHash, hex.EncodeToString(computedBUDHash[:]))

	for i, budlet := range budlets {
		deserialized, err := DeserializeBudlet(decodeSpecHex(t, serializations[i]))
		require.NoError(t, err, "budlet %d", i)
		require.Equal(t, budlet, deserialized, "budlet %d", i)
	}

	for i, budlet := range budlets {
		proof := mustNewBUDProof(t, budlets, budlet.Key())
		require.Equal(t, proofs[i], hex.EncodeToString(proof.Serialize()), "budlet %d proof", i)
		requireSpecProofComputes(t, proofs[i], proof, budHash)
	}

	proof, found, err := NewBUDProof(budlets, []byte("evm/b"), RawValue, HashedValue)
	require.NoError(t, err)
	require.True(t, found)
	require.Equal(t, hashedPreviousProof, hex.EncodeToString(proof.Serialize()))
	requireSpecProofComputes(t, hashedPreviousProof, proof, budHash)
}

// requireSpecProofComputes requires a serialized BUD proof from bud_spec.md to deserialize to proof and compute
// budHash.
func requireSpecProofComputes(t *testing.T, serialized string, proof *BUDProof, budHash string) {
	t.Helper()

	deserialized, err := DeserializeBUDProof(decodeSpecHex(t, serialized))
	require.NoError(t, err)
	require.Equal(t, proof, deserialized)
	deserializedBUDHash, err := deserialized.ComputeBUDHash()
	require.NoError(t, err)
	require.Equal(t, budHash, hex.EncodeToString(deserializedBUDHash[:]))
}

// specBUDHash is the BUD hash of the BUD hash test vector in bud_spec.md.
const specBUDHash = "260ed4ea9305b0264d91359bcd5fdc2e6e1a1ea81509728a0ed1620a86bd4ca9"

// specBudlets returns the three budlets of the test vectors in bud_spec.md.
func specBudlets(t *testing.T) []*Budlet {
	t.Helper()

	return []*Budlet{
		newTestBudlet(t, "evm/a", []byte{0x00, 0xaa, 0xbb}, []byte{0x00, 0xaa}, 0),
		newTestBudlet(t, "evm/b", []byte{0x00, 0xbb, 0xcc}, []byte{0x00, 0xbb}, 7),
		newTestBudlet(t, "evm/c", []byte{0x00, 0xcc}, []byte{}, 8),
	}
}

// TestBUDSpecEmptyTreeVector pins the BUD tree root and the BUD hash of a block with no budlets in bud_spec.md.
func TestBUDSpecEmptyTreeVector(t *testing.T) {
	budHash := "9725d028d186ff14d54a60658eac9ea435e5bace76d9aa01df155e4e89f1678f"

	computedRoot, err := ComputeBUDTreeHash(nil)
	require.NoError(t, err)
	require.Equal(t, sha256.Sum256(nil), computedRoot)
	computedBUDHash := ComputeBUDHash(0, computedRoot)
	require.Equal(t, budHash, hex.EncodeToString(computedBUDHash[:]))
}

// TestBUDSpecStateProofVector pins every value of the BUD state proof test vector in bud_spec.md.
func TestBUDSpecStateProofVector(t *testing.T) {
	budlets := specBudlets(t)
	appHashData := specAppHashData(t, budlets)
	budProof := mustNewBUDProof(t, budlets, []byte("evm/b"))
	stateProof, err := NewBUDStateProof(appHashData, budProof)
	require.NoError(t, err)

	serializedBUDProof := "01" + "01" +
		"00000005" + "65766d2f62" + "00" + "00000003" + "00bbcc" + "00" + "00000002" + "00bb" +
		"0000000000000007" + "0000000000000003" + "0000000000000001" +
		"6b9f1e549e81ff7920385f3e882c1ab5b190b7be2b97c45c8d24f89ce0c8588f" +
		"76612e664d90ddfd00d65c102c30b68aa3378016a88889e91ad00e071aed8957"
	serializedStateProof := "01" + "000000b9" + specAppHashData9 + serializedBUDProof

	require.Equal(t, specAppHashData9, hex.EncodeToString(mustSerializeAppHashData(t, appHashData)))
	require.Equal(t, serializedBUDProof, hex.EncodeToString(budProof.Serialize()))
	require.Equal(t, serializedStateProof, hex.EncodeToString(mustSerializeBUDStateProof(t, stateProof)))

	deserialized, err := DeserializeBUDStateProof(decodeSpecHex(t, serializedStateProof))
	require.NoError(t, err)
	require.Equal(t, stateProof, deserialized)
	require.Equal(t, uint64(specChainID), deserialized.ChainID())
	require.Equal(t, uint64(7), deserialized.StartHeight())
	require.Equal(t, uint64(9), deserialized.EndHeight())
	appHash := deserialized.AppHash()
	require.Equal(t, specAppHash9, hex.EncodeToString(appHash[:]))

	for _, height := range []uint64{7, 8} {
		value, covered := deserialized.ValueAt(height)
		require.True(t, covered, "height %d", height)
		require.Equal(t, []byte{0x00, 0xbb}, value, "height %d", height)
	}
	value, covered := deserialized.ValueAt(9)
	require.True(t, covered)
	require.Equal(t, []byte{0x00, 0xbb, 0xcc}, value)
	for _, height := range []uint64{6, 10} {
		_, covered := deserialized.ValueAt(height)
		require.False(t, covered, "height %d", height)
	}

	hashedPreviousProof, found, err := NewBUDProof(budlets, []byte("evm/b"), RawValue, HashedValue)
	require.NoError(t, err)
	require.True(t, found)
	hashedStateProof, err := NewBUDStateProof(appHashData, hashedPreviousProof)
	require.NoError(t, err)
	for _, height := range []uint64{7, 8} {
		_, covered := hashedStateProof.ValueAt(height)
		require.False(t, covered, "height %d", height)
	}
	value, covered = hashedStateProof.ValueAt(9)
	require.True(t, covered)
	require.Equal(t, []byte{0x00, 0xbb, 0xcc}, value)
}

const (
	// specChainID is the chain ID of the BUD state proof and signed state proof test vectors in bud_spec.md.
	specChainID = 0x1112131415161718

	// specAppHashData9 is the serialized app hash data of the block of the BUD state proof test vector in
	// bud_spec.md.
	specAppHashData9 = "02" + "1112131415161718" + "0000000000000009" + "0000000000000004" +
		"a9a9a9a9a9a9a9a9a9a9a9a9a9a9a9a9a9a9a9a9a9a9a9a9a9a9a9a9a9a9a9a9" +
		"b9b9b9b9b9b9b9b9b9b9b9b9b9b9b9b9b9b9b9b9b9b9b9b9b9b9b9b9b9b9b9b9" + specBUDHash +
		"d9d9d9d9d9d9d9d9d9d9d9d9d9d9d9d9d9d9d9d9d9d9d9d9d9d9d9d9d9d9d9d9" +
		"e9e9e9e9e9e9e9e9e9e9e9e9e9e9e9e9e9e9e9e9e9e9e9e9e9e9e9e9e9e9e9e9"

	// specAppHash9 is the app hash of specAppHashData9.
	specAppHash9 = "85c5d8d3f164b4fca515058bf7f9431b5f248afa95f6cb2beea86e7fca77230a"
)

// specAppHashData returns the app hash data of the block of the BUD state proof test vector in bud_spec.md: height
// 9 of epoch 4 on specChainID, whose BUD hash commits to budlets.
func specAppHashData(t *testing.T, budlets []*Budlet) *apphash.AppHashData {
	t.Helper()

	filled := func(b byte) [32]byte {
		return [32]byte(bytes.Repeat([]byte{b}, 32))
	}
	return apphash.NewAppHashData(
		specChainID, 9, 4, filled(0xa9), filled(0xb9), budHashOf(t, budlets), filled(0xd9), filled(0xe9))
}

// decodeSpecHex decodes a hex string from bud_spec.md, failing the test if it does not parse.
func decodeSpecHex(t *testing.T, encoded string) []byte {
	t.Helper()

	decoded, err := hex.DecodeString(encoded)
	require.NoError(t, err)
	return decoded
}
