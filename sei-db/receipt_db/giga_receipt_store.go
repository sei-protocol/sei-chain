package receiptdb

import (
	"context"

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

// EvmBlockHeaderWithTxHashes contains the metadata for an EVM block response with transaction hashes.
type EvmBlockHeaderWithTxHashes struct {
	abevm.EvmBlockHeader
	TxHashes []common.Hash
	TxBytes  uint64
}

// GigaReceiptStore stores EVM block receipts and indexes for Giga.
type GigaReceiptStore interface {
	controllertypes.PrunableStore
	BlockHeaderReader

	// FilterLogs returns matching logs within the inclusive block range.
	FilterLogs(ctx context.Context, fromBlock, toBlock abevm.EvmHeight, crit filters.FilterCriteria, budget *logfilter.LogBudget) ([]*ethtypes.Log, error)

	// LatestVersion is the highest block whose receipts are queryable.
	LatestVersion() abevm.EvmHeight

	// Head observes the highest block whose receipts are queryable.
	Head() tmutils.AtomicRecv[abevm.EvmHeight]

	EarliestVersion() abevm.EvmHeight

	// GetBlockTxHashes returns a retained block's transaction hashes in execution order.
	// A stored empty block returns Some(empty). An absent block returns None.
	GetBlockTxHashes(height abevm.EvmHeight) (tmutils.Option[[]common.Hash], error)

	GetReceipt(ctx context.Context, txHash common.Hash) (*evmtypes.Receipt, error)

	// SetBlock stores the finalized header and receipts in one write. Head advances
	// when both are queryable.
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
