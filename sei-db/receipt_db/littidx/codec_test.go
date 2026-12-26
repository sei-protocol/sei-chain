package littidx

import (
	"bytes"
	"encoding/binary"
	"math/big"
	"testing"

	"github.com/ethereum/go-ethereum/common"
	ethtypes "github.com/ethereum/go-ethereum/core/types"
	"github.com/stretchr/testify/require"

	"github.com/sei-protocol/sei-chain/giga/apphash/receipthash"
	tmutils "github.com/sei-protocol/sei-chain/sei-tendermint/libs/utils"
)

// newCodecTestLog returns a log emitted by address with the given topics and two bytes of data.
func newCodecTestLog(t *testing.T, address common.Address, topics []common.Hash) receipthash.HashableLog {
	t.Helper()
	log, err := receipthash.NewHashableLog(address, topics, []byte{0xbe, 0xef})
	require.NoError(t, err)
	return log
}

// codecTestBloom returns a bloom whose bytes all differ, so a byte stored out of place is caught.
func codecTestBloom() ethtypes.Bloom {
	var bloom ethtypes.Bloom
	for i := range bloom {
		bloom[i] = byte(i) //nolint:gosec // a bloom has 256 bytes
	}
	return bloom
}

// codecTestReceipt returns an indexed receipt with two logs and a price wider than 64 bits.
func codecTestReceipt(t *testing.T) receipthash.IndexedReceipt {
	t.Helper()
	logs := []receipthash.HashableLog{
		newCodecTestLog(t, common.HexToAddress("0x11"), []common.Hash{common.HexToHash("0x22")}),
		newCodecTestLog(t, common.HexToAddress("0x33"), []common.Hash{}),
	}
	price := new(big.Int).Lsh(big.NewInt(3), 70)
	receipt, err := receipthash.NewHashableReceipt(false, common.HexToHash("0xaa"), 50_000, 2,
		common.HexToAddress("0x44"), tmutils.None[common.Address](), tmutils.Some(common.HexToAddress("0x55")),
		price, logs)
	require.NoError(t, err)
	return receipthash.IndexedReceipt{
		Receipt:           receipt,
		BlockNumber:       0x0102030405060708,
		TransactionIndex:  0x0a0b0c0d,
		CumulativeGasUsed: 0x1112131415161718,
		FirstLogIndex:     0x21222324,
		LogsBloom:         codecTestBloom(),
	}
}

// TestReceiptRecordRoundTrip pins the version 2 layout, so a field reordered or resized is caught rather than
// silently corrupting stored receipts.
func TestReceiptRecordRoundTrip(t *testing.T) {
	want := codecTestReceipt(t)
	record := encodeReceiptRecord(&want)
	require.Equal(t, receiptRecordV2, record[0])
	header := record[versionLen:]
	require.Equal(t, uint64(0x0102030405060708), binary.BigEndian.Uint64(header))
	require.Equal(t, uint32(0x0a0b0c0d), binary.BigEndian.Uint32(header[8:]))
	require.Equal(t, uint64(0x1112131415161718), binary.BigEndian.Uint64(header[8+4:]))
	require.Equal(t, uint32(0x21222324), binary.BigEndian.Uint32(header[8+4+8:]))
	require.Equal(t, want.LogsBloom[:], header[8+4+8+4:8+4+8+4+256])
	require.Equal(t, receipthash.SerializeReceipt(want.Receipt), record[receiptRecordV2HeaderLen:])

	got, err := decodeReceiptRecord(record)
	require.NoError(t, err)
	require.Equal(t, want, got)
}

func TestDecodeReceiptRecordDoesNotRetainItsInput(t *testing.T) {
	want := codecTestReceipt(t)
	record := encodeReceiptRecord(&want)
	got, err := decodeReceiptRecord(record)
	require.NoError(t, err)
	for i := range record {
		record[i] = 0
	}
	require.Equal(t, want, got)
}

func TestDecodeReceiptRecordRejectsMalformedInput(t *testing.T) {
	receipt := codecTestReceipt(t)
	valid := encodeReceiptRecord(&receipt)
	testCases := map[string][]byte{
		"empty":                    nil,
		"v2 header cut short":      valid[:receiptRecordV2HeaderLen-1],
		"v2 receipt cut short":     valid[:len(valid)-1],
		"v2 trailing byte":         append(bytes.Clone(valid), 0),
		"v2 unknown serialization": append(bytes.Clone(valid[:receiptRecordV2HeaderLen]), 0x09),
	}
	for name, raw := range testCases {
		t.Run(name, func(t *testing.T) {
			_, err := decodeReceiptRecord(raw)
			require.Error(t, err)
		})
	}
}

// TestDecodeReceiptRecordRejectsOtherVersions pins that every leading byte other than the written version is
// rejected.
func TestDecodeReceiptRecordRejectsOtherVersions(t *testing.T) {
	for version := range 256 {
		if byte(version) == receiptRecordV2 {
			continue
		}
		raw := make([]byte, receiptRecordV2HeaderLen+4)
		raw[0] = byte(version)
		_, err := decodeReceiptRecord(raw)
		require.ErrorContains(t, err, "unsupported receipt record version", "leading byte 0x%02x", version)
	}
}
