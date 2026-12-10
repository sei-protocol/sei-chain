package receipthash

import (
	"math/rand"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	evmtypes "github.com/sei-protocol/sei-chain/x/evm/types"
)

// hashableReceiptOf returns ConvertToHashableReceipt(), failing the test on an error.
func hashableReceiptOf(t *testing.T, receipt *evmtypes.Receipt) HashableReceipt {
	t.Helper()

	hashable, err := ConvertToHashableReceipt(receipt)
	require.NoError(t, err)
	return hashable
}

func TestHashableReceiptRoundTripsThroughEVMReceipt(t *testing.T) {
	receipts := specReceipts()
	rng := rand.New(rand.NewSource(11))
	for count := range 18 {
		receipts = append(receipts, randomReceipts(rng, count)...)
	}
	for i, receipt := range receipts {
		require.Equal(t, receipt, hashableReceiptOf(t, ConvertFromHashableReceipt(receipt)), "receipt %d", i)
	}
}

func TestConvertFromHashableReceiptWritesFieldsAsTheExecutorDoes(t *testing.T) {
	receipts := specReceipts()

	succeeded := ConvertFromHashableReceipt(receipts[0])
	require.Equal(t, uint32(1), succeeded.Status)
	require.Equal(t, repeatedHash(0xaa).Hex(), succeeded.TxHashHex)
	require.Equal(t, repeatedAddress(0x44).Hex(), succeeded.From)
	require.Equal(t, repeatedAddress(0x55).Hex(), succeeded.To)
	require.Empty(t, succeeded.ContractAddress)
	require.Equal(t, repeatedAddress(0x11).Hex(), succeeded.Logs[0].Address)
	require.Equal(t, []string{repeatedHash(0x22).Hex()}, succeeded.Logs[0].Topics)

	failed := ConvertFromHashableReceipt(receipts[1])
	require.Equal(t, uint32(0), failed.Status)
	require.Equal(t, "execution reverted", failed.VmError)

	creation := ConvertFromHashableReceipt(receipts[2])
	require.Empty(t, creation.To)
	require.Equal(t, repeatedAddress(0x77).Hex(), creation.ContractAddress)
}

func TestConvertToHashableReceiptRejectsMalformedReceipts(t *testing.T) {
	testCases := map[string]func(receipt *evmtypes.Receipt){
		"status above 1":     func(receipt *evmtypes.Receipt) { receipt.Status = 2 },
		"tx type above 255":  func(receipt *evmtypes.Receipt) { receipt.TxType = 256 },
		"tx hash without 0x": func(receipt *evmtypes.Receipt) { receipt.TxHashHex = receipt.TxHashHex[2:] },
		"short tx hash":      func(receipt *evmtypes.Receipt) { receipt.TxHashHex = receipt.TxHashHex[:64] },
		"empty tx hash":      func(receipt *evmtypes.Receipt) { receipt.TxHashHex = "" },
		"empty from":         func(receipt *evmtypes.Receipt) { receipt.From = "" },
		"short from":         func(receipt *evmtypes.Receipt) { receipt.From = receipt.From[:40] },
		"to not hex":         func(receipt *evmtypes.Receipt) { receipt.To = "0xzz" },
		"contract too long": func(receipt *evmtypes.Receipt) {
			receipt.ContractAddress = repeatedHash(1).Hex()
		},
		"log address not hex": func(receipt *evmtypes.Receipt) {
			receipt.Logs[0].Address = "0x" + strings.Repeat("z", 40)
		},
		"log topic too long": func(receipt *evmtypes.Receipt) { receipt.Logs[0].Topics[0] += "00" },
	}
	for name, corrupt := range testCases {
		t.Run(name, func(t *testing.T) {
			receipt := ConvertFromHashableReceipt(specReceipts()[0])
			corrupt(receipt)
			_, err := ConvertToHashableReceipt(receipt)
			require.Error(t, err)
		})
	}
}

func TestConvertToHashableReceiptIgnoresHexCase(t *testing.T) {
	want := specReceipts()[0]
	want.From = repeatedAddress(0xab)
	receipt := ConvertFromHashableReceipt(want)
	receipt.TxHashHex = "0x" + strings.ToUpper(receipt.TxHashHex[2:])
	receipt.From = strings.ToLower(receipt.From)
	require.Equal(t, want, hashableReceiptOf(t, receipt))
}

// The fields the receipt hash leaves out can be derived from the ones it commits to, or are never set by Giga.
func TestConvertToHashableReceiptIgnoresFieldsTheHashLeavesOut(t *testing.T) {
	want := specReceipts()[0]
	receipt := ConvertFromHashableReceipt(want)
	receipt.CumulativeGasUsed = 1 << 40
	receipt.BlockNumber = 9
	receipt.TransactionIndex = 4
	receipt.LogsBloom = []byte{0xff}
	receipt.PreExecutionFailure = true
	for _, log := range receipt.Logs {
		log.Index = 11
		log.Synthetic = true
	}
	require.Equal(t, want, hashableReceiptOf(t, receipt))
}
