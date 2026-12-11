package rpc

import (
	"context"
	"errors"
	"fmt"
	"math/big"

	atypes "github.com/sei-protocol/sei-chain/sei-tendermint/autobahn/types"

	abevm "github.com/sei-protocol/sei-chain/sei-tendermint/autobahn/evm"

	"github.com/ethereum/go-ethereum/common/hexutil"
	gmath "github.com/ethereum/go-ethereum/common/math"
	ethrpc "github.com/ethereum/go-ethereum/rpc"

	"github.com/sei-protocol/sei-chain/evmrpc"
	"github.com/sei-protocol/sei-chain/giga/evmonly"
	receiptdb "github.com/sei-protocol/sei-chain/sei-db/receipt_db"
	receiptmetrics "github.com/sei-protocol/sei-chain/sei-db/receipt_db/metrics"
	receipttypes "github.com/sei-protocol/sei-chain/sei-db/receipt_db/types"
	"github.com/sei-protocol/sei-chain/sei-tendermint/libs/utils"
)

// maxFeeHistoryBlockCount caps a single eth_feeHistory request, matching
// go-ethereum's own default block-count cap.
const maxFeeHistoryBlockCount = 1024

// gasPriceSuggestionNumerator and gasPriceSuggestionDenominator scale the admission floor up for
// eth_gasPrice's suggestion.
const (
	gasPriceSuggestionNumerator   = 110
	gasPriceSuggestionDenominator = 100
)

type infoAPI struct {
	backend Backend
	store   receiptdb.GigaReceiptStore
	// startingBlock is the application proposal cursor when the server started.
	startingBlock atypes.RoadHeight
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
	return (*hexutil.Big)(api.backend.EvmChainID().ToBig())
}

// Syncing returns false when application proposals have caught up with local CommitQCs,
// and the node's RoadBlock sync progress otherwise.
// WARNING: highestBlock is NOT the highest block on the network.
func (api *infoAPI) Syncing(ctx context.Context) (any, error) {
	status := api.backend.SyncStatus()
	if status.Current >= status.Highest {
		return false, nil
	}
	return &syncProgress{
		StartingBlock: utils.Clamp[hexutil.Uint64](api.startingBlock),
		CurrentBlock:  utils.Clamp[hexutil.Uint64](status.Current),
		HighestBlock:  utils.Clamp[hexutil.Uint64](status.Highest),
	}, nil
}

// BlobBaseFee implements eth_blobBaseFee, matching v2: Sei supports no blobs.
func (*infoAPI) BlobBaseFee(context.Context) (*hexutil.Big, error) {
	return nil, &evmrpc.ErrEVMNotSupported{Msg: "blobs not supported on this chain"}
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
	current := api.store.LatestVersion()
	if current <= 0 {
		return nil, false
	}
	gasLimit := api.backend.EvmGasLimit()
	if gasLimit == 0 {
		return nil, false
	}
	stats, err := api.store.GetBlockStats(ctx, current) //nolint:gosec // G115: current is positive here.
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
	current := api.store.LatestVersion()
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

	return api.walkFeeHistoryRange(ctx, end, uint64(blockCount), gasLimit, rewardPercentiles)
}

// resolveEndHeight turns lastBlock's tag or explicit height into a concrete, committed height.
func (api *infoAPI) resolveEndHeight(ctx context.Context, lastBlock ethrpc.BlockNumber) (abevm.EvmHeight, error) {
	current := api.store.LatestVersion()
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
			return 0, errors.New("no committed block available for fee history")
		}
		return current, nil
	case earliestBlock:
		return earliestRetainedHeight(api.backend, api.store), nil
	}
	if abevm.EvmHeight(lastBlock) > current { //nolint:gosec // classifyBlockNumber resolved a positive concrete height.
		return 0, fmt.Errorf("requested last block %d is not yet available; latest is %d", lastBlock, current)
	}
	return abevm.EvmHeight(lastBlock), nil //nolint:gosec // classifyBlockNumber resolved a positive concrete height.
}

// walkFeeHistoryRange collects gasUsedRatio, baseFee, and reward entries for the blockCount
// blocks ending at end, oldest first, skipping heights before the chain's first block or pruned
// below the retention floor.
func (api *infoAPI) walkFeeHistoryRange(ctx context.Context, end abevm.EvmHeight, blockCount, gasLimit uint64, rewardPercentiles []float64) (*FeeHistoryResult, error) {
	result := &FeeHistoryResult{GasUsedRatio: []float64{}}
	// lastGoodResult is the most recent contiguous run completed before a hole, returned if
	// nothing follows the hole.
	var lastGoodResult *FeeHistoryResult
	start := firstBlockHeight(api.backend)
	if blockCount <= uint64(end) {
		start = max(start, end-abevm.EvmHeight(blockCount)+1)
	}
	for height := start; height <= end; height++ {
		if err := ctx.Err(); err != nil {
			return nil, err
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
			result.OldestBlock = (*hexutil.Big)(new(big.Int).SetUint64(uint64(height)))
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
			return nil, fmt.Errorf("block %d is no longer available", end)
		}
	}
	// baseFeePerGas carries one more entry than gasUsedRatio: the base fee of the block after the
	// newest one reported, which is set before that block runs.
	newest := abevm.EvmHeight(result.OldestBlock.ToInt().Uint64()) + abevm.EvmHeight(len(result.GasUsedRatio)) - 1
	next, err := blockBaseFee(ctx, api.backend, api.store, newest+1)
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
func (api *infoAPI) blockStatsForHeight(ctx context.Context, height abevm.EvmHeight, rewardPercentiles []float64) (receipttypes.BlockStats, error) {
	stats, err := api.store.GetBlockStats(ctx, height) //nolint:gosec // G115: height is positive here.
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
func (api *infoAPI) recomputeBlockStats(ctx context.Context, height abevm.EvmHeight, rewardPercentiles []float64) (receipttypes.BlockStats, error) {
	baseFee, err := blockBaseFee(ctx, api.backend, api.store, height)
	if err != nil {
		return receipttypes.BlockStats{}, err
	}
	records, err := storedBlockReceiptRecords(api.store, height)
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
func storedBlockReceiptRecords(store receiptdb.GigaReceiptStore, height abevm.EvmHeight) ([]receipttypes.ReceiptRecord, error) {
	found, err := store.GetBlockReceipts(height)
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
		return errors.New("rewardPercentiles length must be less than or equal to 100")
	}
	previous := -1.0
	for _, p := range percentiles {
		if p < 0 || p > 100 || p <= previous {
			return errors.New("invalid reward percentiles: must be ascending and between 0 and 100")
		}
		previous = p
	}
	return nil
}
