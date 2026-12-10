package receipthash

import (
	"encoding/hex"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/sei-protocol/sei-chain/giga/apphash/merkle"
)

// specLogsRoots are the logs roots of the receipts of specReceipts(), as the specification's test vectors give them.
var specLogsRoots = []string{
	"c6ab01a590f123c121f3dad8fcc5e8a59ef73156492f384931e0158cd6d12e4e",
	"e3b0c44298fc1c149afbf4c8996fb92427ae41e4649b934ca495991b7852b855",
	"17cfcd0320b8675c9e08a6306059ce867f9e113f50c52f987a81cc2abdc4d71c",
}

// specVMError is the hex of the VM error of the second receipt of specReceipts().
var specVMError = hex.EncodeToString([]byte("execution reverted"))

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
			"02" + strings.Repeat("44", 20) + "01" + strings.Repeat("55", 20) + "00" + "8094ebdc03" + "00" +
			specLogsRoots[0],
		"00" + strings.Repeat("bb", 32) + "90a10f" + "00" +
			"00" + strings.Repeat("66", 20) + "01" + strings.Repeat("55", 20) + "00" + "07" +
			"12" + specVMError + specLogsRoots[1],
		"01" + strings.Repeat("cc", 32) + "d08603" + "01" +
			"02" + strings.Repeat("44", 20) + "00" + "01" + strings.Repeat("77", 20) + "8094ebdc03" + "00" +
			specLogsRoots[2],
	}
	wantReceiptLeafHashes := []string{
		"1f5db0004a3d62d46712fc77f293c65173c6e2b20d356d21db69dbbaacd5ebda",
		"4f1ff35005a4bc2ce36ebac9ad60dce9c943c7d8a9b3b7b0927f22b6de2a2f13",
		"47abfd2a1cbe8b322b573f6fb7f8ed39178bcbd8ee70e86e3ba36845d78b69c6",
	}
	inner01 := "5947de6a4689d320242f6634f7b3cf13cb6310392bbbb841b06093393bfb66cf"
	root := "c9e852382370f1a007abe4aa4f582876309a4bf195ea64c9aa48c97d85bb2d49"
	receiptHashes := []string{
		"9f16add2e709f5ab1f19738f6582eec8caf098a8621da124e611149602db86dd",
		"16472f7c2d6e99c62445093323ec694160d8618e5469cf365b9b78b6ed0cee49",
		"997eb4365fe3a9b3f7fb00f9cb973de90dc88c5424c9495cc99149a02984c010",
		"c33e843ff719358326e072541b5b52615d6603280057f7accc9d77d01f18ba56",
	}

	log0, log1 := specLogs()
	for i, log := range []HashableLog{log0, log1} {
		leaf := appendLogLeaf(nil, log.Address, log.Topics, log.Data)
		require.Equal(t, logLeaves[i], hex.EncodeToString(leaf), "log %d leaf", i)
		leafHash := merkle.MerkleLeafHash(leaf)
		require.Equal(t, wantLogLeafHashes[i], hex.EncodeToString(leafHash[:]), "log %d leaf hash", i)
	}

	receipts := specReceipts()
	leafHashes := make([][32]byte, 0, len(receipts))
	for i := range receipts {
		logHashes, _ := logLeafHashes(receipts[i].Logs, nil)
		logsRoot := merkle.MerkleRoot(logHashes)
		require.Equal(t, specLogsRoots[i], hex.EncodeToString(logsRoot[:]), "receipt %d logs root", i)
		leaf := appendReceiptLeaf(nil, &receipts[i], uint64(len(receipts[i].Logs)), logsRoot)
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
		receiptHash, err := ComputeReceiptHash(receipts[:count])
		require.NoError(t, err)
		require.Equal(t, receiptHashes[count], hex.EncodeToString(receiptHash[:]), "%d receipts", count)
	}

	for i := range receipts {
		proof, err := BuildReceiptProof(receipts, i)
		require.NoError(t, err, "receipt %d", i)
		proofHash, err := proof.ComputeReceiptHash()
		require.NoError(t, err, "receipt %d proof", i)
		require.Equal(t, receiptHashes[3], hex.EncodeToString(proofHash[:]), "receipt %d proof", i)
		for j := range receipts[i].Logs {
			logProof, err := BuildLogProof(receipts, i, j)
			require.NoError(t, err, "receipt %d log %d", i, j)
			logProofHash, err := logProof.ComputeReceiptHash()
			require.NoError(t, err, "receipt %d log %d proof", i, j)
			require.Equal(t, receiptHashes[3], hex.EncodeToString(logProofHash[:]),
				"receipt %d log %d proof", i, j)
		}
	}
}

// TestReceiptSerializationSpecVector pins every value of the serialization test vectors in receipt_hash_spec.md.
func TestReceiptSerializationSpecVector(t *testing.T) {
	serializedReceipts := []string{
		"01" +
			"01" + strings.Repeat("aa", 32) + "88a401" + "02" +
			"02" + strings.Repeat("44", 20) + "01" + strings.Repeat("55", 20) + "00" + "8094ebdc03" + "00" +
			strings.Repeat("11", 20) + "01" + strings.Repeat("22", 32) + "02" + "beef" +
			strings.Repeat("33", 20) + "00" + "00",
		"01" +
			"00" + strings.Repeat("bb", 32) + "90a10f" + "00" +
			"00" + strings.Repeat("66", 20) + "01" + strings.Repeat("55", 20) + "00" + "07" +
			"12" + specVMError,
		"01" +
			"01" + strings.Repeat("cc", 32) + "d08603" + "01" +
			"02" + strings.Repeat("44", 20) + "00" + "01" + strings.Repeat("77", 20) + "8094ebdc03" + "00" +
			strings.Repeat("33", 20) + "00" + "00",
	}
	serializedBlock := "01" + "03" +
		"a501" + serializedReceipts[0] +
		"65" + serializedReceipts[1] +
		"6d" + serializedReceipts[2]

	receipts := specReceipts()
	for i, receipt := range receipts {
		serialized, err := SerializeReceipt(receipt)
		require.NoError(t, err, "receipt %d", i)
		require.Equal(t, serializedReceipts[i], hex.EncodeToString(serialized), "receipt %d", i)
	}
	serialized, err := SerializeReceipts(receipts)
	require.NoError(t, err)
	require.Equal(t, serializedBlock, hex.EncodeToString(serialized))
}
