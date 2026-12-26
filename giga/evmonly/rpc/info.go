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

	"github.com/sei-protocol/sei-chain/giga/evmonly/rpc/rpcerr"
	receiptdb "github.com/sei-protocol/sei-chain/sei-db/receipt_db"
	receipttypes "github.com/sei-protocol/sei-chain/sei-db/receipt_db/types"
	abevm "github.com/sei-protocol/sei-chain/sei-tendermint/autobahn/evm"
	atypes "github.com/sei-protocol/sei-chain/sei-tendermint/autobahn/types"
	"github.com/sei-protocol/sei-chain/sei-tendermint/libs/utils"
)

// maxFeeHistoryBlockCount caps a single eth_feeHistory request, matching
// go-ethereum's own default block-count cap.
const maxFeeHistoryBlockCount = 1024

// syncedLagViewTimeouts is how many view timeouts behind the chain the node may be while Syncing
// reports it as synced.
const syncedLagViewTimeouts = 2

// gasPriceSuggestionNumerator and gasPriceSuggestionDenominator scale the admission floor up for
// eth_gasPrice's suggestion.
const (
	gasPriceSuggestionNumerator   = 110
	gasPriceSuggestionDenominator = 100
)

type infoAPI struct {
	backend Backend
	// startingBlock is the indexed head when the server started.
	startingBlock uint64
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
func (api *infoAPI) BlockNumber(ctx context.Context) (hexutil.Uint64, error) {
	head, err := committedHead(ctx, api.backend)
	if err != nil {
		return 0, err
	}
	return utils.Clamp[hexutil.Uint64](head), nil
}

// ChainId returns the EVM chain ID this Autobahn shard is configured for.
//
//nolint:revive // matches the go-ethereum RPC method name eth_chainId.
func (api *infoAPI) ChainId(_ context.Context) *hexutil.Big {
	return (*hexutil.Big)(new(big.Int).SetUint64(api.backend.EvmChainID()))
}

// Syncing returns false while the node is at most syncedLagViewTimeouts view timeouts behind the
// chain, and otherwise its sync progress, which names no block above those the node knows are
// finalized. A node that serves no head block reports progress.
//
// The result assumes this node's clock agrees with the timestamps leaders give blocks, and any skew
// between them shifts the threshold. A node whose clock runs more than the threshold ahead of them
// reports progress while it keeps up. A node whose clock runs behind them sees a stopped head only by
// how long Syncing has seen it unchanged, so it reports a stall only once a call finds the same head
// as a call more than the threshold earlier, which may be well after the head stopped.
func (api *infoAPI) Syncing(ctx context.Context) (any, error) {
	// current is read before the live head, so the highest block, taken from the live head, is never
	// below it.
	current, err := committedHead(ctx, api.backend)
	if err != nil {
		return nil, err
	}
	live, err := api.observeLiveHead(ctx)
	if err != nil {
		return nil, err
	}
	params := api.backend.Epoch().Params()
	if lag, ok := live.lag(params).Get(); ok && lag <= maxSyncedLag(params) {
		return false, nil
	}
	return &syncProgress{
		StartingBlock: hexutil.Uint64(api.startingBlock),
		CurrentBlock:  utils.Clamp[hexutil.Uint64](current),
		HighestBlock:  utils.Clamp[hexutil.Uint64](max(live.head, live.finalized)),
	}, nil
}

// maxSyncedLag returns how far behind the chain the node may be while Syncing reports it as synced.
func maxSyncedLag(params *atypes.EpochParams) time.Duration {
	// A failed leader delays the next block by a view timeout even on a node that receives every
	// block, and the node only learns of a block it is cut off from by its head growing stale.
	return syncedLagViewTimeouts * params.ViewTimeout()
}

// headObservation is the node's live servable head, as of one instant.
type headObservation struct {
	head int64
	// finalized is the highest block the node held finality for.
	finalized int64
	// staleness is the longer of the head block's age by its timestamp and how long Syncing had seen
	// the head unchanged, or None when the node served no block at head.
	staleness utils.Option[time.Duration]
}

// lag returns how far behind the chain the node was: as far as its head was stale, or as the blocks
// after its head up to finalized take to produce at one block per road interval, whichever is longer.
// It is None when the node served no block at head.
func (o headObservation) lag(params *atypes.EpochParams) utils.Option[time.Duration] {
	backlog := time.Duration(max(o.finalized-o.head, 0)) * params.RoadInterval()
	return o.staleness.Map(func(stale time.Duration) time.Duration { return max(stale, backlog) })
}

// observeLiveHead returns the node's live servable head as of now.
func (api *infoAPI) observeLiveHead(ctx context.Context) (headObservation, error) {
	head := utils.Clamp[int64](api.backend.EvmBlockNumber().Load())
	finalized, observedAt := api.backend.HighestFinalizedBlock(), time.Now()
	produced, err := headBlockTime(ctx, api.backend, head)
	if err != nil {
		return headObservation{}, err
	}
	// The head block's timestamp is its leader's clock, which consensus bounds only by the previous
	// block's, so a chain can run ahead of this node's clock; idleness on the monotonic clock still
	// grows on a node that stops receiving blocks. Both are measured at observedAt, so a slow block
	// read does not age a head the node may already have moved past.
	idle := api.headSeen.idle(head, observedAt)
	return headObservation{
		head:      head,
		finalized: finalized,
		staleness: produced.Map(func(produced time.Time) time.Duration { return max(observedAt.Sub(produced), idle) }),
	}, nil
}

// headBlockTime returns the timestamp of the block at head, or None when the node serves no block at
// head.
func headBlockTime(ctx context.Context, backend Backend, head int64) (utils.Option[time.Time], error) {
	found, err := backend.BlockByNumber(ctx, utils.Some(head))
	if errors.Is(err, abevm.ErrPruned) {
		// Before the node indexes its first block its head is 0, which no block has.
		return utils.None[time.Time](), nil
	}
	if err != nil {
		return utils.None[time.Time](), fmt.Errorf("read head block %d: %w", head, err)
	}
	return found.Map(func(block *abevm.EvmBlock) time.Time { return block.Time }), nil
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
	current, err := receiptHead(ctx, api.backend)
	if err != nil {
		return nil, err
	}
	margin := suggestedGasPrice(api.backend.EvmMinGasPrice())
	if reward, ok := api.congestionReward(ctx, current); ok {
		if price := reward.Add(reward, api.backend.EvmNextBaseFee()); price.Cmp(margin) >= 0 {
			return (*hexutil.Big)(price), nil
		}
	}
	return (*hexutil.Big)(margin), nil
}

// congestionReward returns block current's median priority fee, once its gasUsedRatio exceeds
// gasPriceCongestionThresholdPercent.
func (api *infoAPI) congestionReward(ctx context.Context, current int64) (*big.Int, bool) {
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
	price, ok := stats.PriceAt(gasPriceCongestionPercentile)
	if !ok {
		return nil, false
	}
	baseFee, err := api.backend.EvmBaseFeeAt(ctx, utils.Clamp[uint64](current))
	if err != nil || baseFee.Status != abevm.BlockFound {
		return nil, false
	}
	return new(big.Int).Sub(price, baseFee.Fee), true
}

// MaxPriorityFeePerGas returns the suggested priority fee for the latest block.
func (api *infoAPI) MaxPriorityFeePerGas(ctx context.Context) (*hexutil.Big, error) {
	current, err := receiptHead(ctx, api.backend)
	if err != nil {
		return nil, err
	}
	if current <= 0 {
		return (*hexutil.Big)(big.NewInt(defaultPriorityFeePerGas)), nil
	}
	gasLimit := api.backend.EvmGasLimit()
	if gasLimit == 0 {
		return (*hexutil.Big)(big.NewInt(defaultPriorityFeePerGas)), nil
	}
	n := utils.Clamp[uint64](current)
	rows, err := api.backend.BlockStatsRange(ctx, n, n, []float64{gasPriceCongestionPercentile})
	if err != nil {
		return nil, fmt.Errorf("read block stats for priority fee: %w", err)
	}
	stats, ok := rows[n]
	if !ok {
		return nil, fmt.Errorf("read block stats for priority fee: %w", receiptdb.ErrNotFound)
	}
	if stats.TotalGasUsed <= gasLimit*gasPriceCongestionThresholdPercent/100 {
		return (*hexutil.Big)(big.NewInt(defaultPriorityFeePerGas)), nil
	}
	price, ok := stats.PriceAt(gasPriceCongestionPercentile)
	if !ok {
		// The block holds no priced transaction.
		return (*hexutil.Big)(new(big.Int)), nil
	}
	baseFee, err := api.backend.EvmBaseFeeAt(ctx, n)
	switch {
	case err != nil:
		return nil, fmt.Errorf("read the base fee of block %d for priority fee: %w", n, err)
	case baseFee.Status == abevm.BlockAboveHead:
		return (*hexutil.Big)(big.NewInt(defaultPriorityFeePerGas)), nil
	case baseFee.Status != abevm.BlockFound:
		return nil, baseFeeError(baseFee.Status, n)
	}
	return (*hexutil.Big)(new(big.Int).Sub(price, baseFee.Fee)), nil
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
	current, err := receiptHead(ctx, api.backend)
	if err != nil {
		return 0, err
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
		return earliestHeight(ctx, api.backend), nil
	}
	if int64(lastBlock) > current {
		return 0, rpcerr.InvalidParams(fmt.Errorf("requested last block %d is not yet available; latest is %d", lastBlock, current))
	}
	return int64(lastBlock), nil
}

// walkFeeHistoryRange collects gasUsedRatio, baseFee, and reward entries for the blockCount
// blocks ending at end, oldest first, skipping heights before the chain's first block or no longer
// held. The range ends early when the base fee it needs of a block is not yet available.
func (api *infoAPI) walkFeeHistoryRange(ctx context.Context, end, blockCount int64, gasLimit uint64, rewardPercentiles []float64) (*FeeHistoryResult, error) {
	result := &FeeHistoryResult{GasUsedRatio: []float64{}}
	// lastGoodResult is the most recent contiguous run completed before a hole, returned if
	// nothing follows the hole.
	var lastGoodResult *FeeHistoryResult
	start := max(end-blockCount+1, earliestHeight(ctx, api.backend))
	// The base fees reach one block past end, whose base fee the response also reports.
	baseFees, err := api.backend.EvmBaseFeesAt(ctx, utils.Clamp[uint64](start), utils.Clamp[uint64](end+1))
	if err != nil {
		return nil, fmt.Errorf("read base fees for fee history: %w", err)
	}
	for height := start; height <= end+1; height++ {
		if baseFees[utils.Clamp[uint64](height)].Status == abevm.BlockAboveHead {
			// The block before this one is reported with this one's base fee, so the range ends two blocks back.
			end = height - 2
			break
		}
	}
	if end < start {
		return nil, rpcerr.ResourceUnavailable(fmt.Errorf("the base fee of block %d is not yet available", start))
	}
	rows, err := api.backend.BlockStatsRange(
		ctx, utils.Clamp[uint64](start), utils.Clamp[uint64](end), rewardPercentiles)
	if err != nil {
		return nil, err
	}
	for height := start; height <= end; height++ {
		stats, ok := rows[utils.Clamp[uint64](height)]
		baseFee := baseFees[utils.Clamp[uint64](height)]
		// A block is reported only when both its receipts and its base fee are held.
		if !ok || baseFee.Status != abevm.BlockFound {
			if result.OldestBlock != nil {
				lastGoodResult = result
				result = &FeeHistoryResult{GasUsedRatio: []float64{}}
			}
			continue
		}
		if result.OldestBlock == nil {
			result.OldestBlock = (*hexutil.Big)(big.NewInt(height))
		}
		result.GasUsedRatio = append(result.GasUsedRatio, gasUsedRatio(stats.TotalGasUsed, gasLimit))
		result.BaseFee = append(result.BaseFee, (*hexutil.Big)(baseFee.Fee))
		if len(rewardPercentiles) > 0 {
			result.Reward = append(result.Reward, rewardRow(stats, baseFee.Fee, rewardPercentiles))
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
	next := baseFees[utils.Clamp[uint64](newest+1)]
	if next.Status != abevm.BlockFound {
		return nil, baseFeeError(next.Status, utils.Clamp[uint64](newest+1))
	}
	result.BaseFee = append(result.BaseFee, (*hexutil.Big)(next.Fee))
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

// rewardRow returns the rewards of a block run at baseFee, in the order of rewardPercentiles. A block holding no priced
// transaction rewards zero.
func rewardRow(stats receipttypes.BlockStats, baseFee *big.Int, rewardPercentiles []float64) []*hexutil.Big {
	row := make([]*hexutil.Big, len(rewardPercentiles))
	for i, p := range rewardPercentiles {
		if price, ok := stats.PriceAt(p); ok {
			row[i] = (*hexutil.Big)(new(big.Int).Sub(price, baseFee))
		} else {
			row[i] = (*hexutil.Big)(new(big.Int))
		}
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
