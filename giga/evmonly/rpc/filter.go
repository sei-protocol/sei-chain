package rpc

import (
	"context"
	"errors"
	"fmt"
	"math"
	"math/big"
	"sort"

	abevm "github.com/sei-protocol/sei-chain/sei-tendermint/autobahn/evm"

	"github.com/ethereum/go-ethereum/common"
	ethtypes "github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/eth/filters"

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
		return nil, &invalidParamsError{error: errLogRangeTooWide}
	}
	return api.rangeLogs(ctx, crit, fromBlock, toBlock)
}

// rangeLogs returns the logs crit's addresses and topics match in the indexed blocks fromBlock
// through toBlock, within the per-query log caps.
func (api *filterAPI) rangeLogs(ctx context.Context, crit filters.FilterCriteria, fromBlock, toBlock abevm.EvmHeight) ([]*ethtypes.Log, error) {
	budget := logfilter.NewLogBudget(maxLogsPerQuery, logfilter.DefaultMaxLogBytes)
	logs, err := api.store.FilterLogs(logfilter.WithStrictTopicCount(ctx), fromBlock, toBlock, crit, budget)
	if err != nil {
		return nil, fmt.Errorf("filter logs: %w", err)
	}
	// The store clamps to the retention floor it sees at read time. A floor
	// that rose since resolveLogRange means the answer covers less than asked.
	if floor := api.store.EarliestVersion(); floor > 0 && fromBlock < floor { //nolint:gosec // floor is positive
		return nil, fmt.Errorf("%w: block %d; earliest available block is %d", errLogRangePruned, fromBlock, floor)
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
func (api *filterAPI) resolveLogRange(ctx context.Context, crit filters.FilterCriteria) (abevm.EvmHeight, abevm.EvmHeight, error) {
	if crit.BlockHash != nil {
		found, err := api.backend.BlockByHash(ctx, *crit.BlockHash)
		if err != nil {
			return 0, 0, translateBlockError(err, utils.None[abevm.EvmHeight]())
		}
		block, ok := found.Get()
		if !ok {
			return 0, 0, errUnknownBlock
		}
		height := block.Height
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
		return 0, 0, &invalidParamsError{error: errLogRangeInverted}
	}
	return fromBlock, toBlock, checkIndexed(fromBlock, toBlock, earliest, latest)
}

// indexedRange returns the inclusive height range the receipt store can
// answer for: from its retention floor to the lower of the committed head and
// the last block whose receipts it has indexed.
func indexedRange(ctx context.Context, backend Backend, store receiptdb.GigaReceiptStore) (abevm.EvmHeight, abevm.EvmHeight) {
	latest := min(committedHead(ctx, backend), store.LatestVersion())
	earliest := earliestRetainedHeight(backend, store)
	return earliest, latest
}

// checkIndexed reports whether [fromBlock, toBlock] lies within
// [earliest, latest], naming the offending bound otherwise.
func checkIndexed(fromBlock, toBlock, earliest, latest abevm.EvmHeight) error {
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
			if blockHash, err = api.blockHash(ctx, abevm.EvmHeight(lg.BlockNumber)); err != nil {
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

func (api *filterAPI) blockHash(ctx context.Context, blockNumber abevm.EvmHeight) (common.Hash, error) {
	if blockNumber > math.MaxInt64 {
		return common.Hash{}, fmt.Errorf("log block number %d exceeds int64", blockNumber)
	}
	height := blockNumber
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
	stored, err := api.store.GetReceipt(ctx, txHash)
	if err != nil {
		return 0, fmt.Errorf("read log receipt %s: %w", txHash, err)
	}
	if stored == nil || len(stored.Logs) == 0 || stored.Logs[0] == nil {
		return 0, fmt.Errorf("receipt %s has no logs", txHash)
	}
	return uint(stored.Logs[0].Index), nil
}
