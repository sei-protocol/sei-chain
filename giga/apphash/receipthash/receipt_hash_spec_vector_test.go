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
		"01" + strings.Repeat("aa", 32) + "00" + "88a401" + "02" +
			"02" + strings.Repeat("44", 20) + "01" + strings.Repeat("55", 20) + "00" + "8094ebdc03" + "00" +
			specLogsRoots[0],
		"00" + strings.Repeat("bb", 32) + "02" + "90a10f" + "00" +
			"00" + strings.Repeat("66", 20) + "01" + strings.Repeat("55", 20) + "00" + "07" +
			"12" + specVMError + specLogsRoots[1],
		"01" + strings.Repeat("cc", 32) + "03" + "d08603" + "01" +
			"02" + strings.Repeat("44", 20) + "00" + "01" + strings.Repeat("77", 20) + "8094ebdc03" + "00" +
			specLogsRoots[2],
	}
	wantReceiptLeafHashes := []string{
		"8091ca9cb87a2880dcfae1b1847ebde520a834ed7f0b2e9a4182175ec3b14adb",
		"7ce70950dbdc5b4b5f368f4eb7e51ef4911bbc8658a5859c8cc6a72304935f7b",
		"16a3a50e83deb4eb16bcd1cc7ec91477e4a97dfd309e571bef8fc7a6ae43f0d4",
	}
	inner01 := "22477f3712b857d203715a0adbffa769a8cd337bb26aedbfb44c569cacdc3836"
	root := "ad9160c31108072f692037030a33f83ea5b8bc44e42b5195169f851ca44fa416"
	receiptHashes := []string{
		"9f16add2e709f5ab1f19738f6582eec8caf098a8621da124e611149602db86dd",
		"cbedc300d9a794f1b915d8e99b782724ea9ab57773c402b80416da6ded8c2321",
		"d47aca6dbe8c552af7ef02c2ff2a5d514d57656bed30c2d8888e364935e115d0",
		"8af51e1985dfc7a4bfbef097bfede10468569000e94f620049ada9fed6ed1786",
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
			"01" + strings.Repeat("aa", 32) + "00" + "88a401" + "02" +
			"02" + strings.Repeat("44", 20) + "01" + strings.Repeat("55", 20) + "00" + "8094ebdc03" + "00" +
			strings.Repeat("11", 20) + "01" + strings.Repeat("22", 32) + "02" + "beef" +
			strings.Repeat("33", 20) + "00" + "00",
		"01" +
			"00" + strings.Repeat("bb", 32) + "02" + "90a10f" + "00" +
			"00" + strings.Repeat("66", 20) + "01" + strings.Repeat("55", 20) + "00" + "07" +
			"12" + specVMError,
		"01" +
			"01" + strings.Repeat("cc", 32) + "03" + "d08603" + "01" +
			"02" + strings.Repeat("44", 20) + "00" + "01" + strings.Repeat("77", 20) + "8094ebdc03" + "00" +
			strings.Repeat("33", 20) + "00" + "00",
	}
	serializedBlock := "01" + "03" +
		"a601" + serializedReceipts[0] +
		"66" + serializedReceipts[1] +
		"6e" + serializedReceipts[2]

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
