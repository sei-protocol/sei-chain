package bootstrap

import (
	"context"
	"math"
	"math/big"

	"github.com/ethereum/go-ethereum/common"
	ethtypes "github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/eth/filters"

	"github.com/sei-protocol/sei-chain/giga/apphash/receipthash"
	"github.com/sei-protocol/sei-chain/sei-db/receipt_db/logfilter"
	receipttypes "github.com/sei-protocol/sei-chain/sei-db/receipt_db/types"
	gigatypes "github.com/sei-protocol/sei-chain/sei-db/state_db/giga/types"
	abevm "github.com/sei-protocol/sei-chain/sei-tendermint/autobahn/evm"
	"github.com/sei-protocol/sei-chain/sei-tendermint/libs/utils"
)

// FirstBlockHeightAvailable stands in for the lowest block a read view can start at, when passed as the first block
// of a read view. Every block from it up to the latest is held by the local stores or the archive.
const FirstBlockHeightAvailable uint64 = math.MaxUint64 - 1

// LatestBlockHeightAvailable stands in for the highest block that the block, receipt and historical state stores all
// hold, when passed as the last block of a read view.
const LatestBlockHeightAvailable uint64 = math.MaxUint64

// StorageReadView reads blocks, receipts and historical state over a fixed range of blocks, every one of which the
// local stores or the archive hold. No data in the range is pruned until the view is closed, so use caution when
// holding a view over old blocks or a large range of blocks.
type StorageReadView interface {
	// Returns the reader of the historical state.
	StateView() HistoricalStateView

	// Returns the reader of receipts and logs.
	ReceiptView() ReceiptView

	// Returns the reader of blocks.
	BlockView() BlockView

	// Returns the first and last block of the view, inclusive.
	ViewRange() (firstBlockHeight uint64, lastBlockHeight uint64)

	// Releases the view, after which its data in range may be pruned and its readers must not be used.
	Close() error
}

// HistoricalStateView reads the state after each block in a read view's range, from the historical state DB or the
// archive. The state at height 0 is the state before the first block. A height outside the range is an error.
type HistoricalStateView interface {
	// Opens the state after the provided block. The caller must close it before closing the read view.
	ViewAt(ctx context.Context, height uint64) (gigatypes.StateView, error)

	// Returns the base fee each block in the range ran at, keyed by block.
	BaseFees(
		ctx context.Context,
		// The first block of the range, inclusive.
		from uint64,
		// The last block of the range, inclusive.
		to uint64,
	) (map[uint64]*big.Int, error)
}

// ReceiptView reads the receipts, logs and receipt stats of the blocks in a read view's range, from the receipt store
// or the archive. A height outside the range is an error. Height 0 has no receipts, logs or stats. A hash whose
// block lies outside the range is not found.
type ReceiptView interface {
	// Returns the provided block's receipts in execution order.
	BlockReceipts(ctx context.Context, height uint64) ([]receipthash.IndexedReceipt, error)

	// Returns the union of the provided block's log blooms.
	BlockBloom(ctx context.Context, height uint64) (ethtypes.Bloom, error)

	// Returns the aggregate stats of the provided block's receipts.
	BlockStats(ctx context.Context, height uint64) (receipttypes.BlockStats, error)

	// Returns the stats of each block in the range, keyed by block.
	BlockStatsRange(
		ctx context.Context,
		// The first block of the range, inclusive.
		from uint64,
		// The last block of the range, inclusive.
		to uint64,
		// The reward percentiles to compute for each block.
		percentiles []float64,
	) (map[uint64]receipttypes.BlockStats, error)

	// Returns the logs in the range's blocks that crit matches.
	FilterLogs(
		ctx context.Context,
		// The first block of the range, inclusive.
		from uint64,
		// The last block of the range, inclusive.
		to uint64,
		crit filters.FilterCriteria,
		// Charged for each matched log. Nil disables the query caps.
		budget *logfilter.LogBudget,
	) ([]*ethtypes.Log, error)

	// Returns the receipt of the transaction with the provided hash, which names its block and its index in that
	// block, or None when no block in the range holds it.
	TransactionReceipt(ctx context.Context, hash common.Hash) (utils.Option[receipthash.IndexedReceipt], error)
}

// BlockView reads the blocks in a read view's range, from the block store or the archive. A returned block carries
// no execution results. A height outside the range is an error, as is height 0, which no block has. A hash whose
// block lies outside the range is not found.
type BlockView interface {
	// Returns the block at the provided height.
	BlockByNumber(ctx context.Context, height uint64) (*abevm.EvmBlock, error)

	// Returns the block with the provided hash, or None when no block in the range has it.
	BlockByHash(ctx context.Context, hash common.Hash) (utils.Option[*abevm.EvmBlock], error)
}
