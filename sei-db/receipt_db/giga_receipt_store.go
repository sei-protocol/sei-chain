package receiptdb

import (
	"math/big"

	"github.com/sei-protocol/sei-chain/giga/apphash/receipthash"
	receipttypes "github.com/sei-protocol/sei-chain/sei-db/receipt_db/types"

	"github.com/ethereum/go-ethereum/common"
	sdk "github.com/sei-protocol/sei-chain/sei-cosmos/types"
	controllertypes "github.com/sei-protocol/sei-chain/sei-db/controller/types"
	tmutils "github.com/sei-protocol/sei-chain/sei-tendermint/libs/utils"
)

// GigaReceiptStore stores EVM block receipts and indexes for Giga.
type GigaReceiptStore interface {
	controllertypes.PrunableStore
	LogReader

	// LatestVersion returns the highest block whose receipts are queryable, or 0 when none are. A write may land
	// after SetReceipts() returns, so a reader follows this rather than the block it last wrote.
	LatestVersion() uint64

	// Head observes the highest block whose receipts are queryable.
	Head() tmutils.AtomicRecv[uint64]

	// EarliestVersion returns the lowest block whose receipts are retained, or 0 when the store holds none.
	EarliestVersion() uint64

	// GetBlockTxHashes returns a block's transaction hashes in stored order. A stored empty
	// block returns Some(empty); an unrecorded or pruned block returns None.
	GetBlockTxHashes(blockNumber uint64) (tmutils.Option[[]common.Hash], error)

	// GetReceipt returns the receipt of the transaction with txHash. An unknown or pruned receipt returns None.
	GetReceipt(ctx sdk.Context, txHash common.Hash) (tmutils.Option[receipthash.IndexedReceipt], error)

	// SetReceipts writes a block's receipts, carrying the version markers with them. An implementation may
	// apply the write in the background; LatestVersion() reports when it lands.
	//
	// Every block must be written, one that produced no receipts included; an implementation may refuse a
	// write that skips a block, a second write of the same block, or one holding a transaction it already holds.
	SetReceipts(
		ctx sdk.Context,
		// The block that holds the receipts, at least 1.
		blockNumber uint64,
		// The base fee the block ran at, recorded as its BlockStats.BaseFee. Nil records none.
		baseFee *big.Int,
		// The block's receipts, in execution order. The slice must not be modified after the call.
		receipts []receipthash.HashableReceipt,
	) error

	// Flush returns once every write made by a SetReceipts() call that returned before it has landed
	// and is reflected in LatestVersion().
	Flush() error

	// GetBlockStats returns the aggregate stats recorded when the block's receipts were written.
	// See ErrNotFound and ErrBlockStatsNotSupported.
	GetBlockStats(ctx sdk.Context, blockNumber uint64) (receipttypes.BlockStats, error)

	// GetBlockReceipts returns a block's receipts in execution order. A stored empty block returns
	// Some(empty); an unrecorded or pruned block returns None.
	GetBlockReceipts(blockNumber uint64) (tmutils.Option[[]receipthash.IndexedReceipt], error)

	Close() error
}
