package receipthash

import (
	"encoding/hex"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/sei-protocol/sei-chain/giga/apphash/merkle"
)

// specLogsRoots are the logs roots of the receipts of specHashableReceipts(), as the specification's test vectors
// give them.
var specLogsRoots = []string{
	"c6ab01a590f123c121f3dad8fcc5e8a59ef73156492f384931e0158cd6d12e4e",
	"e3b0c44298fc1c149afbf4c8996fb92427ae41e4649b934ca495991b7852b855",
	"17cfcd0320b8675c9e08a6306059ce867f9e113f50c52f987a81cc2abdc4d71c",
}

// TestReceiptHashSpecVector pins every value of the receipt hash test vectors in receipt_hash_spec.md.
func TestReceiptHashSpecVector(t *testing.T) {
	zeros := strings.Repeat("00", 32)
	logLeaves := []string{
		"1111111111111111111111111111111111111111" + "01" + strings.Repeat("22", 32) + zeros + zeros + zeros +
			"beef",
		"3333333333333333333333333333333333333333" + "00" + zeros + zeros + zeros + zeros,
	}
	wantLogLeafHashes := []string{
		"6a48e5f7482a83cce3f20dc483d0a13ccc1957972854f3404e493177c1c663d5",
		"17cfcd0320b8675c9e08a6306059ce867f9e113f50c52f987a81cc2abdc4d71c",
	}
	receiptLeaves := []string{
		"01" + strings.Repeat("aa", 32) + "88a401" + "02" +
			"02" + strings.Repeat("44", 20) + "01" + strings.Repeat("55", 20) + "00" +
			"00000000000000003b9aca00" +
			specLogsRoots[0],
		"00" + strings.Repeat("bb", 32) + "90a10f" + "00" +
			"00" + strings.Repeat("66", 20) + "01" + strings.Repeat("55", 20) + "00" +
			"000000000000000000000007" +
			specLogsRoots[1],
		"01" + strings.Repeat("cc", 32) + "d08603" + "01" +
			"02" + strings.Repeat("44", 20) + "00" + "01" + strings.Repeat("77", 20) +
			"00000000000000003b9aca00" +
			specLogsRoots[2],
	}
	wantReceiptLeafHashes := []string{
		"cd235502764bf0053a9e11aef8ac8b606cbf89a075cd82bd05ccee7b7c39259a",
		"45c0a1b8ee9817a4fb932dbc808190176577bb083774c0e455805eb2974cf143",
		"2071c50954d5f6e77e4ac4f91e22d5ba306989a07e2e713ac6d191e99f5c431e",
	}
	inner01 := "c2d708085ed6eb51f1ed2a6dce8ebf5541440b112bcdf7e4c07fea6f2eca97c6"
	root := "25008bac2a8be95ec8700d2fdca294c5caab886e340a0c9364ce93c1a0d5af54"
	receiptHashes := []string{
		"9f16add2e709f5ab1f19738f6582eec8caf098a8621da124e611149602db86dd",
		"0fb6fc395bf510ce75a320f0b64e0108ebeb717d472e37ca3d3567e870c089e4",
		"043f4cf6df59862a97fa3386694e3590b1c38e2cdd8edfd4ef4cff776532acdb",
		"53654830f2503e000ff55116cf9453518727b19a1fe7736ec415b9806969d257",
	}

	log0, log1 := specHashableLogs()
	for i, log := range []HashableLog{log0, log1} {
		leaf := appendLogLeaf(nil, log.address, log.topics, log.data)
		require.Equal(t, logLeaves[i], hex.EncodeToString(leaf), "log %d leaf", i)
		leafHash := merkle.MerkleLeafHash(leaf)
		require.Equal(t, wantLogLeafHashes[i], hex.EncodeToString(leafHash[:]), "log %d leaf hash", i)
	}

	receipts := specHashableReceipts()
	leafHashes := make([][32]byte, 0, len(receipts))
	for i := range receipts {
		logHashes, _ := logLeafHashes(receipts[i].logs, nil)
		logsRoot := merkle.MerkleRoot(logHashes)
		require.Equal(t, specLogsRoots[i], hex.EncodeToString(logsRoot[:]), "receipt %d logs root", i)
		leaf := appendReceiptLeaf(nil, &receipts[i], uint64(len(receipts[i].logs)), logsRoot)
		require.Equal(t, receiptLeaves[i], hex.EncodeToString(leaf), "receipt %d leaf", i)
		leafHash := merkle.MerkleLeafHash(leaf)
		require.Equal(t, wantReceiptLeafHashes[i], hex.EncodeToString(leafHash[:]), "receipt %d leaf hash", i)
		leafHashes = append(leafHashes, leafHash)
	}
	computedInner01 := merkle.MerkleInnerHash(leafHashes[0], leafHashes[1])
	require.Equal(t, inner01, hex.EncodeToString(computedInner01[:]))
	computedRoot := merkle.MerkleRoot(leafHashes)
	require.Equal(t, root, hex.EncodeToString(computedRoot[:]))

	for count := 0; count <= len(receipts); count++ {
		receiptHash := ComputeReceiptHash(receipts[:count])
		require.Equal(t, receiptHashes[count], hex.EncodeToString(receiptHash[:]), "%d receipts", count)
	}

	for i := range receipts {
		proof, err := BuildReceiptProof(receipts, i)
		require.NoError(t, err, "receipt %d", i)
		proofHash, err := proof.ComputeReceiptHash()
		require.NoError(t, err, "receipt %d proof", i)
		require.Equal(t, receiptHashes[3], hex.EncodeToString(proofHash[:]), "receipt %d proof", i)
		for j := range receipts[i].logs {
			logProof, err := BuildLogProof(receipts, i, j)
			require.NoError(t, err, "receipt %d log %d", i, j)
			logProofHash, err := logProof.ComputeReceiptHash()
			require.NoError(t, err, "receipt %d log %d proof", i, j)
			require.Equal(t, receiptHashes[3], hex.EncodeToString(logProofHash[:]),
				"receipt %d log %d proof", i, j)
		}
	}
}
