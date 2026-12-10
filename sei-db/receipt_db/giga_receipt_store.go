package receiptdb

import (
	"context"
	"math/big"

	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/eth/filters"
	"github.com/sei-protocol/sei-chain/sei-db/receipt_db/logfilter"
	receipttypes "github.com/sei-protocol/sei-chain/sei-db/receipt_db/types"
	abevm "github.com/sei-protocol/sei-chain/sei-tendermint/autobahn/evm"

	"github.com/ethereum/go-ethereum/common"
	controllertypes "github.com/sei-protocol/sei-chain/sei-db/controller/types"
	tmutils "github.com/sei-protocol/sei-chain/sei-tendermint/libs/utils"
	evmtypes "github.com/sei-protocol/sei-chain/x/evm/types"
)

// GigaReceiptStore stores EVM block receipts and indexes for Giga.
type GigaReceiptStore interface {
	controllertypes.PrunableStore

	// LatestVersion is the highest block whose receipts are queryable. A write may land after
	// SetReceipts returns, so a reader follows this rather than the height it last wrote.
	LatestVersion() abevm.EvmHeight

	// Head observes the highest block whose receipts are queryable.
	Head() tmutils.AtomicRecv[abevm.EvmHeight]

	EarliestVersion() abevm.EvmHeight

	// GetBlockTxHashes returns a block's transaction hashes in stored order. A stored empty
	// block returns Some(empty); an unrecorded or pruned block returns None.
	GetBlockTxHashes(height abevm.EvmHeight) (tmutils.Option[[]common.Hash], error)

	GetReceipt(ctx context.Context, txHash common.Hash) (*evmtypes.Receipt, error)

	// SetReceipts writes the block's receipts, carrying the version markers with them. An
	// implementation may apply the write in the background; LatestVersion reports when it lands.
	//
	// Every block must be written, one that produced no receipts included; an implementation may
	// refuse a write that skips a block. A block's receipts arrive in one call; an implementation may
	// refuse a second write of the same block. One that keeps BlockStats records baseFee as
	// the block's BaseFee.
	SetReceipts(ctx context.Context, height abevm.EvmHeight, baseFee tmutils.Option[*big.Int], receipts []receipttypes.ReceiptRecord) error

	// Flush returns once every write made by a SetReceipts() call that returned before it has landed
	// and is reflected in LatestVersion().
	Flush() error

	// GetBlockStats returns the aggregate stats recorded when the block's receipts were written.
	// See ErrNotFound and ErrBlockStatsNotSupported.
	GetBlockStats(ctx context.Context, blockNumber abevm.EvmHeight) (receipttypes.BlockStats, error)

	// GetBlockReceipts returns a block's receipts in execution order. A stored empty block returns
	// Some(empty); an unrecorded or pruned block returns None.
	GetBlockReceipts(blockNumber abevm.EvmHeight) (tmutils.Option[[]receipttypes.ReceiptRecord], error)

	// FilterLogs returns matching logs in the inclusive block range.
	FilterLogs(ctx context.Context, fromBlock, toBlock abevm.EvmHeight, crit filters.FilterCriteria, budget *logfilter.LogBudget) ([]*types.Log, error)

	Close() error
}
