// Package receiptdb defines the Sei v2 and Giga receipt store interfaces.
package receiptdb

import (
	"errors"
	"fmt"

	receipttypes "github.com/sei-protocol/sei-chain/sei-db/receipt_db/types"

	"github.com/ethereum/go-ethereum/common"
	ethtypes "github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/eth/filters"
	sdk "github.com/sei-protocol/sei-chain/sei-cosmos/types"
	"github.com/sei-protocol/sei-chain/sei-db/receipt_db/logfilter"
	evmtypes "github.com/sei-protocol/sei-chain/x/evm/types"
)

// Sentinel errors for consistent error checking.
var (
	ErrNotFound               = errors.New("receipt not found")
	ErrNotConfigured          = errors.New("receipt store not configured")
	ErrRangeQueryNotSupported = errors.New("range query not supported by this backend")
	// ErrBlockStatsNotSupported is returned by GetBlockStats when the backend never recorded
	// block stats for that block; the caller falls back to summing its receipts.
	ErrBlockStatsNotSupported = errors.New("block stats not supported")
	// ErrLogRangePruned reports a log range that reaches below the lowest block whose logs are held.
	ErrLogRangePruned = errors.New("eth_getLogs block is pruned")
	// ErrLogRangeNotIndexed reports a log range that reaches a block whose logs are not held.
	ErrLogRangeNotIndexed = errors.New("eth_getLogs block is not yet indexed")
)

// ReceiptStore stores Sei v2 receipts, including reads from the legacy Cosmos KV store.
type ReceiptStore interface {
	// LatestVersion is the highest block whose receipts are queryable.
	LatestVersion() int64
	EarliestVersion() int64
	GetReceipt(ctx sdk.Context, txHash common.Hash) (*evmtypes.Receipt, error)
	// GetReceiptFromStore reads receipts without falling back to the Cosmos KV store.
	GetReceiptFromStore(ctx sdk.Context, txHash common.Hash) (*evmtypes.Receipt, error)
	// SetReceipts writes receipts at ctx's block height, possibly asynchronously.
	SetReceipts(ctx sdk.Context, receipts []receipttypes.ReceiptRecord) error
	// Flush waits for all previously accepted receipt writes to become queryable.
	Flush() error
	Close() error
}

// LogReader queries receipt logs across a range of blocks.
// The budget is charged per matched log; nil disables query caps.
type LogReader interface {
	FilterLogs(
		ctx sdk.Context,
		fromBlock uint64,
		toBlock uint64,
		crit filters.FilterCriteria,
		budget *logfilter.LogBudget,
	) ([]*ethtypes.Log, error)
}

// VersionPinner is implemented by receipt stores whose version markers can be written directly. It
// is for a caller that put receipts in place by other means and has to state the window they cover.
type VersionPinner interface {
	SetLatestVersion(version int64) error
	SetEarliestVersion(version int64) error
}

// PinVersions widens store's queryable window to [earliest, latest], reporting a store that cannot
// be pinned rather than leaving the window unset.
func PinVersions(store ReceiptStore, earliest, latest int64) error {
	pinner, ok := store.(VersionPinner)
	if !ok {
		return fmt.Errorf("receipt store %T cannot pin versions", store)
	}
	if err := pinner.SetLatestVersion(latest); err != nil {
		return err
	}
	return pinner.SetEarliestVersion(earliest)
}
