package littidx

import (
	"encoding/binary"
	"fmt"

	ethtypes "github.com/ethereum/go-ethereum/core/types"

	"github.com/sei-protocol/sei-chain/giga/apphash/receipthash"
)

// A receipt record is the stored form of one receipt, inside its block's value (see block_value.go). Its integers are
// big-endian:
//
//	[version:1][blockNumber:8][transactionIndex:4][cumulativeGasUsed:8][firstLogIndex:4][logsBloom:256][receipt...]
//
// receipt is the receipt as receipthash.SerializeReceipt() encodes it. The fields before it are the rest of a
// receipthash.IndexedReceipt, as receipthash.NewIndexedReceipts() derives them from the block's receipts.
const (
	// receiptRecordV2 is the version of the record encodeReceiptRecord() writes.
	receiptRecordV2 byte = 2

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

// decodeReceiptRecord decodes a record encodeReceiptRecord() wrote. The result does not alias raw.
func decodeReceiptRecord(raw []byte) (receipthash.IndexedReceipt, error) {
	if len(raw) == 0 {
		return receipthash.IndexedReceipt{}, fmt.Errorf("empty receipt record")
	}
	if version := raw[0]; version != receiptRecordV2 {
		return receipthash.IndexedReceipt{}, fmt.Errorf("unsupported receipt record version %d", version)
	}
	receipt, err := decodeReceiptRecordV2(raw)
	if err != nil {
		return receipthash.IndexedReceipt{}, fmt.Errorf("decode v%d receipt record: %w", receiptRecordV2, err)
	}
	return receipt, nil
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
