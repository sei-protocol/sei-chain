package receiptdb

import (
	"context"
	"fmt"
	"math"

	"github.com/ethereum/go-ethereum/common"
	ethtypes "github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/eth/filters"

	controllertypes "github.com/sei-protocol/sei-chain/sei-db/controller/types"
	"github.com/sei-protocol/sei-chain/sei-db/receipt_db/logfilter"
	receipttypes "github.com/sei-protocol/sei-chain/sei-db/receipt_db/types"
	abevm "github.com/sei-protocol/sei-chain/sei-tendermint/autobahn/evm"
	tmutils "github.com/sei-protocol/sei-chain/sei-tendermint/libs/utils"
	evmtypes "github.com/sei-protocol/sei-chain/x/evm/types"
)

// EvmBlockHeaderWithTxHashes contains a block header, its ordered transaction hashes, and their total size in bytes.
type EvmBlockHeaderWithTxHashes struct {
	abevm.EvmBlockHeader
	TxHashes []common.Hash
	TxBytes  uint64
}

// BlockHeaderWithTxHashes returns the header, ordered transaction hashes, and total transaction size of block.
func BlockHeaderWithTxHashes(block *abevm.EvmBlock) (EvmBlockHeaderWithTxHashes, error) {
	if block.Height > math.MaxInt64 {
		return EvmBlockHeaderWithTxHashes{}, fmt.Errorf("block height %d exceeds int64 range", block.Height)
	}
	summary := EvmBlockHeaderWithTxHashes{
		EvmBlockHeader: block.EvmBlockHeader,
		TxHashes:       make([]common.Hash, len(block.Txs)),
	}
	for i, raw := range block.Txs {
		var tx ethtypes.Transaction
		if err := tx.UnmarshalBinary(raw); err != nil {
			return EvmBlockHeaderWithTxHashes{}, fmt.Errorf("decode transaction at block %d index %d: %w", block.Height, i, err)
		}
		summary.TxHashes[i] = tx.Hash()
		summary.TxBytes += uint64(len(raw)) //nolint:gosec // Transaction lengths are non-negative.
	}
	return summary, nil
}

// GigaReceiptStore stores EVM block receipts and indexes for Giga.
type GigaReceiptStore interface {
	controllertypes.PrunableStore

	// GetBlockHeader returns the retained EVM header at height, or None when absent or pruned.
	GetBlockHeader(ctx context.Context, height abevm.EvmHeight) (tmutils.Option[abevm.EvmBlockHeader], error)

	// GetBlockHeaderByHash returns the retained EVM header with hash, or None when absent or pruned.
	GetBlockHeaderByHash(ctx context.Context, hash common.Hash) (tmutils.Option[abevm.EvmBlockHeader], error)

	// GetBlockHeaderWithTxHashes returns the retained header and transaction hashes at height.
	GetBlockHeaderWithTxHashes(ctx context.Context, height abevm.EvmHeight) (tmutils.Option[EvmBlockHeaderWithTxHashes], error)

	// GetBlockHeaderWithTxHashesByHash returns the retained header and transaction hashes of the block with hash.
	GetBlockHeaderWithTxHashesByHash(ctx context.Context, hash common.Hash) (tmutils.Option[EvmBlockHeaderWithTxHashes], error)

	// FilterLogs returns matching logs within the inclusive block range.
	FilterLogs(ctx context.Context, fromBlock, toBlock abevm.EvmHeight, crit filters.FilterCriteria, budget *logfilter.LogBudget) ([]*ethtypes.Log, error)

	// LatestVersion is the highest block whose receipts are queryable.
	LatestVersion() abevm.EvmHeight

	// Head observes the highest block whose receipts are queryable.
	Head() tmutils.AtomicRecv[abevm.EvmHeight]

	EarliestVersion() abevm.EvmHeight

	GetReceipt(ctx context.Context, txHash common.Hash) (*evmtypes.Receipt, error)

	// SetBlock stores the finalized header and receipts in one write. Head advances
	// when both are queryable. txBytes is the total encoded transaction size and is zero for an empty block.
	SetBlock(ctx context.Context, header abevm.EvmBlockHeader, txBytes uint64, receipts []receipttypes.ReceiptRecord) error

	// Flush waits for all previously accepted block writes to become queryable.
	Flush() error

	// GetBlockStats returns the aggregate stats recorded when the block's receipts were written.
	// See ErrNotFound and ErrBlockStatsNotSupported.
	GetBlockStats(ctx context.Context, blockNumber abevm.EvmHeight) (receipttypes.BlockStats, error)

	// GetBlockReceipts returns a block's receipts in execution order. A stored empty block returns
	// Some(empty); an unrecorded or pruned block returns None.
	GetBlockReceipts(blockNumber abevm.EvmHeight) (tmutils.Option[[]receipttypes.ReceiptRecord], error)

	Close() error
}
