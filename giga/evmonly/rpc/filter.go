package rpc

import (
	"context"
	"errors"
	"fmt"
	"math"
	"math/big"
	"sort"

	"github.com/ethereum/go-ethereum/common"
	ethtypes "github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/eth/filters"

	"github.com/sei-protocol/sei-chain/giga/evmonly/rpc/rpcerr"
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

type filterAPI struct {
	backend Backend
	store   receiptdb.GigaReceiptStore
	filters *filterRegistry
	// maxBlockFilterHashes caps the unpolled blocks a block filter may fall behind by; zero
	// disables the cap.
	maxBlockFilterHashes uint64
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
func (api *filterAPI) rangeLogs(ctx context.Context, crit filters.FilterCriteria, fromBlock, toBlock uint64) ([]*ethtypes.Log, error) {
	budget := logfilter.NewLogBudget(maxLogsPerQuery, logfilter.DefaultMaxLogBytes)
	logs, err := api.store.FilterLogs(receiptContext(logfilter.WithStrictTopicCount(ctx)), fromBlock, toBlock, crit, budget)
	if err != nil {
		err = fmt.Errorf("filter logs: %w", err)
		if exceedsLogCaps(err) {
			return nil, rpcerr.LimitExceeded(err)
		}
		return nil, err
	}
	// The store clamps to the retention floor it sees at read time. A floor
	// that rose since resolveLogRange means the answer covers less than asked.
	if floor := api.store.EarliestVersion(); floor > 0 && fromBlock < uint64(floor) { //nolint:gosec // floor is positive
		return nil, prunedError(errLogRangePruned, fromBlock, uint64(floor)) //nolint:gosec // floor is positive
	}
	if err := api.normalizeLogs(ctx, logs); err != nil {
		return nil, err
	}
	if logs == nil {
		logs = []*ethtypes.Log{}
	}
	return logs, nil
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
			return 0, 0, rpcerr.ResourceNotFound(errUnknownBlock)
		}
		height := uint64(block.Height)
		earliest, latest := indexedRange(ctx, api.backend, api.store)
		return height, height, checkIndexed(height, height, earliest, latest)
	}

	earliest, latest := indexedRange(ctx, api.backend, api.store)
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
func indexedRange(ctx context.Context, backend Backend, store receiptdb.GigaReceiptStore) (uint64, uint64) {
	latest := committedHead(ctx, backend)
	if stored := store.LatestVersion(); stored >= 0 {
		latest = min(latest, stored)
	}
	earliest := uint64(earliestRetainedHeight(backend, store)) //nolint:gosec // never below the first block
	return earliest, utils.Clamp[uint64](latest)
}

// checkIndexed reports whether [fromBlock, toBlock] lies within [earliest, latest]: a resource
// unavailable error for a pruned fromBlock, and an invalid params error for a toBlock above latest.
func checkIndexed(fromBlock, toBlock, earliest, latest uint64) error {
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
func prunedError(sentinel error, block, earliest uint64) error {
	return rpcerr.ResourceUnavailable(fmt.Errorf("%w: block %d; earliest available block is %d", sentinel, block, earliest))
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

// normalizeLogs completes the fields the receipt store cannot fill: BlockHash
// from the finalized block, and Index rebased to the block-wide position that
// eth_getTransactionReceipt reports for the same log.
func (api *filterAPI) normalizeLogs(ctx context.Context, logs []*ethtypes.Log) error {
	blockHashes := make(map[uint64]common.Hash)
	firstLogIndexes := make(map[common.Hash]uint)
	for _, lg := range logs {
		if err := ctx.Err(); err != nil {
			return err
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

		firstLogIndex, ok := firstLogIndexes[lg.TxHash]
		if !ok {
			var err error
			if firstLogIndex, err = api.firstLogIndex(ctx, lg.TxHash); err != nil {
				return err
			}
			firstLogIndexes[lg.TxHash] = firstLogIndex
		}
		if lg.Index < firstLogIndex {
			return fmt.Errorf("log index %d of transaction %s precedes its first log index %d", lg.Index, lg.TxHash, firstLogIndex)
		}
		lg.Index -= firstLogIndex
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

// firstLogIndex returns the block-wide index of txHash's first log. Stored
// receipts carry block-wide log indexes, and the receipt store adds the same
// offset again when it materializes range-query logs, so this is the amount to
// subtract from each returned log's Index.
func (api *filterAPI) firstLogIndex(ctx context.Context, txHash common.Hash) (uint, error) {
	stored, err := api.store.GetReceipt(receiptContext(ctx), txHash)
	if err != nil {
		return 0, fmt.Errorf("read log receipt %s: %w", txHash, err)
	}
	if stored == nil || len(stored.Logs) == 0 || stored.Logs[0] == nil {
		return 0, fmt.Errorf("receipt %s has no logs", txHash)
	}
	return uint(stored.Logs[0].Index), nil
}
