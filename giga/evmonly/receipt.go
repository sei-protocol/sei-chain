package evmonly

import (
	"context"
	"errors"
	"fmt"

	"github.com/ethereum/go-ethereum/common"

	"github.com/sei-protocol/sei-chain/giga/apphash/receipthash"
	sdk "github.com/sei-protocol/sei-chain/sei-cosmos/types"

	"github.com/sei-protocol/sei-chain/sei-tendermint/libs/utils"
	tmproto "github.com/sei-protocol/sei-chain/sei-tendermint/proto/tendermint/types"
)

// convertBlockReceipts returns a finalized block's receipts as the receipt store takes them, in execution order.
func convertBlockReceipts(block finalizedBlock) ([]receipthash.HashableReceipt, error) {
	receipts := make([]receipthash.HashableReceipt, len(block.receipts))
	for i := range block.receipts {
		receipt, err := convertBlockReceipt(block, i)
		if err != nil {
			return nil, err
		}
		receipts[i] = receipt
	}
	return receipts, nil
}

// convertBlockReceipt returns the receipt of transaction i of a finalized block as the receipt store takes it.
func convertBlockReceipt(block finalizedBlock, i int) (receipthash.HashableReceipt, error) {
	tx := block.txs[i]
	to := utils.None[common.Address]()
	if recipient := tx.To(); recipient != nil {
		to = utils.Some(*recipient)
	}
	receipt, err := receipthash.ConvertEthReceiptToHashableReceipt(block.receipts[i], tx.Sender(), to)
	if err != nil {
		return receipthash.HashableReceipt{}, fmt.Errorf("convert receipt %d: %w", i, err)
	}
	return receipt, nil
}

// convertBlockReceiptsParallel converts a finalized block's receipts across the executor's worker pool.
func (e *Executor) convertBlockReceiptsParallel(
	ctx context.Context,
	block finalizedBlock,
) ([]receipthash.HashableReceipt, error) {
	count := len(block.receipts)
	if e.occPool == nil || e.closed.Load() || count < occParallelReceiptThreshold {
		return convertBlockReceipts(block)
	}
	receipts := make([]receipthash.HashableReceipt, count)
	chunk := occChunkSize(count, e.cfg.OCCWorkers)
	ranges := occRanges(count, chunk)
	err := e.occPool.Run(ctx, len(ranges), func(workerCtx context.Context, workerID int, workers int) error {
		for rangeIndex := workerID; rangeIndex < len(ranges); rangeIndex += workers {
			for i := ranges[rangeIndex].start; i < ranges[rangeIndex].end; i++ {
				if err := workerCtx.Err(); err != nil {
					return err
				}
				receipt, err := convertBlockReceipt(block, i)
				if err != nil {
					return err
				}
				receipts[i] = receipt
			}
		}
		return nil
	})
	if errors.Is(err, errOCCWorkerPoolClosed) {
		return convertBlockReceipts(block)
	}
	if err != nil {
		return nil, err
	}
	return receipts, nil
}

// occParallelReceiptThreshold is the block size below which fanning receipt conversion out costs more
// than it saves.
const occParallelReceiptThreshold = 64

func newReceiptContext(ctx context.Context, blockHeight int64) sdk.Context {
	return sdk.NewContext(nil, tmproto.Header{Height: blockHeight}, false).WithContext(ctx)
}
