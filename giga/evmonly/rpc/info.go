package rpc

import (
	"context"
	"errors"
	"fmt"
	"math/big"
	"sync"
	"time"

	"github.com/ethereum/go-ethereum/common/hexutil"
	gmath "github.com/ethereum/go-ethereum/common/math"
	ethrpc "github.com/ethereum/go-ethereum/rpc"

	"github.com/sei-protocol/sei-chain/giga/evmonly"
	"github.com/sei-protocol/sei-chain/giga/evmonly/rpc/rpcerr"
	receiptdb "github.com/sei-protocol/sei-chain/sei-db/receipt_db"
	receiptmetrics "github.com/sei-protocol/sei-chain/sei-db/receipt_db/metrics"
	receipttypes "github.com/sei-protocol/sei-chain/sei-db/receipt_db/types"
	abevm "github.com/sei-protocol/sei-chain/sei-tendermint/autobahn/evm"
	"github.com/sei-protocol/sei-chain/sei-tendermint/libs/utils"
)

// maxFeeHistoryBlockCount caps a single eth_feeHistory request, matching
// go-ethereum's own default block-count cap.
const maxFeeHistoryBlockCount = 1024

// staleHeadViewTimeouts is how many view timeouts old the servable head may be while Syncing reports
// the node as synced.
const staleHeadViewTimeouts = 2

// gasPriceSuggestionNumerator and gasPriceSuggestionDenominator scale the admission floor up for
// eth_gasPrice's suggestion.
const (
	gasPriceSuggestionNumerator   = 110
	gasPriceSuggestionDenominator = 100
)

type infoAPI struct {
	backend Backend
	// startingBlock is the indexed head when the server started.
	startingBlock int64
	// headSeen records when Syncing first saw the node's live servable head.
	headSeen headSighting
}

// headSighting is the highest servable head Syncing has seen, and when it first saw it on this
// node's monotonic clock. The zero value has seen no head.
type headSighting struct {
	mu     sync.Mutex
	head   int64
	seenAt time.Time
}

// idle returns how long Syncing has seen the servable head at head or above, as of now: zero on the
// first call and whenever head is higher than any head seen before.
func (s *headSighting) idle(head int64, now time.Time) time.Duration {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.seenAt.IsZero() || head > s.head {
		s.head, s.seenAt = head, now
	}
	return now.Sub(s.seenAt)
}

// syncProgress is the eth_syncing result of a node that is not caught up.
type syncProgress struct {
	StartingBlock hexutil.Uint64 `json:"startingBlock"`
	CurrentBlock  hexutil.Uint64 `json:"currentBlock"`
	HighestBlock  hexutil.Uint64 `json:"highestBlock"`
}

// BlockNumber returns the latest height available for EVM block queries.
func (api *infoAPI) BlockNumber(ctx context.Context) hexutil.Uint64 {
	return utils.Clamp[hexutil.Uint64](committedHead(ctx, api.backend))
}

// ChainId returns the EVM chain ID this Autobahn shard is configured for.
//
//nolint:revive // matches the go-ethereum RPC method name eth_chainId.
func (api *infoAPI) ChainId(_ context.Context) *hexutil.Big {
	return (*hexutil.Big)(new(big.Int).SetUint64(api.backend.EvmChainID()))
}

// Syncing returns false while the servable head is at most staleHeadViewTimeouts view timeouts
// stale, and the node's sync progress once it is staler or when the node serves no head block. A
// local clock running that far ahead of the chain's block timestamps makes the node report progress.
func (api *infoAPI) Syncing(ctx context.Context) (any, error) {
	current := committedHead(ctx, api.backend)
	staleness, err := api.headStaleness(ctx, current)
	if err != nil {
		return nil, err
	}
	params := api.backend.EpochParams()
	// A failed leader delays the next block by a view timeout even on a node that receives every
	// block, and the node only learns of a block it is cut off from by its head growing stale.
	if stale, ok := staleness.Get(); ok && stale <= staleHeadViewTimeouts*params.ViewTimeout() {
		return false, nil
	}
	highest := estimatedChainHead(current, staleness, params.RoadInterval(), api.backend.HighestFinalizedBlock())
	return &syncProgress{
		StartingBlock: utils.Clamp[hexutil.Uint64](api.startingBlock),
		CurrentBlock:  utils.Clamp[hexutil.Uint64](current),
		HighestBlock:  utils.Clamp[hexutil.Uint64](highest),
	}, nil
}

// headStaleness returns the longer of the age of the block at head and how long Syncing has seen
// the node's live servable head unchanged, or None when the node serves no block at head.
func (api *infoAPI) headStaleness(ctx context.Context, head int64) (utils.Option[time.Duration], error) {
	age, err := headBlockAge(ctx, api.backend, head)
	if err != nil {
		return utils.None[time.Duration](), err
	}
	// The head block's timestamp is its leader's clock, which consensus bounds only by the
	// previous block's, so a chain can run ahead of this node's clock; idleness on the monotonic
	// clock still grows on a node that stops receiving blocks. It is sampled from the live head
	// rather than head, which a request may have pinned before the node served newer blocks.
	idle := api.headSeen.idle(api.backend.EvmBlockNumber().Load(), time.Now())
	return age.Map(func(age time.Duration) time.Duration { return max(age, idle) }), nil
}

// headBlockAge returns how long ago the block at head was produced by its timestamp, against this
// node's clock, or None when the node serves no block at head.
func headBlockAge(ctx context.Context, backend Backend, head int64) (utils.Option[time.Duration], error) {
	found, err := backend.BlockByNumber(ctx, utils.Some(head))
	if errors.Is(err, abevm.ErrPruned) {
		// Before the node indexes its first block its head is 0, which no block has.
		return utils.None[time.Duration](), nil
	}
	if err != nil {
		return utils.None[time.Duration](), fmt.Errorf("read head block %d: %w", head, err)
	}
	return found.Map(func(block *abevm.EvmBlock) time.Duration { return time.Since(block.Time) }), nil
}

// estimatedChainHead returns the highest block the chain has reached as far as this node can tell:
// the block it reaches from head at one block per roadInterval over staleness, and never below the
// block after head or the highest block the node holds finality for.
func estimatedChainHead(head int64, staleness utils.Option[time.Duration], roadInterval time.Duration, highestFinalized int64) int64 {
	highest := max(head+1, highestFinalized)
	if stale, ok := staleness.Get(); ok {
		highest = max(highest, head+int64(stale/roadInterval))
	}
	return highest
}

// BlobBaseFee implements eth_blobBaseFee, matching v2: Sei supports no blobs.
func (*infoAPI) BlobBaseFee(context.Context) (*hexutil.Big, error) {
	return nil, rpcerr.MethodNotSupported(errors.New("blobs not supported on this chain"))
}

// gasPriceCongestionThresholdPercent is the gasUsedRatio above which GasPrice escalates to the
// congested-chain reward, matching v2's eth_gasPrice.
const gasPriceCongestionThresholdPercent = 80

// gasPriceCongestionPercentile is the reward percentile GasPrice escalates to once the chain is
// congested, matching v2's eth_gasPrice (evmrpc.InfoAPI.gasPriceHelper).
const gasPriceCongestionPercentile = 50

const defaultPriorityFeePerGas = 1_000_000_000

// GasPrice returns a suggested gas price, matching v2's eth_gasPrice: a margin over the
// admission floor, or the next block's base fee plus the latest congested block's median priority
// fee when that's higher and available.
func (api *infoAPI) GasPrice(ctx context.Context) (*hexutil.Big, error) {
	margin := suggestedGasPrice(api.backend.EvmMinGasPrice())
	if reward, ok := api.congestionReward(ctx); ok {
		if price := reward.Add(reward, api.backend.EvmNextBaseFee()); price.Cmp(margin) >= 0 {
			return (*hexutil.Big)(price), nil
		}
	}
	return (*hexutil.Big)(margin), nil
}

// congestionReward returns the latest block's median priority fee, once its gasUsedRatio exceeds
// gasPriceCongestionThresholdPercent.
func (api *infoAPI) congestionReward(ctx context.Context) (*big.Int, bool) {
	current := api.backend.LatestReceiptVersion()
	if current <= 0 {
		return nil, false
	}
	gasLimit := api.backend.EvmGasLimit()
	if gasLimit == 0 {
		return nil, false
	}
	stats, err := api.backend.GetBlockStats(ctx, uint64(current)) //nolint:gosec // G115: current is positive here.
	if err != nil {
		return nil, false
	}
	if stats.TotalGasUsed <= gasLimit*gasPriceCongestionThresholdPercent/100 {
		return nil, false
	}
	reward, ok := stats.RewardAt(gasPriceCongestionPercentile)
	if !ok {
		return nil, false
	}
	return new(big.Int).SetUint64(reward), true
}

// MaxPriorityFeePerGas returns the suggested priority fee for the latest block.
func (api *infoAPI) MaxPriorityFeePerGas(ctx context.Context) (*hexutil.Big, error) {
	current := api.backend.LatestReceiptVersion()
	if current <= 0 {
		return (*hexutil.Big)(big.NewInt(defaultPriorityFeePerGas)), nil
	}
	gasLimit := api.backend.EvmGasLimit()
	if gasLimit == 0 {
		return (*hexutil.Big)(big.NewInt(defaultPriorityFeePerGas)), nil
	}
	stats, err := api.blockStatsForHeight(ctx, current, []float64{gasPriceCongestionPercentile})
	if err != nil {
		return nil, fmt.Errorf("read block stats for priority fee: %w", err)
	}
	if stats.TotalGasUsed <= gasLimit*gasPriceCongestionThresholdPercent/100 {
		return (*hexutil.Big)(big.NewInt(defaultPriorityFeePerGas)), nil
	}
	reward, _ := stats.RewardAt(gasPriceCongestionPercentile)
	return (*hexutil.Big)(new(big.Int).SetUint64(reward)), nil
}

// suggestedGasPrice scales floor up by the gas-price suggestion margin,
// returning a new *big.Int the caller owns.
func suggestedGasPrice(floor *big.Int) *big.Int {
	price := new(big.Int).Mul(floor, big.NewInt(gasPriceSuggestionNumerator))
	return price.Div(price, big.NewInt(gasPriceSuggestionDenominator))
}

// FeeHistoryResult is the eth_feeHistory response, matching go-ethereum's
// wire shape.
type FeeHistoryResult struct {
	OldestBlock  *hexutil.Big     `json:"oldestBlock"`
	Reward       [][]*hexutil.Big `json:"reward,omitempty"`
	BaseFee      []*hexutil.Big   `json:"baseFeePerGas,omitempty"`
	GasUsedRatio []float64        `json:"gasUsedRatio"`
}

// emptyFeeHistoryResult is the "no retrievable blocks" response: oldestBlock 0 and an empty
// gasUsedRatio.
func emptyFeeHistoryResult() *FeeHistoryResult {
	return &FeeHistoryResult{OldestBlock: (*hexutil.Big)(new(big.Int)), GasUsedRatio: []float64{}}
}

// FeeHistory returns gas-used ratios, base fees, and reward percentiles for the blockCount blocks
// ending at lastBlock, and the base fee of the block after them; see rewardRow for reward.
func (api *infoAPI) FeeHistory(ctx context.Context, blockCount gmath.HexOrDecimal64, lastBlock ethrpc.BlockNumber, rewardPercentiles []float64) (*FeeHistoryResult, error) {
	if blockCount < 1 {
		return emptyFeeHistoryResult(), nil
	}
	if blockCount > maxFeeHistoryBlockCount {
		blockCount = maxFeeHistoryBlockCount
	}
	if err := validateRewardPercentiles(rewardPercentiles); err != nil {
		return nil, err
	}

	end, err := api.resolveEndHeight(ctx, lastBlock)
	if err != nil {
		return nil, err
	}

	// gasLimit is applied to every block in the range, not looked up per height.
	gasLimit := api.backend.EvmGasLimit()

	return api.walkFeeHistoryRange(ctx, end, int64(blockCount), gasLimit, rewardPercentiles)
}

// resolveEndHeight turns lastBlock's tag or explicit height into a concrete, committed height.
func (api *infoAPI) resolveEndHeight(ctx context.Context, lastBlock ethrpc.BlockNumber) (int64, error) {
	current := api.backend.LatestReceiptVersion()
	if head, ok := pinnedHead(ctx).Get(); ok {
		current = min(current, head)
	}
	kind, err := classifyBlockNumber(lastBlock)
	if err != nil {
		return 0, err
	}
	switch kind {
	case headBlock:
		if current <= 0 {
			return 0, rpcerr.ResourceUnavailable(errors.New("no committed block available for fee history"))
		}
		return current, nil
	case earliestBlock:
		return earliestRetainedHeight(api.backend), nil
	}
	if int64(lastBlock) > current {
		return 0, rpcerr.InvalidParams(fmt.Errorf("requested last block %d is not yet available; latest is %d", lastBlock, current))
	}
	return int64(lastBlock), nil
}

// walkFeeHistoryRange collects gasUsedRatio, baseFee, and reward entries for the blockCount
// blocks ending at end, oldest first, skipping heights before the chain's first block or pruned
// below the retention floor.
func (api *infoAPI) walkFeeHistoryRange(ctx context.Context, end, blockCount int64, gasLimit uint64, rewardPercentiles []float64) (*FeeHistoryResult, error) {
	result := &FeeHistoryResult{GasUsedRatio: []float64{}}
	// lastGoodResult is the most recent contiguous run completed before a hole, returned if
	// nothing follows the hole.
	var lastGoodResult *FeeHistoryResult
	start := end - blockCount + 1
	first := earliestRetainedHeight(api.backend)
	for height := start; height <= end; height++ {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if height < first {
			continue
		}
		stats, err := api.blockStatsForHeight(ctx, height, rewardPercentiles)
		if err != nil {
			if errors.Is(err, receiptdb.ErrNotFound) {
				if result.OldestBlock != nil {
					// A hole after rows are emitted restarts the accumulation, keeping the
					// result a contiguous run.
					lastGoodResult = result
					result = &FeeHistoryResult{GasUsedRatio: []float64{}}
				}
				continue
			}
			return nil, fmt.Errorf("read block stats for block %d: %w", height, err)
		}
		if result.OldestBlock == nil {
			result.OldestBlock = (*hexutil.Big)(big.NewInt(height))
		}
		result.GasUsedRatio = append(result.GasUsedRatio, gasUsedRatio(stats.TotalGasUsed, gasLimit))
		baseFee := stats.BaseFee
		if baseFee == nil {
			baseFee = unrecordedBaseFee(api.backend, height)
		}
		result.BaseFee = append(result.BaseFee, (*hexutil.Big)(baseFee))
		if len(rewardPercentiles) > 0 {
			result.Reward = append(result.Reward, rewardRow(stats, rewardPercentiles))
		}
	}
	if result.OldestBlock == nil {
		// Nothing followed the last hole either: fall back to the contiguous run before it.
		if lastGoodResult != nil {
			result = lastGoodResult
		} else {
			// end resolved successfully just before this call; only a store eviction racing that
			// resolution reaches here.
			return nil, rpcerr.ResourceUnavailable(fmt.Errorf("block %d is no longer available", end))
		}
	}
	// baseFeePerGas carries one more entry than gasUsedRatio: the base fee of the block after the
	// newest one reported, which is set before that block runs.
	newest := result.OldestBlock.ToInt().Int64() + int64(len(result.GasUsedRatio)) - 1
	next, err := blockBaseFee(ctx, api.backend, newest+1)
	if err != nil {
		return nil, err
	}
	result.BaseFee = append(result.BaseFee, (*hexutil.Big)(next))
	return result, nil
}

// gasUsedRatio divides totalGasUsed by gasLimit to 4 decimal places: multiply by 10000, integer
// divide, then divide back down, which preserves more precision than a bare float division.
func gasUsedRatio(totalGasUsed, gasLimit uint64) float64 {
	if gasLimit == 0 {
		return 0
	}
	ratioInt := (totalGasUsed * 10000) / gasLimit
	return float64(ratioInt) / 10000.0
}

// blockStatsForHeight answers height's BlockStats: cached when it covers every requested
// percentile, otherwise recomputed from receipts (including on ErrBlockStatsNotSupported).
func (api *infoAPI) blockStatsForHeight(ctx context.Context, height int64, rewardPercentiles []float64) (receipttypes.BlockStats, error) {
	stats, err := api.backend.GetBlockStats(ctx, uint64(height)) //nolint:gosec // G115: height is positive here.
	switch {
	case err == nil && coversRewardPercentiles(stats, rewardPercentiles):
		return stats, nil
	case err != nil && !errors.Is(err, receiptdb.ErrBlockStatsNotSupported):
		return receipttypes.BlockStats{}, err
	}
	return api.recomputeBlockStats(ctx, height, rewardPercentiles)
}

// coversRewardPercentiles reports whether stats alone answers every one of rewardPercentiles: a
// block with no reward-eligible receipts always does, at zero.
func coversRewardPercentiles(stats receipttypes.BlockStats, rewardPercentiles []float64) bool {
	if len(rewardPercentiles) == 0 || len(stats.RewardPercentiles) == 0 {
		return true
	}
	for _, p := range rewardPercentiles {
		if _, ok := stats.RewardAt(p); !ok {
			return false
		}
	}
	return true
}

// recomputeBlockStats answers height's BlockStats by reading its receipts directly and running
// receiptmetrics.ComputeBlockStats over exactly rewardPercentiles, with each receipt's reward its
// priority fee above the block's base fee.
func (api *infoAPI) recomputeBlockStats(ctx context.Context, height int64, rewardPercentiles []float64) (receipttypes.BlockStats, error) {
	baseFee, err := blockBaseFee(ctx, api.backend, height)
	if err != nil {
		return receipttypes.BlockStats{}, err
	}
	records, err := storedBlockReceiptRecords(api.backend, utils.Clamp[uint64](height))
	if err != nil {
		return receipttypes.BlockStats{}, err
	}
	for i := range records {
		if price := records[i].Receipt.EffectiveGasPrice; price != 0 {
			records[i].Reward = evmonly.PriorityFee(new(big.Int).SetUint64(price), baseFee)
		}
	}
	stats := receiptmetrics.ComputeBlockStats(records, rewardPercentiles)
	stats.BaseFee = baseFee
	return stats, nil
}

// storedBlockReceiptRecords answers height's receipts from the store's one-block read. A block the
// store does not retain has no records.
func storedBlockReceiptRecords(backend Backend, height uint64) ([]receipttypes.ReceiptRecord, error) {
	found, err := backend.GetBlockReceipts(height)
	if err != nil {
		return nil, fmt.Errorf("read receipts for block %d: %w", height, err)
	}
	return found.Or(nil), nil
}

// rewardRow formats stats into the reward row eth_feeHistory returns for rewardPercentiles. stats
// must already cover every requested percentile (see blockStatsForHeight).
func rewardRow(stats receipttypes.BlockStats, rewardPercentiles []float64) []*hexutil.Big {
	row := make([]*hexutil.Big, len(rewardPercentiles))
	for i, p := range rewardPercentiles {
		reward, _ := stats.RewardAt(p)
		row[i] = (*hexutil.Big)(new(big.Int).SetUint64(reward))
	}
	return row
}

// validateRewardPercentiles rejects a percentiles list that is not strictly ascending or leaves
// the [0, 100] range.
func validateRewardPercentiles(percentiles []float64) error {
	if len(percentiles) > 100 {
		return rpcerr.InvalidParams(errors.New("rewardPercentiles length must be less than or equal to 100"))
	}
	previous := -1.0
	for _, p := range percentiles {
		if p < 0 || p > 100 || p <= previous {
			return rpcerr.InvalidParams(errors.New("invalid reward percentiles: must be ascending and between 0 and 100"))
		}
		previous = p
	}
	return nil
}
