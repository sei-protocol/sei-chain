package receipthash

import (
	"encoding/hex"
	"flag"
	"math/big"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/ethereum/go-ethereum/common"
	"github.com/stretchr/testify/require"

	"github.com/sei-protocol/sei-chain/sei-tendermint/libs/utils"
)

// receiptCodecGoldenRecord regenerates the committed golden file instead of checking against it. Off by default, and
// refused outright on CI: see recordReceiptCodecGolden().
var receiptCodecGoldenRecord = flag.Bool("receipt-codec-golden-record", false,
	"rewrite the committed receipt codec golden file from this build instead of verifying against it")

// receiptsGoldenFileV1 holds the version 1 SerializeReceipts() encoding of goldenHashableReceipts(), hex encoded. Each
// receipt in it is a version 1 SerializeReceipt() encoding.
const receiptsGoldenFileV1 = "testdata/golden/receipts_v1.hex"

// goldenHashableReceipts returns the receipts pinned by the golden file. Used only by the golden test, so that editing
// another test's fixtures cannot move the recorded bytes.
func goldenHashableReceipts() []HashableReceipt {
	return []HashableReceipt{
		{
			succeeded: true,
			txHash:    repeatedHash(0xaa),
			gasUsed:   21000,
			logs: []HashableLog{
				{
					address: repeatedAddress(0x11),
					topics:  []common.Hash{repeatedHash(0x22)},
					data:    []byte{0xbe, 0xef},
				},
				{address: repeatedAddress(0x33), topics: []common.Hash{}, data: []byte{}},
			},
			txType:            2,
			from:              repeatedAddress(0x44),
			to:                utils.Some(repeatedAddress(0x55)),
			effectiveGasPrice: big.NewInt(1_000_000_000),
		},
		{
			succeeded:         false,
			txHash:            repeatedHash(0xbb),
			gasUsed:           250000,
			logs:              []HashableLog{},
			txType:            0,
			from:              repeatedAddress(0x66),
			to:                utils.Some(repeatedAddress(0x55)),
			effectiveGasPrice: big.NewInt(7),
			vmError:           "execution reverted",
		},
		{
			succeeded: true,
			txHash:    repeatedHash(0xcc),
			gasUsed:   50000,
			logs: []HashableLog{
				{
					address: repeatedAddress(0x88),
					topics: []common.Hash{
						repeatedHash(0x91),
						repeatedHash(0x92),
						repeatedHash(0x93),
						repeatedHash(0x94),
					},
					data: []byte{0x01, 0x02, 0x03},
				},
			},
			txType:          2,
			from:            repeatedAddress(0x44),
			contractAddress: utils.Some(repeatedAddress(0x77)),
			// Wider than 64 bits, with a distinct value in each byte.
			effectiveGasPrice: new(big.Int).SetBytes([]byte{
				0x01, 0x02, 0x03, 0x04, 0x05, 0x06, 0x07, 0x08, 0x09, 0x0a, 0x0b, 0x0c,
			}),
		},
		{
			effectiveGasPrice: new(big.Int),
			logs:              []HashableLog{},
		},
	}
}

// TestReceiptsGoldenFile_V1 requires this build to produce the committed version 1 bytes, and to decode them back into
// the receipts they were recorded from.
func TestReceiptsGoldenFile_V1(t *testing.T) {
	serialized := SerializeReceipts(goldenHashableReceipts())

	if *receiptCodecGoldenRecord {
		recordReceiptCodecGolden(t, receiptsGoldenFileV1, serialized)
		return
	}

	want := readReceiptCodecGolden(t, receiptsGoldenFileV1)
	require.Equal(t, want, serialized, "serialization differs from %s; if the change is intended, "+
		"re-record with -receipt-codec-golden-record and review the diff", receiptsGoldenFileV1)

	decoded, err := DeserializeReceipts(want)
	require.NoError(t, err)
	require.Equal(t, goldenHashableReceipts(), decoded)
}

// readReceiptCodecGolden returns the bytes the golden file at path holds.
func readReceiptCodecGolden(t *testing.T, path string) []byte {
	t.Helper()
	data, err := os.ReadFile(path)
	require.NoError(t, err, "read %s; record it with -receipt-codec-golden-record", path)
	want, err := hex.DecodeString(strings.TrimSpace(string(data)))
	require.NoError(t, err)
	return want
}

// recordReceiptCodecGolden replaces the committed golden file at path with serialized. It refuses to run on CI.
func recordReceiptCodecGolden(t *testing.T, path string, serialized []byte) {
	t.Helper()
	if os.Getenv("CI") != "" {
		t.Fatal("refusing to re-record a receipt codec golden file on CI: " +
			"the recorded bytes are the expected values, so a build that rewrites them verifies nothing")
	}
	require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o750))
	require.NoError(t, os.WriteFile(path, []byte(hex.EncodeToString(serialized)+"\n"), 0o600))
	t.Logf("recorded %d receipts into %s; review the diff before committing", len(goldenHashableReceipts()), path)
}
