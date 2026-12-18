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
	evmtypes "github.com/sei-protocol/sei-chain/x/evm/types"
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
	v1Header := append([]byte{receiptRecordV1}, make([]byte, receiptRecordV1HeaderLen-1)...)
	badTxHash := legacyReceiptProto()
	badTxHash.TxHashHex = "0xabc"
	longBloom := legacyReceiptProto()
	longBloom.LogsBloom = make([]byte, ethtypes.BloomByteLength+1)
	testCases := map[string][]byte{
		"empty":                    nil,
		"v2 header cut short":      valid[:receiptRecordV2HeaderLen-1],
		"v2 receipt cut short":     valid[:len(valid)-1],
		"v2 trailing byte":         append(bytes.Clone(valid), 0),
		"v2 unknown serialization": append(bytes.Clone(valid[:receiptRecordV2HeaderLen]), 0x09),
		"v1 header cut short":      v1Header[:3],
		"v1 body not a receipt":    append(bytes.Clone(v1Header), 0xff, 0xff),
		"bare body not a receipt":  {0xff, 0xff, 0xff},
		"bare body bad tx hash":    marshalReceiptProto(t, badTxHash),
		"bare body bloom too long": marshalReceiptProto(t, longBloom),
	}
	for name, raw := range testCases {
		t.Run(name, func(t *testing.T) {
			_, err := decodeReceiptRecord(raw)
			require.Error(t, err)
		})
	}
}

// TestDecodeReceiptRecordRejectsReservedVersions pins that every leading byte below minProtobufTagByte other than a
// known version is rejected rather than read as a bare receipt proto.
func TestDecodeReceiptRecordRejectsReservedVersions(t *testing.T) {
	for version := byte(0); version < minProtobufTagByte; version++ {
		if version == receiptRecordV1 || version == receiptRecordV2 {
			continue
		}
		raw := make([]byte, receiptRecordV2HeaderLen+4)
		raw[0] = version
		_, err := decodeReceiptRecord(raw)
		require.ErrorContains(t, err, "unsupported receipt record version", "leading byte 0x%02x", version)
	}
}

// marshalReceiptProto returns receipt marshaled, failing the test on an error.
func marshalReceiptProto(t *testing.T, receipt *evmtypes.Receipt) []byte {
	t.Helper()
	raw, err := receipt.Marshal()
	require.NoError(t, err)
	return raw
}

// legacyReceiptProto returns a receipt proto as the executor stored one before records held hashable receipts:
// block 9, transaction 4, two logs numbered from 6 across the block. Its bloom is not the one its logs produce, so a
// read that recomputes the bloom instead of taking the stored one is caught.
func legacyReceiptProto() *evmtypes.Receipt {
	bloom := codecTestBloom()
	return &evmtypes.Receipt{
		TxType:            2,
		CumulativeGasUsed: 90_000,
		TxHashHex:         common.HexToHash("0xaa").Hex(),
		GasUsed:           21_000,
		EffectiveGasPrice: 1<<64 - 1,
		BlockNumber:       9,
		TransactionIndex:  4,
		Status:            1,
		From:              common.HexToAddress("0x44").Hex(),
		To:                common.HexToAddress("0x55").Hex(),
		LogsBloom:         bloom[:],
		Logs: []*evmtypes.Log{
			{Address: common.HexToAddress("0x11").Hex(), Topics: []string{common.HexToHash("0x22").Hex()},
				Data: []byte{0xbe, 0xef}, Index: 6},
			{Address: common.HexToAddress("0x33").Hex(), Topics: []string{}, Index: 7},
		},
	}
}

// requireLegacyReceipt requires got to be the receipt legacyReceiptProto() holds.
func requireLegacyReceipt(t *testing.T, got receipthash.IndexedReceipt) {
	t.Helper()
	want, err := receipthash.ConvertToHashableReceipt(legacyReceiptProto())
	require.NoError(t, err)
	require.Equal(t, receipthash.IndexedReceipt{
		Receipt:           want,
		BlockNumber:       9,
		TransactionIndex:  4,
		CumulativeGasUsed: 90_000,
		FirstLogIndex:     6,
		LogsBloom:         codecTestBloom(),
	}, got)
	require.Equal(t, new(big.Int).SetUint64(1<<64-1), got.Receipt.EffectiveGasPrice())
}

// A version 1 record, a receipt proto behind the location of its transaction in the block store, decodes from the
// proto alone.
func TestDecodeReceiptRecordReadsVersion1(t *testing.T) {
	raw := []byte{receiptRecordV1}
	raw = binary.BigEndian.AppendUint64(raw, 9)
	raw = binary.BigEndian.AppendUint32(raw, 42)
	raw = binary.BigEndian.AppendUint32(raw, 100)
	raw = append(raw, marshalReceiptProto(t, legacyReceiptProto())...)

	got, err := decodeReceiptRecord(raw)
	require.NoError(t, err)
	requireLegacyReceipt(t, got)
}

// A bare receipt proto, written before records had any prefix, decodes.
func TestDecodeReceiptRecordReadsABareReceiptProto(t *testing.T) {
	raw := marshalReceiptProto(t, legacyReceiptProto())
	require.GreaterOrEqual(t, raw[0], minProtobufTagByte)

	got, err := decodeReceiptRecord(raw)
	require.NoError(t, err)
	requireLegacyReceipt(t, got)
}

// A legacy receipt without logs has no first log to number it by.
func TestDecodeReceiptRecordOfALegacyReceiptWithoutLogs(t *testing.T) {
	proto := legacyReceiptProto()
	proto.Logs = nil
	got, err := decodeReceiptRecord(marshalReceiptProto(t, proto))
	require.NoError(t, err)
	require.Zero(t, got.FirstLogIndex)
	require.Empty(t, got.Receipt.Logs())
}
