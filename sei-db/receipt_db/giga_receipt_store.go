package receiptdb

import (
	"context"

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
	// SetBlock returns, so a reader follows this rather than the height it last wrote.
	LatestVersion() abevm.EvmHeight

	// Head observes the highest block whose receipts are queryable.
	Head() tmutils.AtomicRecv[abevm.EvmHeight]

	EarliestVersion() abevm.EvmHeight

	// SetBlock stores metadata and receipts together. Head advances only after both are queryable.
	SetBlock(ctx context.Context, block BlockMetadata, receipts []receipttypes.ReceiptRecord) error

	// GetBlockMetadata returns a retained block's metadata, or None when absent or pruned.
	GetBlockMetadata(ctx context.Context, height abevm.EvmHeight) (tmutils.Option[BlockMetadata], error)

	// GetBlockMetadataByHash returns a retained block's metadata by its served EVM block hash.
	GetBlockMetadataByHash(ctx context.Context, hash common.Hash) (tmutils.Option[BlockMetadata], error)

	// GetBlockTxHashes returns a block's transaction hashes in stored order. A stored empty
	// block returns Some(empty); an unrecorded or pruned block returns None.
	GetBlockTxHashes(height abevm.EvmHeight) (tmutils.Option[[]common.Hash], error)

	GetReceipt(ctx context.Context, txHash common.Hash) (*evmtypes.Receipt, error)

	// Flush returns once every write made by a SetBlock() call that returned before it has landed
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
