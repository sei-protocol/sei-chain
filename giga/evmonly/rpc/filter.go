package rpc

import (
	"context"
	"errors"
	"fmt"
	"math"
	"math/big"
	"sort"
	"time"

	abevm "github.com/sei-protocol/sei-chain/sei-tendermint/autobahn/evm"

	"github.com/ethereum/go-ethereum/common"
	ethtypes "github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/eth/filters"

	"github.com/sei-protocol/sei-chain/giga/evmonly/rpc/rpcerr"
	"github.com/sei-protocol/sei-chain/sei-db/archive"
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

const (
	// archiveFloorTimeout bounds the read of the archive's first block.
	archiveFloorTimeout = 2 * time.Second
)

type filterAPI struct {
	backend Backend
	filters *filterRegistry
	// maxBlockFilterHashes caps the unpolled blocks a block filter may fall behind by; zero
	// disables the cap.
	maxBlockFilterHashes uint64
	// history serves the log ranges below the store's retention floor. A nil history serves none.
	history archive.ArchivalReader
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
		return nil, rpcerr.LimitExceeded(errLogRangeTooWide)
	}
	return api.rangeLogs(ctx, crit, fromBlock, toBlock)
}

// rangeLogs returns the logs crit's addresses and topics match in the indexed blocks fromBlock
// through toBlock, within the per-query log caps.
func (api *filterAPI) rangeLogs(ctx context.Context, crit filters.FilterCriteria, fromBlock, toBlock abevm.EvmHeight) ([]*ethtypes.Log, error) {
	budget := logfilter.NewLogBudget(maxLogsPerQuery, logfilter.DefaultMaxLogBytes)
	logs, err := api.readLogs(ctx, crit, fromBlock, toBlock, budget)
	if exceedsLogCaps(err) {
		return nil, rpcerr.LimitExceeded(err)
	}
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
	fromBlock, toBlock abevm.EvmHeight,
	budget *logfilter.LogBudget,
) ([]*ethtypes.Log, error) {
	strict := logfilter.WithStrictTopicCount(ctx)
	if floor := api.backend.EarliestReceiptVersion(); api.history != nil && floor > 0 && fromBlock < floor {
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
	fromBlock, toBlock abevm.EvmHeight,
	budget *logfilter.LogBudget,
) ([]*ethtypes.Log, error) {
	head := abevm.EvmHeight(api.history.LatestBlock())
	if toBlock <= head {
		return api.archiveLogs(ctx, crit, fromBlock, toBlock, budget)
	}
	// fromBlock is at or below head here: the floor is above fromBlock and at most head+1.
	if floor := api.backend.EarliestReceiptVersion(); floor > 0 && floor > head+1 {
		return nil, rpcerr.ResourceUnavailable(fmt.Errorf("%w: blocks %d through %d are neither archived nor retained",
			errLogRangeNotIndexed, head+1, floor-1))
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
	fromBlock, toBlock abevm.EvmHeight,
	budget *logfilter.LogBudget,
) ([]*ethtypes.Log, error) {
	logs, err := api.backend.FilterLogs(ctx, fromBlock, toBlock, crit, budget)
	if err != nil {
		return nil, fmt.Errorf("filter logs: %w", err)
	}
	// The store clamps to the retention floor it sees at read time. A floor
	// that rose since resolveLogRange means the answer covers less than asked.
	if floor := api.backend.EarliestReceiptVersion(); floor > 0 && fromBlock < floor {
		return nil, prunedError(errLogRangePruned, fromBlock, floor)
	}
	return logs, nil
}

// archiveLogs returns the logs in [fromBlock, toBlock] the archive holds that crit matches, charging each to budget.
func (api *filterAPI) archiveLogs(
	ctx context.Context,
	crit filters.FilterCriteria,
	fromBlock, toBlock abevm.EvmHeight,
	budget *logfilter.LogBudget,
) ([]*ethtypes.Log, error) {
	var logs []*ethtypes.Log
	// The budget's error is kept apart from the read's, so the caller sees the budget's message as the local
	// store reports it.
	var budgetErr error
	err := api.history.FilterLogs(ctx, uint64(fromBlock), uint64(toBlock), crit, func(lg *ethtypes.Log) error {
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
func (api *filterAPI) logIndexedRange(ctx context.Context) (abevm.EvmHeight, abevm.EvmHeight) {
	earliest, latest := indexedRange(ctx, api.backend)
	if api.history == nil || api.backend.EarliestReceiptVersion() <= 0 {
		return earliest, latest
	}
	if first, ok := api.archiveFirstBlock(ctx); ok && first < earliest {
		earliest = first
	}
	return earliest, latest
}

// archiveFirstBlock returns the archive's first block and whether it is known.
func (api *filterAPI) archiveFirstBlock(ctx context.Context) (abevm.EvmHeight, bool) {
	// Not bound to ctx: a request that ends during the read must not fail it for the requests after.
	readCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), archiveFloorTimeout)
	defer cancel()
	first, err := api.history.FirstBlock(readCtx)
	if err != nil || first == 0 {
		return 0, false
	}
	return abevm.EvmHeight(first), true
}

// resolveLogRange turns crit into an inclusive [fromBlock, toBlock] height
// range within the heights the receipt store has indexed.
func (api *filterAPI) resolveLogRange(ctx context.Context, crit filters.FilterCriteria) (abevm.EvmHeight, abevm.EvmHeight, error) {
	if crit.BlockHash != nil {
		found, err := api.backend.HeaderByHash(ctx, *crit.BlockHash)
		if err != nil {
			return 0, 0, translateBlockError(err, utils.None[abevm.EvmHeight]())
		}
		block, ok := found.Get()
		if !ok {
			return 0, 0, rpcerr.ResourceNotFound(errUnknownBlock)
		}
		height := block.Height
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
		return 0, 0, rpcerr.InvalidParams(errLogRangeInverted)
	}
	return fromBlock, toBlock, checkIndexed(fromBlock, toBlock, earliest, latest)
}

// indexedRange returns the inclusive height range the receipt store can
// answer for: from its retention floor to the lower of the committed head and
// the last block whose receipts it has indexed.
func indexedRange(ctx context.Context, backend Backend) (abevm.EvmHeight, abevm.EvmHeight) {
	latest := committedHead(ctx, backend)
	if stored, ok := backend.LatestReceiptVersion().Get(); ok {
		latest = min(latest, stored)
	}
	return earliestRetainedHeight(backend), latest
}

// checkIndexed reports whether [fromBlock, toBlock] lies within [earliest, latest]: a resource
// unavailable error for a pruned fromBlock, and an invalid params error for a toBlock above latest.
func checkIndexed(fromBlock, toBlock, earliest, latest abevm.EvmHeight) error {
	if fromBlock < earliest {
		return prunedError(errLogRangePruned, fromBlock, earliest)
	}
	if toBlock > latest {
		return rpcerr.InvalidParams(fmt.Errorf("%w: block %d; latest indexed block is %d", errLogRangeNotIndexed, toBlock, latest))
	}
	return nil
}

// prunedError returns a resource unavailable error reporting block, below earliest, as pruned, with
// sentinel naming what was pruned.
func prunedError(sentinel error, block, earliest abevm.EvmHeight) error {
	return rpcerr.ResourceUnavailable(fmt.Errorf("%w: block %d; earliest available block is %d", sentinel, block, earliest))
}

// resolveLogBound maps a filter bound to a height: an omitted bound or a head tag is latest,
// earliest and 0x0 are the retention floor, and a height passes through.
func resolveLogBound(bound *big.Int, earliest, latest abevm.EvmHeight) (abevm.EvmHeight, error) {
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
	return abevm.EvmHeight(bound.Uint64()), nil
}

// normalizeLogs fills the BlockHash the store left zero, from the finalized block, and orders logs by block and
// index. A log that already names its block keeps it, as an archived log does.
func (api *filterAPI) normalizeLogs(ctx context.Context, logs []*ethtypes.Log) error {
	blockHashes := make(map[abevm.EvmHeight]common.Hash)
	for _, lg := range logs {
		if err := ctx.Err(); err != nil {
			return err
		}
		if lg.BlockHash != (common.Hash{}) {
			continue
		}
		height := abevm.EvmHeight(lg.BlockNumber)
		blockHash, ok := blockHashes[height]
		if !ok {
			var err error
			if blockHash, err = api.blockHash(ctx, height); err != nil {
				return err
			}
			blockHashes[height] = blockHash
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

func (api *filterAPI) blockHash(ctx context.Context, blockNumber abevm.EvmHeight) (common.Hash, error) {
	if blockNumber > math.MaxInt64 {
		return common.Hash{}, fmt.Errorf("log block number %d exceeds int64", blockNumber)
	}
	height := utils.Some(blockNumber)
	if err := validateBlockLookupHeight(height); err != nil {
		return common.Hash{}, fmt.Errorf("read log block %d: %w", blockNumber, err)
	}
	found, err := api.backend.HeaderByNumber(ctx, height)
	if err != nil {
		return common.Hash{}, fmt.Errorf("read log block %d: %w", blockNumber, translateBlockError(err, height))
	}
	header, ok := found.Get()
	if !ok {
		return common.Hash{}, fmt.Errorf("read log block %d: %w", blockNumber, errBlockAboveHead)
	}
	return header.Hash(), nil
}
