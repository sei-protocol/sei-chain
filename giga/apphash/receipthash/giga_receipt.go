package receipthash

import (
	"fmt"

	ethtypes "github.com/ethereum/go-ethereum/core/types"

	"github.com/sei-protocol/sei-chain/sei-tendermint/libs/utils"
)

// GigaReceipt is a receipt held by the Giga receipt store, with its place in its block.
type GigaReceipt struct {
	// The fields of the receipt that the receipt hash commits to.
	Receipt HashableReceipt

	// The block that holds the receipt.
	BlockNumber uint64

	// The receipt's position among its block's receipts.
	TransactionIndex uint32

	// The gas used by this transaction and every one before it in the block.
	CumulativeGasUsed uint64

	// The position among its block's logs of the receipt's first log.
	FirstLogIndex uint32
}

// NewGigaReceipts returns a block's receipts, each with its place in the block. It returns an error if the block
// holds more receipts or logs than a uint32 indexes.
func NewGigaReceipts(
	// The block that holds the receipts.
	blockNumber uint64,
	// The block's receipts, in block order.
	receipts []HashableReceipt,
) ([]GigaReceipt, error) {
	placed := make([]GigaReceipt, len(receipts))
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
		placed[i] = GigaReceipt{
			Receipt:           receipts[i],
			BlockNumber:       blockNumber,
			TransactionIndex:  transactionIndex,
			CumulativeGasUsed: cumulativeGasUsed,
			FirstLogIndex:     firstLogIndex,
		}
	}
	return placed, nil
}

// ConvertToEthLogs returns the logs of receipt as go-ethereum logs, numbered across its block, with no block hash.
// They share their topics and data with receipt, so neither may be mutated.
func ConvertToEthLogs(receipt *GigaReceipt) []*ethtypes.Log {
	receiptLogs := receipt.Receipt.Logs()
	txHash := receipt.Receipt.TxHash()
	logs := make([]*ethtypes.Log, len(receiptLogs))
	for i := range receiptLogs {
		logs[i] = &ethtypes.Log{
			Address:     receiptLogs[i].Address(),
			Topics:      receiptLogs[i].Topics(),
			Data:        receiptLogs[i].Data(),
			BlockNumber: receipt.BlockNumber,
			TxHash:      txHash,
			TxIndex:     uint(receipt.TransactionIndex),
			//nolint:gosec // a slice index is never negative
			Index: uint(receipt.FirstLogIndex) + uint(i),
		}
	}
	return logs
}
