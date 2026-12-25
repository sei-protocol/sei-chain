package receipthash

import (
	"bytes"
	"encoding/binary"
	"math"
	"math/big"
	"math/rand"
	"testing"

	"github.com/ethereum/go-ethereum/common"
	"github.com/sei-protocol/sei-chain/sei-tendermint/libs/utils"
	"github.com/stretchr/testify/require"
)

// randomBlocks returns blocks of random receipts, one of each count from 0 to 17.
func randomBlocks(seed int64) [][]HashableReceipt {
	rng := rand.New(rand.NewSource(seed))
	blocks := make([][]HashableReceipt, 0, 18)
	for count := 0; count <= 17; count++ {
		blocks = append(blocks, randomHashableReceipts(rng, count))
	}
	return blocks
}

func TestReceiptRoundTrip(t *testing.T) {
	receipts := specHashableReceipts()
	for _, block := range randomBlocks(5) {
		receipts = append(receipts, block...)
	}
	for i, receipt := range receipts {
		decoded, err := DeserializeReceipt(SerializeReceipt(receipt))
		require.NoError(t, err, "receipt %d", i)
		require.Equal(t, receipt, decoded, "receipt %d", i)
	}
}

// The smallest receipt serializes to minSerializedReceiptSize bytes, and a block of only such receipts decodes.
func TestMinSerializedReceiptSize(t *testing.T) {
	smallest := HashableReceipt{effectiveGasPrice: new(big.Int), logs: []HashableLog{}}
	require.Len(t, SerializeReceipt(smallest), minSerializedReceiptSize)

	receipts := []HashableReceipt{smallest, smallest, smallest}
	decoded, err := DeserializeReceipts(SerializeReceipts(receipts))
	require.NoError(t, err)
	require.Equal(t, receipts, decoded)
}

func TestReceiptsRoundTrip(t *testing.T) {
	blocks := append([][]HashableReceipt{specHashableReceipts()}, randomBlocks(6)...)
	for i, receipts := range blocks {
		decoded, err := DeserializeReceipts(SerializeReceipts(receipts))
		require.NoError(t, err, "block %d", i)
		require.Equal(t, receipts, decoded, "block %d", i)
	}
}

func TestDeserializeReceiptDoesNotRetainItsInput(t *testing.T) {
	receipt := specHashableReceipts()[0]
	serialized := SerializeReceipt(receipt)
	decoded, err := DeserializeReceipt(serialized)
	require.NoError(t, err)
	for i := range serialized {
		serialized[i] = 0
	}
	require.Equal(t, specHashableReceipts()[0], decoded)
}

// withByte returns data with the byte at offset replaced by value.
func withByte(data []byte, offset int, value byte) []byte {
	changed := bytes.Clone(data)
	changed[offset] = value
	return changed
}

// receiptFieldOffsets are the byte offsets of fields of the serialization of specHashableReceipts()[0].
const (
	statusOffset        = 1
	logCountOffset      = 1 + 1 + 32 + 3
	toPresenceOffset    = logCountOffset + 1 + 1 + 20
	firstTopicCountByte = toPresenceOffset + 1 + 20 + 1 + effectiveGasPriceLen + 20
)

func TestDeserializeReceiptRejectsMalformedInput(t *testing.T) {
	valid := SerializeReceipt(specHashableReceipts()[0])
	require.Equal(t, byte(2), valid[logCountOffset], "the offsets must match the spec receipt")
	require.Equal(t, byte(1), valid[toPresenceOffset], "the offsets must match the spec receipt")
	require.Equal(t, byte(1), valid[firstTopicCountByte], "the offsets must match the spec receipt")

	testCases := map[string][]byte{
		"empty":                      {},
		"unknown version":            withByte(valid, 0, 2),
		"status above 1":             withByte(valid, statusOffset, 2),
		"presence byte above 1":      withByte(valid, toPresenceOffset, 2),
		"five topics":                withByte(valid, firstTopicCountByte, 5),
		"trailing byte":              append(bytes.Clone(valid), 0),
		"more logs than input":       withByte(valid, logCountOffset, 3),
		"non-minimal log count":      nonMinimalLogCount(valid),
		"log count beyond the input": hugeLogCount(valid),
	}
	for name, data := range testCases {
		t.Run(name, func(t *testing.T) {
			_, err := DeserializeReceipt(data)
			require.Error(t, err)
		})
	}
	for length := range len(valid) {
		_, err := DeserializeReceipt(valid[:length])
		require.Error(t, err, "truncated to %d bytes", length)
	}
}

// nonMinimalLogCount returns valid with its log count written in two bytes instead of one.
func nonMinimalLogCount(valid []byte) []byte {
	changed := append(bytes.Clone(valid[:logCountOffset]), valid[logCountOffset]|0x80, 0x00)
	return append(changed, valid[logCountOffset+1:]...)
}

// hugeLogCount returns valid with a log count far beyond what its input could hold.
func hugeLogCount(valid []byte) []byte {
	changed := binary.AppendUvarint(bytes.Clone(valid[:logCountOffset]), 1<<60)
	return append(changed, valid[logCountOffset+1:]...)
}

func TestDeserializeReceiptRejectsOversizedLengths(t *testing.T) {
	header := []byte{receiptSerializationVersion, 1}
	header = append(header, make([]byte, 32)...)
	header = binary.AppendUvarint(header, 0)
	header = binary.AppendUvarint(header, 0)
	header = append(header, 0)
	header = append(header, make([]byte, 20)...)
	header = append(header, 0, 0)
	header = append(header, make([]byte, effectiveGasPriceLen)...)

	withLog := bytes.Clone(header)
	withLog[1+1+32+1] = 1
	withLog = append(withLog, make([]byte, 20)...)
	withLog = append(withLog, 0)
	_, err := DeserializeReceipt(binary.AppendUvarint(bytes.Clone(withLog), 1<<62))
	require.Error(t, err, "log data longer than the input")
	_, err = DeserializeReceipt(binary.AppendUvarint(bytes.Clone(withLog), 0))
	require.NoError(t, err, "the same receipt with empty log data decodes")
}

func TestDeserializeReceiptsRejectsMalformedInput(t *testing.T) {
	valid := SerializeReceipts(specHashableReceipts())
	smallest := SerializeReceipts([]HashableReceipt{{effectiveGasPrice: new(big.Int), logs: []HashableLog{}}})

	testCases := map[string][]byte{
		"empty":                         {},
		"unknown version":               withByte(valid, 0, 2),
		"trailing byte":                 append(bytes.Clone(valid), 0),
		"count beyond the input":        binary.AppendUvarint([]byte{receiptsSerializationVersion}, 1<<60),
		"more receipts than fit":        append([]byte{receiptsSerializationVersion, 2}, smallest[2:]...),
		"entry length beyond the input": {receiptsSerializationVersion, 1, 0x7f, 0x01},
		"entry with trailing byte":      append([]byte{receiptsSerializationVersion, 1, 1}, 0x01),
		"one more receipt than encoded": withByte(valid, 1, 4),
		"non-minimal count":             append([]byte{receiptsSerializationVersion, 0x83, 0x00}, valid[2:]...),
	}
	for name, data := range testCases {
		t.Run(name, func(t *testing.T) {
			_, err := DeserializeReceipts(data)
			require.Error(t, err)
		})
	}
	for length := range len(valid) {
		_, err := DeserializeReceipts(valid[:length])
		require.Error(t, err, "truncated to %d bytes", length)
	}
}

func TestSerializeReceiptsOfNoReceipts(t *testing.T) {
	for _, receipts := range [][]HashableReceipt{nil, {}} {
		serialized := SerializeReceipts(receipts)
		require.Equal(t, []byte{receiptsSerializationVersion, 0}, serialized)
		decoded, err := DeserializeReceipts(serialized)
		require.NoError(t, err)
		require.Empty(t, decoded)
	}
}

func TestMaxSerializedReceiptSizeIsABound(t *testing.T) {
	log := HashableLog{address: common.Address{1}, topics: []common.Hash{{1}, {2}, {3}, {4}}, data: make([]byte, 300)}
	receipt := HashableReceipt{gasUsed: math.MaxUint64, to: utils.Some(common.Address{2}), contractAddress: utils.Some(common.Address{3}),
		effectiveGasPrice: big.NewInt(1), logs: []HashableLog{log, {}, log}}
	require.LessOrEqual(t, len(SerializeReceipt(receipt)), MaxSerializedReceiptSize(&receipt))
	require.Equal(t, append([]byte{9}, SerializeReceipt(receipt)...), AppendReceipt([]byte{9}, &receipt))
}
