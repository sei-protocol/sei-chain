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
	errLogRangeTooWide  = fmt.Errorf("eth_getLogs block range exceeds %d blocks", maxBlocksForLogs)
	errLogRangeInverted = errors.New("eth_getLogs fromBlock is after toBlock")
	// errUnknownBlock is go-ethereum's error for a blockHash filter naming a block it does not have.
	errUnknownBlock = errors.New("unknown block")
)

type filterAPI struct {
	backend Backend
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
	budget := logfilter.NewLogBudget(maxLogsPerQuery, logfilter.DefaultMaxLogBytes, logfilter.DefaultMaxScannedBytes)
	logs, err := api.backend.FilterLogs(logfilter.WithStrictTopicCount(ctx), fromBlock, toBlock, crit, budget)
	if err != nil {
		return nil, logsReadError(err)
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
			return 0, 0, TranslateBlockError(err, utils.None[int64]())
		}
		block, ok := found.Get()
		if !ok {
			return 0, 0, rpcerr.ResourceNotFound(errUnknownBlock)
		}
		height := uint64(block.Height)
		earliest, latest, err := indexedRange(ctx, api.backend)
		if err != nil {
			return 0, 0, err
		}
		return height, height, checkIndexed(height, height, earliest, latest)
	}

	earliest, latest, err := indexedRange(ctx, api.backend)
	if err != nil {
		return 0, 0, err
	}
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

// indexedRange returns the inclusive height range whose receipts and logs are held: from the earliest
// held block to the lower of the committed head and the last block whose receipts are indexed. It
// fails when the head the request carrying ctx pins cannot be served to it.
func indexedRange(ctx context.Context, backend Backend) (uint64, uint64, error) {
	latest, err := committedHead(ctx, backend)
	if err != nil {
		return 0, 0, err
	}
	latest = min(latest, utils.Clamp[int64](backend.LatestReceiptVersion()))
	earliest := uint64(earliestHeight(ctx, backend)) //nolint:gosec // never below the first block
	return earliest, utils.Clamp[uint64](latest), nil
}

// checkIndexed reports whether [fromBlock, toBlock] lies within [earliest, latest]: a resource
// unavailable error for a pruned fromBlock, and an invalid params error for a toBlock above latest.
func checkIndexed(fromBlock, toBlock, earliest, latest uint64) error {
	if fromBlock < earliest {
		return prunedError(receiptdb.ErrLogRangePruned, fromBlock, earliest)
	}
	if toBlock > latest {
		return rpcerr.InvalidParams(fmt.Errorf("%w: block %d; latest indexed block is %d", receiptdb.ErrLogRangeNotIndexed, toBlock, latest))
	}
	return nil
}

// logsReadError returns err, from reading a range's logs, as the RPC reports it: a limit exceeded
// error for a read over the log caps, and a resource unavailable error for a range the node and
// the archive no longer hold whole.
func logsReadError(err error) error {
	switch {
	case exceedsLogCaps(err):
		return rpcerr.LimitExceeded(err)
	case errors.Is(err, receiptdb.ErrLogRangePruned), errors.Is(err, receiptdb.ErrLogRangeNotIndexed):
		return rpcerr.ResourceUnavailable(err)
	}
	return err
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

// normalizeLogs fills in the BlockHash of each log that has none, from its finalized block, and orders logs by
// block and index.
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
