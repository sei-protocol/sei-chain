package rpc

import (
	"context"
	"errors"
	"fmt"
	"math"
	"math/big"
	"sort"
	"sync/atomic"
	"time"

	"github.com/ethereum/go-ethereum/common"
	ethtypes "github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/eth/filters"

	"github.com/sei-protocol/sei-chain/sei-db/archive"
	receiptdb "github.com/sei-protocol/sei-chain/sei-db/receipt_db"
	"github.com/sei-protocol/sei-chain/sei-db/receipt_db/logfilter"
	"github.com/sei-protocol/sei-chain/sei-tendermint/libs/utils"
)

// These mirror the legacy evmrpc defaults for evm.max_blocks_for_log and
// evm.max_log_no_block (evmrpc/config); the EVM-only RPC has no config of its
// own yet, so keep the two in step when changing either.
const (
	// maxBlocksForLogs is the widest inclusive block range one eth_getLogs
	// query may cover.
	maxBlocksForLogs = 2000
	// maxLogsPerQuery is the most logs one eth_getLogs query may return.
	maxLogsPerQuery = 10000
)

var (
	errLogRangeTooWide    = fmt.Errorf("eth_getLogs block range exceeds %d blocks", maxBlocksForLogs)
	errLogRangeInverted   = errors.New("eth_getLogs fromBlock is after toBlock")
	errLogRangePruned     = errors.New("eth_getLogs block is pruned")
	errLogRangeNotIndexed = errors.New("eth_getLogs block is not yet indexed")
	// errUnknownBlock is go-ethereum's error for a blockHash filter naming a block it does not have.
	errUnknownBlock = errors.New("unknown block")
)

// invalidParamsError is a JSON-RPC error reporting that the request's
// parameters are invalid.
type invalidParamsError struct {
	error
}

// ErrorCode returns the JSON-RPC invalid params error code.
func (*invalidParamsError) ErrorCode() int {
	return -32602
}

func (e *invalidParamsError) Unwrap() error {
	return e.error
}

const (
	// archiveFloorTimeout bounds the read of the archive's first block.
	archiveFloorTimeout = 2 * time.Second
	// archiveFloorRetryDelay is how long a failed or empty read of the archive's first block is not repeated.
	archiveFloorRetryDelay = 10 * time.Second
)

type filterAPI struct {
	backend Backend
	store   receiptdb.GigaReceiptStore
	filters *filterRegistry
	// maxBlockFilterHashes caps the unpolled blocks a block filter may fall behind by; zero
	// disables the cap.
	maxBlockFilterHashes uint64
	// history serves the log ranges below the store's retention floor. A nil history serves none.
	history archive.ArchivalReader
	// archiveFirst is the archive's first block once it is read, or 0.
	archiveFirst atomic.Uint64
	// archiveRetryAt is the unix time in nanoseconds before which the archive's first block is not read again.
	archiveRetryAt atomic.Int64
}

// GetLogs returns the logs matching crit from finalized blocks. Open and tag
// bounds resolve to the latest indexed block; an explicit bound outside the
// receipt store's indexed heights is an error rather than a partial answer, so
// a caller never mistakes a lagging or pruned store for an empty range.
func (api *filterAPI) GetLogs(ctx context.Context, crit filters.FilterCriteria) ([]*ethtypes.Log, error) {
	fromBlock, toBlock, err := api.resolveLogRange(ctx, crit)
	if err != nil {
		return nil, err
	}
	if toBlock-fromBlock+1 > maxBlocksForLogs {
		return nil, &invalidParamsError{error: errLogRangeTooWide}
	}
	return api.rangeLogs(ctx, crit, fromBlock, toBlock)
}

// rangeLogs returns the logs crit's addresses and topics match in the indexed blocks fromBlock
// through toBlock, within the per-query log caps.
func (api *filterAPI) rangeLogs(ctx context.Context, crit filters.FilterCriteria, fromBlock, toBlock uint64) ([]*ethtypes.Log, error) {
	budget := logfilter.NewLogBudget(maxLogsPerQuery, logfilter.DefaultMaxLogBytes)
	logs, err := api.readLogs(ctx, crit, fromBlock, toBlock, budget)
	if err != nil {
		return nil, err
	}
	if err := api.normalizeLogs(ctx, logs); err != nil {
		return nil, err
	}
	if logs == nil {
		logs = []*ethtypes.Log{}
	}
	return logs, nil
}

// readLogs returns the logs in [fromBlock, toBlock] that crit matches, reading a range that starts below the local
// retention floor through the archive and any other range from the local store.
func (api *filterAPI) readLogs(
	ctx context.Context,
	crit filters.FilterCriteria,
	fromBlock, toBlock uint64,
	budget *logfilter.LogBudget,
) ([]*ethtypes.Log, error) {
	strict := logfilter.WithStrictTopicCount(ctx)
	if floor := api.store.EarliestVersion(); api.history != nil && floor > 0 && fromBlock < uint64(floor) { //nolint:gosec // floor is positive
		return api.readArchivedLogs(strict, crit, fromBlock, toBlock, budget)
	}
	return api.readLocalLogs(strict, crit, fromBlock, toBlock, budget)
}

// readArchivedLogs returns the logs in [fromBlock, toBlock] for a range that starts below the local floor. The
// archive answers up to its committed head, which trails the local store, so the blocks above that head are read
// from the local store, which must still retain them.
func (api *filterAPI) readArchivedLogs(
	ctx context.Context,
	crit filters.FilterCriteria,
	fromBlock, toBlock uint64,
	budget *logfilter.LogBudget,
) ([]*ethtypes.Log, error) {
	head := api.history.LatestBlock()
	if toBlock <= head {
		return api.archiveLogs(ctx, crit, fromBlock, toBlock, budget)
	}
	// fromBlock is at or below head here: the floor is above fromBlock and at most head+1.
	if floor := api.store.EarliestVersion(); floor > 0 && uint64(floor) > head+1 { //nolint:gosec // floor is positive
		return nil, fmt.Errorf("%w: blocks %d through %d are neither archived nor retained",
			errLogRangeNotIndexed, head+1, uint64(floor)-1) //nolint:gosec // floor is positive
	}
	older, err := api.archiveLogs(ctx, crit, fromBlock, head, budget)
	if err != nil {
		return nil, err
	}
	newer, err := api.readLocalLogs(ctx, crit, head+1, toBlock, budget)
	if err != nil {
		return nil, err
	}
	return append(older, newer...), nil
}

// readLocalLogs returns the logs in [fromBlock, toBlock] the local store holds that crit matches.
func (api *filterAPI) readLocalLogs(
	ctx context.Context,
	crit filters.FilterCriteria,
	fromBlock, toBlock uint64,
	budget *logfilter.LogBudget,
) ([]*ethtypes.Log, error) {
	logs, err := api.store.FilterLogs(receiptContext(ctx), fromBlock, toBlock, crit, budget)
	if err != nil {
		return nil, fmt.Errorf("filter logs: %w", err)
	}
	// The store clamps to the retention floor it sees at read time. A floor
	// that rose since resolveLogRange means the answer covers less than asked.
	if floor := api.store.EarliestVersion(); floor > 0 && fromBlock < uint64(floor) { //nolint:gosec // floor is positive
		return nil, fmt.Errorf("%w: block %d; earliest available block is %d", errLogRangePruned, fromBlock, floor)
	}
	return logs, nil
}

// archiveLogs returns the logs in [fromBlock, toBlock] the archive holds that crit matches, charging each to budget.
func (api *filterAPI) archiveLogs(
	ctx context.Context,
	crit filters.FilterCriteria,
	fromBlock, toBlock uint64,
	budget *logfilter.LogBudget,
) ([]*ethtypes.Log, error) {
	var logs []*ethtypes.Log
	// The budget's error is kept apart from the read's, so the caller sees the budget's message as the local
	// store reports it.
	var budgetErr error
	err := api.history.FilterLogs(ctx, fromBlock, toBlock, crit, func(lg *ethtypes.Log) error {
		if !logfilter.MatchLogForQuery(ctx, lg, crit) {
			return nil
		}
		if err := budget.Reserve(lg); err != nil {
			budgetErr = err
			return err
		}
		logs = append(logs, lg)
		return nil
	})
	if budgetErr != nil {
		return nil, fmt.Errorf("filter logs: %w", budgetErr)
	}
	if err != nil {
		// A cancelled scan can fail in the client as a connection error, so the request's own error is reported.
		if ctxErr := ctx.Err(); ctxErr != nil {
			return nil, ctxErr
		}
		return nil, fmt.Errorf("filter logs from the archive: %w", err)
	}
	return logs, nil
}

// logIndexedRange returns the inclusive range eth_getLogs answers for. It starts at the archive's first block when
// the archive holds blocks below the local retention floor, and ends at the lower of the committed head and the
// last block the store indexed.
func (api *filterAPI) logIndexedRange(ctx context.Context) (uint64, uint64) {
	earliest, latest := indexedRange(ctx, api.backend, api.store)
	if api.history == nil || api.store.EarliestVersion() <= 0 {
		return earliest, latest
	}
	if first, ok := api.archiveFirstBlock(ctx); ok && first < earliest {
		earliest = first
	}
	return earliest, latest
}

// archiveFirstBlock returns the archive's first block and whether it is known. A block that was read is kept; a
// failed or empty read is not repeated until archiveFloorRetryDelay has passed. The read is not bound to ctx, so a
// request that ends during it does not fail the read for every later request.
func (api *filterAPI) archiveFirstBlock(ctx context.Context) (uint64, bool) {
	if first := api.archiveFirst.Load(); first != 0 {
		return first, true
	}
	if time.Now().UnixNano() < api.archiveRetryAt.Load() {
		return 0, false
	}
	readCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), archiveFloorTimeout)
	defer cancel()
	first, err := api.history.FirstBlock(readCtx)
	if err != nil || first == 0 {
		api.archiveRetryAt.Store(time.Now().Add(archiveFloorRetryDelay).UnixNano())
		return 0, false
	}
	api.archiveFirst.Store(first)
	return first, true
}

// resolveLogRange turns crit into an inclusive [fromBlock, toBlock] height
// range within the heights the receipt store has indexed.
func (api *filterAPI) resolveLogRange(ctx context.Context, crit filters.FilterCriteria) (uint64, uint64, error) {
	if crit.BlockHash != nil {
		found, err := api.backend.BlockByHash(ctx, *crit.BlockHash)
		if err != nil {
			return 0, 0, translateBlockError(err, utils.None[int64]())
		}
		block, ok := found.Get()
		if !ok {
			return 0, 0, errUnknownBlock
		}
		height := uint64(block.Height)
		earliest, latest := api.logIndexedRange(ctx)
		return height, height, checkIndexed(height, height, earliest, latest)
	}

	earliest, latest := api.logIndexedRange(ctx)
	fromBlock, err := resolveLogBound(crit.FromBlock, earliest, latest)
	if err != nil {
		return 0, 0, err
	}
	toBlock, err := resolveLogBound(crit.ToBlock, earliest, latest)
	if err != nil {
		return 0, 0, err
	}
	if fromBlock > toBlock {
		return 0, 0, &invalidParamsError{error: errLogRangeInverted}
	}
	return fromBlock, toBlock, checkIndexed(fromBlock, toBlock, earliest, latest)
}

// indexedRange returns the inclusive height range the receipt store can
// answer for: from its retention floor to the lower of the committed head and
// the last block whose receipts it has indexed.
func indexedRange(ctx context.Context, backend Backend, store receiptdb.GigaReceiptStore) (uint64, uint64) {
	latest := committedHead(ctx, backend)
	if stored := store.LatestVersion(); stored >= 0 {
		latest = min(latest, stored)
	}
	earliest := uint64(earliestRetainedHeight(backend, store)) //nolint:gosec // never below the first block
	return earliest, utils.Clamp[uint64](latest)
}

// checkIndexed reports whether [fromBlock, toBlock] lies within
// [earliest, latest], naming the offending bound otherwise.
func checkIndexed(fromBlock, toBlock, earliest, latest uint64) error {
	if fromBlock < earliest {
		return fmt.Errorf("%w: block %d; earliest available block is %d", errLogRangePruned, fromBlock, earliest)
	}
	if toBlock > latest {
		return fmt.Errorf("%w: block %d; latest indexed block is %d", errLogRangeNotIndexed, toBlock, latest)
	}
	return nil
}

// resolveLogBound maps a filter bound to a height: an omitted bound or a head tag is latest,
// earliest and 0x0 are the retention floor, and a height passes through.
func resolveLogBound(bound *big.Int, earliest, latest uint64) (uint64, error) {
	kind, err := classifyFilterBound(bound)
	if err != nil {
		return 0, err
	}
	switch kind {
	case headBlock:
		return latest, nil
	case earliestBlock:
		return earliest, nil
	}
	return bound.Uint64(), nil
}

// normalizeLogs fills the BlockHash the store left zero, from the finalized block, and orders logs by block and
// index. A log that already names its block keeps it, as an archived log does.
func (api *filterAPI) normalizeLogs(ctx context.Context, logs []*ethtypes.Log) error {
	blockHashes := make(map[uint64]common.Hash)
	for _, lg := range logs {
		if err := ctx.Err(); err != nil {
			return err
		}
		if lg.BlockHash != (common.Hash{}) {
			continue
		}
		blockHash, ok := blockHashes[lg.BlockNumber]
		if !ok {
			var err error
			if blockHash, err = api.blockHash(ctx, lg.BlockNumber); err != nil {
				return err
			}
			blockHashes[lg.BlockNumber] = blockHash
		}
		lg.BlockHash = blockHash
	}
	sort.SliceStable(logs, func(i, j int) bool {
		if logs[i].BlockNumber != logs[j].BlockNumber {
			return logs[i].BlockNumber < logs[j].BlockNumber
		}
		return logs[i].Index < logs[j].Index
	})
	return nil
}

func (api *filterAPI) blockHash(ctx context.Context, blockNumber uint64) (common.Hash, error) {
	if blockNumber > math.MaxInt64 {
		return common.Hash{}, fmt.Errorf("log block number %d exceeds int64", blockNumber)
	}
	height := int64(blockNumber)
	// TODO: Use a header-only backend lookup for the road header hash. loadBackendBlock
	// rebuilds the EVM block, walking receipts in GetBlockTxHashes and hashing every
	// lane transaction in evmBlock. pollBlockHashes pays this cost for every block;
	// eth_getLogs and log filter polls pay it for each block with logs, so hash lookup
	// cost grows with block size instead of just block count.
	block, err := loadBackendBlock(ctx, api.backend, utils.Some(height))
	if err != nil {
		return common.Hash{}, fmt.Errorf("read log block %d: %w", blockNumber, err)
	}
	return block.Hash, nil
}
