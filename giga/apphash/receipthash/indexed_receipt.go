package receipthash

import (
	"fmt"

	abevm "github.com/sei-protocol/sei-chain/sei-tendermint/autobahn/evm"

	ethtypes "github.com/ethereum/go-ethereum/core/types"

	"github.com/sei-protocol/sei-chain/sei-tendermint/libs/utils"
)

// IndexedReceipt is a receipt with its block number and the fields its position in that block determines.
type IndexedReceipt struct {
	// The fields of the receipt that the receipt hash commits to.
	Receipt HashableReceipt

	// The block that holds the receipt.
	BlockNumber abevm.EvmHeight

	// The receipt's position among its block's receipts.
	TransactionIndex uint32

	// The gas used by this transaction and every one before it in the block.
	CumulativeGasUsed uint64

	// The position among its block's logs of the receipt's first log.
	FirstLogIndex uint32
}

// NewIndexedReceipts returns a block's receipts, each indexed within the block. It returns an error if the block holds
// more receipts or logs than a uint32 indexes.
func NewIndexedReceipts(
	// The block that holds the receipts.
	blockNumber abevm.EvmHeight,
	// The block's receipts, in block order.
	receipts []HashableReceipt,
) ([]IndexedReceipt, error) {
	indexed := make([]IndexedReceipt, len(receipts))
	var cumulativeGasUsed uint64
	var logCount uint64
	for i := range receipts {
		transactionIndex, ok := utils.SafeCast[uint32](i)
		if !ok {
			return nil, fmt.Errorf("block %d has more receipts than a uint32 indexes", blockNumber)
		}
		firstLogIndex, ok := utils.SafeCast[uint32](logCount)
		if !ok {
			return nil, fmt.Errorf("block %d has more logs than a uint32 indexes", blockNumber)
		}
		cumulativeGasUsed += receipts[i].GasUsed()
		logCount += uint64(len(receipts[i].Logs()))
		indexed[i] = IndexedReceipt{
			Receipt:           receipts[i],
			BlockNumber:       blockNumber,
			TransactionIndex:  transactionIndex,
			CumulativeGasUsed: cumulativeGasUsed,
			FirstLogIndex:     firstLogIndex,
		}
	}
	return indexed, nil
}

// ConvertToEthLogs returns the logs of receipt as go-ethereum logs, numbered across its block, with no block hash.
// They share their topics and data with receipt, so neither may be mutated.
func ConvertToEthLogs(receipt *IndexedReceipt) []*ethtypes.Log {
	receiptLogs := receipt.Receipt.Logs()
	txHash := receipt.Receipt.TxHash()
	logs := make([]*ethtypes.Log, len(receiptLogs))
	for i := range receiptLogs {
		logs[i] = &ethtypes.Log{
			Address:     receiptLogs[i].Address(),
			Topics:      receiptLogs[i].Topics(),
			Data:        receiptLogs[i].Data(),
			BlockNumber: uint64(receipt.BlockNumber),
			TxHash:      txHash,
			TxIndex:     uint(receipt.TransactionIndex),
			//nolint:gosec // a slice index is never negative
			Index: uint(receipt.FirstLogIndex) + uint(i),
		}
	}
	return logs
}
