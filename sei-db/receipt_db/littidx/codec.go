package littidx

import (
	"encoding/binary"
	"fmt"

	ethtypes "github.com/ethereum/go-ethereum/core/types"

	"github.com/sei-protocol/sei-chain/giga/apphash/receipthash"
	evmtypes "github.com/sei-protocol/sei-chain/x/evm/types"
)

// A receipt record is the stored form of one receipt, inside its block's value (see block_value.go). Its integers are
// big-endian:
//
//	[version:1][blockNumber:8][transactionIndex:4][cumulativeGasUsed:8][firstLogIndex:4][logsBloom:256][receipt...]
//
// receipt is the receipt as receipthash.SerializeReceipt() encodes it. The fields before it are the rest of a
// receipthash.IndexedReceipt, as receipthash.NewIndexedReceipts() derives them from the block's receipts.
//
// decodeReceiptRecord() also reads the records earlier versions wrote, each holding a marshaled evmtypes.Receipt:
//
//   - version 1: [1][blockNumber:8][txOffset:4][txLength:4][receipt proto]
//   - no prefix: a bare receipt proto, told apart by a leading byte of minProtobufTagByte or above
const (
	// receiptRecordV1 is the version of a record holding a receipt proto behind a transaction location.
	receiptRecordV1 byte = 1

	// receiptRecordV2 is the version of the record encodeReceiptRecord() writes.
	receiptRecordV2 byte = 2

	// minProtobufTagByte is the smallest leading byte of a marshaled protobuf message: the tag
	// (field_number<<3)|wire_type for field 1, wire type 0. No legacy receipt starts below it, so
	// leading bytes 0x00-0x07 are reserved for record versions.
	minProtobufTagByte byte = 1 << 3

	// versionLen is the width of a record's version byte.
	versionLen = 1

	// transactionIndexLen is the width of a version 2 record's transaction index.
	transactionIndexLen = 4

	// cumulativeGasUsedLen is the width of a version 2 record's cumulative gas used.
	cumulativeGasUsedLen = 8

	// firstLogIndexLen is the width of a version 2 record's first log index.
	firstLogIndexLen = 4

	// logsBloomLen is the width of a version 2 record's logs bloom.
	logsBloomLen = ethtypes.BloomByteLength

	// txLocationLen is the width of a version 1 record's transaction offset and length in the block store.
	txLocationLen = 4 + 4

	// receiptRecordV1HeaderLen is the width of the fields a version 1 record holds ahead of its receipt proto.
	receiptRecordV1HeaderLen = versionLen + blockNumLen + txLocationLen

	// receiptRecordV2HeaderLen is the width of the fields a version 2 record holds ahead of its receipt.
	receiptRecordV2HeaderLen = versionLen + blockNumLen + transactionIndexLen + cumulativeGasUsedLen +
		firstLogIndexLen + logsBloomLen
)

// encodeReceiptRecord returns the version 2 record of receipt.
func encodeReceiptRecord(receipt *receipthash.IndexedReceipt) []byte {
	serialized := receipthash.SerializeReceipt(receipt.Receipt)
	record := make([]byte, 0, receiptRecordV2HeaderLen+len(serialized))
	record = append(record, receiptRecordV2)
	record = binary.BigEndian.AppendUint64(record, receipt.BlockNumber)
	record = binary.BigEndian.AppendUint32(record, receipt.TransactionIndex)
	record = binary.BigEndian.AppendUint64(record, receipt.CumulativeGasUsed)
	record = binary.BigEndian.AppendUint32(record, receipt.FirstLogIndex)
	record = append(record, receipt.LogsBloom[:]...)
	return append(record, serialized...)
}

// decodeReceiptRecord decodes a record of any version. The result does not alias raw.
func decodeReceiptRecord(raw []byte) (receipthash.IndexedReceipt, error) {
	if len(raw) == 0 {
		return receipthash.IndexedReceipt{}, fmt.Errorf("empty receipt record")
	}
	switch version := raw[0]; {
	case version == receiptRecordV2:
		receipt, err := decodeReceiptRecordV2(raw)
		if err != nil {
			return receipthash.IndexedReceipt{}, fmt.Errorf("decode v%d receipt record: %w",
				receiptRecordV2, err)
		}
		return receipt, nil
	case version == receiptRecordV1:
		if len(raw) < receiptRecordV1HeaderLen {
			return receipthash.IndexedReceipt{}, fmt.Errorf("receipt record too short for v%d: %d < %d",
				receiptRecordV1, len(raw), receiptRecordV1HeaderLen)
		}
		receipt, err := decodeReceiptProto(raw[receiptRecordV1HeaderLen:])
		if err != nil {
			return receipthash.IndexedReceipt{}, fmt.Errorf("decode v%d receipt record: %w",
				receiptRecordV1, err)
		}
		return receipt, nil
	case version < minProtobufTagByte:
		return receipthash.IndexedReceipt{}, fmt.Errorf("unsupported receipt record version %d", version)
	default:
		receipt, err := decodeReceiptProto(raw)
		if err != nil {
			return receipthash.IndexedReceipt{}, fmt.Errorf("decode unversioned receipt record: %w", err)
		}
		return receipt, nil
	}
}

// decodeReceiptRecordV2 decodes a version 2 record.
func decodeReceiptRecordV2(raw []byte) (receipthash.IndexedReceipt, error) {
	if len(raw) < receiptRecordV2HeaderLen {
		return receipthash.IndexedReceipt{}, fmt.Errorf("receipt record too short: %d < %d",
			len(raw), receiptRecordV2HeaderLen)
	}
	receipt, err := receipthash.DeserializeReceipt(raw[receiptRecordV2HeaderLen:])
	if err != nil {
		return receipthash.IndexedReceipt{}, fmt.Errorf("deserialize the receipt: %w", err)
	}
	header := raw[versionLen:]
	blockNumber := binary.BigEndian.Uint64(header)
	header = header[blockNumLen:]
	transactionIndex := binary.BigEndian.Uint32(header)
	header = header[transactionIndexLen:]
	cumulativeGasUsed := binary.BigEndian.Uint64(header)
	header = header[cumulativeGasUsedLen:]
	firstLogIndex := binary.BigEndian.Uint32(header)
	header = header[firstLogIndexLen:]
	logsBloom := ethtypes.BytesToBloom(header[:logsBloomLen])
	return receipthash.IndexedReceipt{
		Receipt:           receipt,
		BlockNumber:       blockNumber,
		TransactionIndex:  transactionIndex,
		CumulativeGasUsed: cumulativeGasUsed,
		FirstLogIndex:     firstLogIndex,
		LogsBloom:         logsBloom,
	}, nil
}

// decodeReceiptProto decodes the receipt proto of a record written before version 2.
func decodeReceiptProto(body []byte) (receipthash.IndexedReceipt, error) {
	// gogoproto Unmarshal copies all byte and string fields, so the result does not alias body.
	var stored evmtypes.Receipt
	if err := stored.Unmarshal(body); err != nil {
		return receipthash.IndexedReceipt{}, fmt.Errorf("unmarshal the receipt proto: %w", err)
	}
	if len(stored.LogsBloom) != ethtypes.BloomByteLength {
		return receipthash.IndexedReceipt{}, fmt.Errorf("receipt proto logs bloom is %d bytes, want %d",
			len(stored.LogsBloom), ethtypes.BloomByteLength)
	}
	receipt, err := receipthash.ConvertToHashableReceipt(&stored)
	if err != nil {
		return receipthash.IndexedReceipt{}, fmt.Errorf("convert the receipt proto: %w", err)
	}
	var firstLogIndex uint32
	if len(stored.Logs) > 0 {
		// The executor numbered each log across its whole block, so the first log's number is the receipt's.
		firstLogIndex = stored.Logs[0].Index
	}
	return receipthash.IndexedReceipt{
		Receipt:           receipt,
		BlockNumber:       stored.BlockNumber,
		TransactionIndex:  stored.TransactionIndex,
		CumulativeGasUsed: stored.CumulativeGasUsed,
		FirstLogIndex:     firstLogIndex,
		LogsBloom:         ethtypes.BytesToBloom(stored.LogsBloom),
	}, nil
}
