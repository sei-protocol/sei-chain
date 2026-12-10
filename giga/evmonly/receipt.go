package evmonly

import (
	"context"
	"errors"
	"fmt"
	"math/big"

	"github.com/ethereum/go-ethereum/common"
	ethtypes "github.com/ethereum/go-ethereum/core/types"

	sdk "github.com/sei-protocol/sei-chain/sei-cosmos/types"

	"github.com/sei-protocol/sei-chain/giga/apphash/receipthash"
	"github.com/sei-protocol/sei-chain/sei-db/archive"
	receipttypes "github.com/sei-protocol/sei-chain/sei-db/receipt_db/types"
	"github.com/sei-protocol/sei-chain/sei-tendermint/libs/utils"
	tmproto "github.com/sei-protocol/sei-chain/sei-tendermint/proto/tendermint/types"
	evmtypes "github.com/sei-protocol/sei-chain/x/evm/types"
)

func receiptRecords(block finalizedBlock) ([]receipttypes.ReceiptRecord, error) {
	records := make([]receipttypes.ReceiptRecord, len(block.receipts))
	for i := range block.receipts {
		record, err := encodeReceiptRecord(block, i)
		if err != nil {
			return nil, err
		}
		records[i] = record
	}
	return records, nil
}

// encodeReceiptRecord builds the stored receipt for transaction i of a finalized block.
func encodeReceiptRecord(block finalizedBlock, i int) (receipttypes.ReceiptRecord, error) {
	ethReceipt := block.receipts[i]
	txResult := block.results[i]
	transactionIndex, ok := utils.SafeCast[uint32](ethReceipt.TransactionIndex)
	if !ok {
		return receipttypes.ReceiptRecord{}, fmt.Errorf("receipt %d transaction index %d exceeds uint32", i, ethReceipt.TransactionIndex)
	}
	status, ok := utils.SafeCast[uint32](ethReceipt.Status)
	if !ok {
		return receipttypes.ReceiptRecord{}, fmt.Errorf("receipt %d status %d exceeds uint32", i, ethReceipt.Status)
	}
	stored := &evmtypes.Receipt{
		TxType:            uint32(ethReceipt.Type),
		CumulativeGasUsed: ethReceipt.CumulativeGasUsed,
		TxHashHex:         ethReceipt.TxHash.Hex(),
		GasUsed:           ethReceipt.GasUsed,
		BlockNumber:       block.context.Number,
		TransactionIndex:  transactionIndex,
		Status:            status,
		From:              txResult.Sender.Hex(),
		Logs:              evmtypes.NewLogsFromEth(ethReceipt.Logs),
		LogsBloom:         append([]byte(nil), ethReceipt.Bloom[:]...),
	}
	if ethReceipt.EffectiveGasPrice != nil {
		stored.EffectiveGasPrice = ethReceipt.EffectiveGasPrice.Uint64()
	}
	if txResult.To != nil {
		stored.To = txResult.To.Hex()
	}
	if txResult.ContractAddress != (common.Address{}) {
		stored.ContractAddress = txResult.ContractAddress.Hex()
	}
	if txResult.Err != nil {
		stored.VmError = txResult.Err.Error()
	}
	var reward *big.Int
	if ethReceipt.EffectiveGasPrice != nil {
		reward = PriorityFee(ethReceipt.EffectiveGasPrice, block.context.BaseFee)
	}
	return receipttypes.ReceiptRecord{
		TxHash: ethReceipt.TxHash, Receipt: stored, Reward: reward,
	}, nil
}

// extractHashableReceipts extracts from a finalized block the fields of its receipts that the receipt hash commits to.
func extractHashableReceipts(block finalizedBlock) ([]receipthash.HashableReceipt, error) {
	receipts := make([]receipthash.HashableReceipt, len(block.receipts))
	for i, ethReceipt := range block.receipts {
		txResult := block.results[i]
		blockIndex, ok := utils.SafeCast[uint32](ethReceipt.TransactionIndex)
		if !ok {
			return nil, fmt.Errorf("receipt %d transaction index %d exceeds uint32",
				i, ethReceipt.TransactionIndex)
		}
		receipt := receipthash.HashableReceipt{
			Succeeded:  ethReceipt.Status == ethtypes.ReceiptStatusSuccessful,
			TxHash:     ethReceipt.TxHash,
			BlockIndex: blockIndex,
			GasUsed:    ethReceipt.GasUsed,
			TxType:     ethReceipt.Type,
			From:       txResult.Sender,
			Logs:       make([]receipthash.HashableLog, len(ethReceipt.Logs)),
		}
		if txResult.To != nil {
			receipt.To = utils.Some(*txResult.To)
		}
		if txResult.ContractAddress != (common.Address{}) {
			receipt.ContractAddress = utils.Some(txResult.ContractAddress)
		}
		if ethReceipt.EffectiveGasPrice != nil {
			receipt.EffectiveGasPrice = ethReceipt.EffectiveGasPrice.Uint64()
		}
		if txResult.Err != nil {
			receipt.VMError = txResult.Err.Error()
		}
		for j, log := range ethReceipt.Logs {
			receipt.Logs[j] = receipthash.HashableLog{
				Address: log.Address,
				Topics:  log.Topics,
				Data:    log.Data,
			}
		}
		receipts[i] = receipt
	}
	return receipts, nil
}

// ArchivedReceipt returns the receipt of tx, as read from the archive, in the form the receipt store keeps it.
func ArchivedReceipt(tx *archive.Tx) *evmtypes.Receipt {
	r := tx.Receipt
	stored := &evmtypes.Receipt{
		TxType:            uint32(r.Type),
		CumulativeGasUsed: r.CumulativeGasUsed,
		TxHashHex:         r.TxHash.Hex(),
		GasUsed:           r.GasUsed,
		BlockNumber:       r.BlockNumber.Uint64(),
		TransactionIndex:  utils.Clamp[uint32](r.TransactionIndex),
		Status:            utils.Clamp[uint32](r.Status),
		From:              tx.Sender.Hex(),
		LogsBloom:         append([]byte(nil), r.Bloom[:]...),
		// TODO: the archive does not keep the error a failed transaction ran into, so VmError is empty.
	}
	if len(r.Logs) > 0 {
		// A stored receipt without logs reads back with nil logs.
		stored.Logs = evmtypes.NewLogsFromEth(r.Logs)
	}
	if r.EffectiveGasPrice != nil {
		stored.EffectiveGasPrice = r.EffectiveGasPrice.Uint64()
	}
	if to := tx.Tx.To(); to != nil {
		stored.To = to.Hex()
	}
	if r.ContractAddress != (common.Address{}) {
		stored.ContractAddress = r.ContractAddress.Hex()
	}
	return stored
}

// receiptRecordsParallel builds a finalized block's receipt records across the executor's worker pool.
func (e *Executor) receiptRecordsParallel(ctx context.Context, block finalizedBlock) ([]receipttypes.ReceiptRecord, error) {
	count := len(block.receipts)
	if e.occPool == nil || e.closed.Load() || count < occParallelReceiptThreshold {
		return receiptRecords(block)
	}
	records := make([]receipttypes.ReceiptRecord, count)
	chunk := occChunkSize(count, e.cfg.OCCWorkers)
	ranges := occRanges(count, chunk)
	err := e.occPool.Run(ctx, len(ranges), func(workerCtx context.Context, workerID int, workers int) error {
		for rangeIndex := workerID; rangeIndex < len(ranges); rangeIndex += workers {
			for i := ranges[rangeIndex].start; i < ranges[rangeIndex].end; i++ {
				if err := workerCtx.Err(); err != nil {
					return err
				}
				record, err := encodeReceiptRecord(block, i)
				if err != nil {
					return err
				}
				records[i] = record
			}
		}
		return nil
	})
	if errors.Is(err, errOCCWorkerPoolClosed) {
		return receiptRecords(block)
	}
	if err != nil {
		return nil, err
	}
	return records, nil
}

// occParallelReceiptThreshold is the block size below which fanning receipt encoding out costs more
// than it saves.
const occParallelReceiptThreshold = 64

func newReceiptContext(ctx context.Context, blockHeight int64) sdk.Context {
	return sdk.NewContext(nil, tmproto.Header{Height: blockHeight}, false).WithContext(ctx)
}

// PriorityFee returns effectiveGasPrice less baseFee, a nil baseFee counting as zero, or nil when
// effectiveGasPrice is below baseFee.
func PriorityFee(effectiveGasPrice, baseFee *big.Int) *big.Int {
	fee := new(big.Int).Set(effectiveGasPrice)
	if baseFee != nil {
		fee.Sub(fee, baseFee)
	}
	if fee.Sign() < 0 {
		return nil
	}
	return fee
}
