package rpc

import (
	"context"
	"errors"
	"fmt"
	"math/big"

	"github.com/ethereum/go-ethereum/common"
	ethtypes "github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/eth/filters"
	ethrpc "github.com/ethereum/go-ethereum/rpc"

	"github.com/sei-protocol/sei-chain/giga/evmonly/rpc/rpcerr"
	receiptdb "github.com/sei-protocol/sei-chain/sei-db/receipt_db"
	"github.com/sei-protocol/sei-chain/sei-db/receipt_db/logfilter"
	"github.com/sei-protocol/sei-chain/sei-tendermint/libs/utils"
)

// NewFilter installs a log filter for crit and returns its ID. Its polls start at a fromBlock
// height, at the earliest indexed block for an earliest fromBlock, and otherwise at the block
// after the latest indexed one.
func (api *filterAPI) NewFilter(ctx context.Context, crit filters.FilterCriteria) (ethrpc.ID, error) {
	crit, cursor, err := api.pollStart(ctx, crit)
	if err != nil {
		return "", err
	}
	return api.filters.add(&pollFilter{crit: &crit, cursor: cursor})
}

// NewBlockFilter installs a filter whose polls return the hashes of the blocks committed since
// the previous poll, and returns its ID.
func (api *filterAPI) NewBlockFilter(ctx context.Context) (ethrpc.ID, error) {
	head, err := committedHead(ctx, api.backend)
	if err != nil {
		return "", err
	}
	return api.filters.add(&pollFilter{cursor: utils.Clamp[uint64](head) + 1})
}

// NewPendingTransactionFilter returns the regular RPC's not-supported error.
func (api *filterAPI) NewPendingTransactionFilter(context.Context, *bool) (ethrpc.ID, error) {
	return "", rpcerr.MethodNotSupported(errors.New("eth_newPendingTransactionFilter is not supported on Sei EVM RPC"))
}

// GetFilterChanges returns what filter id matched since its previous poll: block hashes for a
// block filter, logs for a log filter. A block filter that fell more than maxBlockFilterHashes
// blocks behind is removed instead.
func (api *filterAPI) GetFilterChanges(ctx context.Context, id ethrpc.ID) (any, error) {
	f, err := api.filters.get(id)
	if err != nil {
		return nil, err
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.crit == nil {
		hashes, next, err := api.pollBlockHashes(ctx, f.cursor)
		if errors.Is(err, errFilterNotFound) {
			api.filters.remove(id)
		}
		f.cursor = next
		return hashes, err
	}
	logs, next, err := api.pollLogs(ctx, *f.crit, f.cursor)
	f.cursor = next
	return logs, err
}

// GetFilterLogs returns every log log filter id matches, resolving its tags as eth_getLogs does,
// without moving the filter's poll cursor.
func (api *filterAPI) GetFilterLogs(ctx context.Context, id ethrpc.ID) ([]*ethtypes.Log, error) {
	f, err := api.filters.get(id)
	if err != nil {
		return nil, err
	}
	if f.crit == nil {
		return nil, rpcerr.ResourceNotFound(errFilterNotFound)
	}
	return api.GetLogs(ctx, *f.crit)
}

// UninstallFilter removes filter id, reporting whether it was installed.
func (api *filterAPI) UninstallFilter(_ context.Context, id ethrpc.ID) bool {
	return api.filters.remove(id)
}

// pollStart returns crit as a log filter polls it, and the first block it polls. Each bound of the
// returned criteria is nil to follow the head or a height: an earliest fromBlock is 0 and an
// earliest toBlock is the earliest indexed block. The first block is 0 for a blockHash filter or
// an earliest fromBlock, a fromBlock height as given, and otherwise the block after the latest
// indexed one. It rejects a fromBlock height below the earliest indexed block, and a toBlock
// below the first block.
func (api *filterAPI) pollStart(ctx context.Context, crit filters.FilterCriteria) (filters.FilterCriteria, uint64, error) {
	fromKind, err := classifyFilterBound(crit.FromBlock)
	if err != nil {
		return crit, 0, err
	}
	toKind, err := classifyFilterBound(crit.ToBlock)
	if err != nil {
		return crit, 0, err
	}
	if crit.BlockHash != nil {
		return crit, 0, nil
	}
	earliest, latest, err := indexedRange(ctx, api.backend)
	if err != nil {
		return crit, 0, err
	}
	start := latest + 1
	switch fromKind {
	case headBlock:
		crit.FromBlock = nil
	case earliestBlock:
		crit.FromBlock = new(big.Int)
		start = 0
	case heightBlock:
		start = crit.FromBlock.Uint64()
		if start < earliest {
			return crit, 0, prunedError(receiptdb.ErrLogRangePruned, start, earliest)
		}
	}
	switch toKind {
	case headBlock:
		crit.ToBlock = nil
		return crit, start, nil
	case earliestBlock:
		// Resolved once at install, so later pruning cannot move the filter's last block.
		crit.ToBlock = new(big.Int).SetUint64(earliest)
	}
	if to := crit.ToBlock.Uint64(); to < start {
		return crit, 0, rpcerr.InvalidParams(fmt.Errorf("toBlock %d is before the filter's start block %d", to, start))
	}
	return crit, start, nil
}

// pollLogs returns the logs crit matches from cursor on, and the cursor the next poll starts
// from, also when it returns an error. A poll scans from cursor to the latest indexed block, or to
// a toBlock below it, and fewer blocks when that range exceeds the block or log caps. A
// cursor of 0 scans from the earliest indexed block. A cursor above 0 below that block fails the
// poll naming the pruned blocks, and the returned cursor is the earliest block. A block whose
// logs alone exceed the log caps fails the poll that reaches it, and the returned cursor is past
// it. A blockHash filter's block is returned by the poll at cursor 0.
func (api *filterAPI) pollLogs(ctx context.Context, crit filters.FilterCriteria, cursor uint64) ([]*ethtypes.Log, uint64, error) {
	if logsExhausted(crit, cursor) {
		return []*ethtypes.Log{}, cursor, nil
	}
	if crit.BlockHash != nil {
		logs, err := api.GetLogs(ctx, crit)
		if exceedsLogCaps(err) {
			return nil, cursor + 1, err
		}
		if err != nil {
			return nil, cursor, err
		}
		return logs, cursor + 1, nil
	}
	initial := cursor
	earliest, latest, err := indexedRange(ctx, api.backend)
	if err != nil {
		return nil, cursor, err
	}
	if cursor < earliest {
		// Pruned blocks cannot be served on a later poll either, so the filter moves on. A filter
		// from block 0 asked for whatever the node has, so only one that lost blocks is told.
		if cursor > 0 {
			return nil, earliest, prunedLogsError(crit, cursor, earliest)
		}
		cursor = earliest
	}
	from, to, ok := pollWindow(crit.ToBlock, cursor, latest)
	if !ok {
		return []*ethtypes.Log{}, cursor, nil
	}
	logs, end, err := api.logsWithBackoff(ctx, crit, from, to)
	var oversized *oversizedBlockError
	if errors.As(err, &oversized) {
		return nil, oversized.height + 1, rpcerr.LimitExceeded(err)
	}
	if err != nil {
		return nil, initial, err
	}
	return logs, end + 1, nil
}

// pollBlockHashes returns the hashes of the stored blocks from cursor to the latest committed
// one, and the cursor the next poll starts from. It returns errFilterNotFound when that is more
// than maxBlockFilterHashes blocks. A failed lookup returns cursor, so the next poll returns the
// same blocks.
func (api *filterAPI) pollBlockHashes(ctx context.Context, cursor uint64) ([]common.Hash, uint64, error) {
	head, err := committedHead(ctx, api.backend)
	if err != nil {
		return nil, cursor, err
	}
	latest := utils.Clamp[uint64](head)
	if cursor > latest {
		return []common.Hash{}, cursor, nil
	}
	if api.maxBlockFilterHashes > 0 && latest-cursor+1 > api.maxBlockFilterHashes {
		return nil, cursor, rpcerr.ResourceNotFound(fmt.Errorf("%w: it was not polled for more than %d blocks", errFilterNotFound, api.maxBlockFilterHashes))
	}
	hashes := make([]common.Hash, 0, latest-cursor+1)
	for height := cursor; height <= latest; height++ {
		hash, err := api.blockHash(ctx, height)
		if errors.Is(err, errBlockAboveHead) {
			return hashes, height, nil
		}
		if err != nil {
			return nil, cursor, err
		}
		hashes = append(hashes, hash)
	}
	return hashes, latest + 1, nil
}

// logsWithBackoff returns the logs crit matches in the blocks from through to, and the last block
// they cover. When those logs exceed the log caps it halves the range until they fit, and fails
// with an oversizedBlockError when block from alone exceeds them.
func (api *filterAPI) logsWithBackoff(ctx context.Context, crit filters.FilterCriteria, from, to uint64) ([]*ethtypes.Log, uint64, error) {
	for {
		logs, err := api.rangeLogs(ctx, crit, from, to)
		if err == nil {
			return logs, to, nil
		}
		if !exceedsLogCaps(err) {
			return nil, 0, err
		}
		if from == to {
			return nil, 0, &oversizedBlockError{height: from, err: err}
		}
		to = from + (to-from)/2
	}
}

// pollWindow returns the blocks a log filter's poll scans: from cursor to latest, or to a toBlock
// below it, and at most maxBlocksForLogs blocks. ok is false when the range is empty.
func pollWindow(toBlock *big.Int, cursor, latest uint64) (from, to uint64, ok bool) {
	to = latest
	if toBlock != nil {
		to = min(to, toBlock.Uint64())
	}
	if cursor > to {
		return 0, 0, false
	}
	if to-cursor >= maxBlocksForLogs {
		to = cursor + maxBlocksForLogs - 1
	}
	return cursor, to, true
}

// logsExhausted reports whether no poll from cursor on can match a log for crit: cursor is past
// its toBlock, or its blockHash block has been polled. A nil toBlock follows the head and is never
// passed.
func logsExhausted(crit filters.FilterCriteria, cursor uint64) bool {
	if crit.BlockHash != nil {
		return cursor > 0
	}
	return crit.ToBlock != nil && cursor > crit.ToBlock.Uint64()
}

// prunedLogsError reports the blocks from cursor up to earliest, or up to crit's toBlock when it
// is lower, whose logs were pruned before a filter polled them.
func prunedLogsError(crit filters.FilterCriteria, cursor, earliest uint64) error {
	last := earliest - 1
	if crit.ToBlock != nil {
		last = min(last, crit.ToBlock.Uint64())
	}
	return rpcerr.ResourceUnavailable(fmt.Errorf("%w: logs of blocks %d to %d were pruned before the filter read them", receiptdb.ErrLogRangePruned, cursor, last))
}

// exceedsLogCaps reports whether err is a query failing on the log count or byte caps.
func exceedsLogCaps(err error) bool {
	return errors.Is(err, logfilter.ErrTooManyLogs) ||
		errors.Is(err, logfilter.ErrTooManyLogBytes) ||
		errors.Is(err, logfilter.ErrTooManyScannedBytes)
}

// oversizedBlockError reports a block whose logs matching a filter alone exceed the log caps.
type oversizedBlockError struct {
	height uint64
	err    error
}

func (e *oversizedBlockError) Error() string {
	return fmt.Sprintf("logs of block %d skipped: %v", e.height, e.err)
}

func (e *oversizedBlockError) Unwrap() error { return e.err }
