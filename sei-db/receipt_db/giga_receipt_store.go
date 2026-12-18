package receiptdb

import (
	"context"

	receipttypes "github.com/sei-protocol/sei-chain/sei-db/receipt_db/types"

	"github.com/ethereum/go-ethereum/common"
	sdk "github.com/sei-protocol/sei-chain/sei-cosmos/types"
	controllertypes "github.com/sei-protocol/sei-chain/sei-db/controller/types"
	tmutils "github.com/sei-protocol/sei-chain/sei-tendermint/libs/utils"
	evmtypes "github.com/sei-protocol/sei-chain/x/evm/types"
)

// GigaReceiptStore stores EVM block receipts and indexes for Giga.
type GigaReceiptStore interface {
	controllertypes.PrunableStore
	LogReader

	// LatestVersion is the highest block whose receipts are queryable. A write may land after
	// SetReceipts returns, so a reader follows this rather than the height it last wrote.
	LatestVersion() int64

	// Head observes the highest block whose receipts are queryable.
	Head() tmutils.AtomicRecv[int64]

	EarliestVersion() int64

	// GetBlockTxHashes returns a block's transaction hashes in stored order. A stored empty
	// block returns Some(empty); an unrecorded or pruned block returns None.
	GetBlockTxHashes(height int64) (tmutils.Option[[]common.Hash], error)

	// GetBlockHeader returns stored metadata for a retained block, or None.
	GetBlockHeader(ctx context.Context, number uint64) (tmutils.Option[BlockHeader], error)
	// GetBlockHeaderByHash returns stored metadata for a retained block with hash, or None.
	GetBlockHeaderByHash(ctx context.Context, hash common.Hash) (tmutils.Option[BlockHeader], error)

	GetReceipt(ctx sdk.Context, txHash common.Hash) (*evmtypes.Receipt, error)

	// SetReceipts writes the block's receipts, carrying the version markers with them. An
	// implementation may apply the write in the background; LatestVersion reports when it lands.
	//
	// Every block must be written, one that produced no receipts included; an implementation may
	// refuse a write that skips a block. A block's receipts arrive in one call; an implementation may
	// refuse a second write of the same block. One that keeps BlockStats records BlockBaseFee(ctx) as
	// the block's BaseFee. Each log's Index is its position in the block, counted across the block's
	// transactions, and is returned as stored.
	SetReceipts(ctx sdk.Context, receipts []receipttypes.ReceiptRecord) error

	// Flush returns once every write made by a SetReceipts() call that returned before it has landed
	// and is reflected in LatestVersion().
	Flush() error

	// GetBlockStats returns the aggregate stats recorded when the block's receipts were written.
	// See ErrNotFound and ErrBlockStatsNotSupported.
	GetBlockStats(ctx sdk.Context, blockNumber uint64) (receipttypes.BlockStats, error)

	// GetBlockReceipts returns a block's receipts in execution order. A stored empty block returns
	// Some(empty); an unrecorded or pruned block returns None.
	GetBlockReceipts(blockNumber uint64) (tmutils.Option[[]receipttypes.ReceiptRecord], error)

	Close() error
}
