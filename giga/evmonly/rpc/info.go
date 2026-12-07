package rpc

import (
	"context"
	"errors"
	"fmt"
	"math/big"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
	gmath "github.com/ethereum/go-ethereum/common/math"
	ethrpc "github.com/ethereum/go-ethereum/rpc"

	"github.com/sei-protocol/sei-chain/evmrpc"
	"github.com/sei-protocol/sei-chain/giga/evmonly"
	receiptdb "github.com/sei-protocol/sei-chain/sei-db/receipt_db"
	receiptmetrics "github.com/sei-protocol/sei-chain/sei-db/receipt_db/metrics"
	receipttypes "github.com/sei-protocol/sei-chain/sei-db/receipt_db/types"
	abevm "github.com/sei-protocol/sei-chain/sei-tendermint/autobahn/evm"
	"github.com/sei-protocol/sei-chain/sei-tendermint/libs/utils"
	evmtypes "github.com/sei-protocol/sei-chain/x/evm/types"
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

// syncedBlockGap is the most blocks the indexed head may trail the highest finalized block the
// node holds while eth_syncing reports the node caught up.
const syncedBlockGap = 8

type infoAPI struct {
	backend Backend
	store   receiptdb.ReceiptStore
	// startingBlock is the indexed head when the server started.
	startingBlock int64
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

// Syncing returns false when the indexed head is within syncedBlockGap blocks of the highest
// finalized block the node holds, and the node's sync progress otherwise.
func (api *infoAPI) Syncing(ctx context.Context) (any, error) {
	current := committedHead(ctx, api.backend)
	highest := api.backend.HighestFinalizedBlock()
	if highest-current <= syncedBlockGap {
		return false, nil
	}
	return &syncProgress{
		StartingBlock: utils.Clamp[hexutil.Uint64](api.startingBlock),
		CurrentBlock:  utils.Clamp[hexutil.Uint64](current),
		HighestBlock:  utils.Clamp[hexutil.Uint64](highest),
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
	stats, err := api.store.GetBlockStats(receiptContext(ctx), uint64(current)) //nolint:gosec // G115: current is positive here.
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

	return api.walkFeeHistoryRange(ctx, end, int64(blockCount), gasLimit, rewardPercentiles)
}

// resolveEndHeight turns lastBlock's tag or explicit height into a concrete, committed height.
func (api *infoAPI) resolveEndHeight(ctx context.Context, lastBlock ethrpc.BlockNumber) (int64, error) {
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
	if int64(lastBlock) > current {
		return 0, fmt.Errorf("requested last block %d is not yet available; latest is %d", lastBlock, current)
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
	first := firstBlockHeight(api.backend)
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
			return nil, fmt.Errorf("block %d is no longer available", end)
		}
	}
	// baseFeePerGas carries one more entry than gasUsedRatio: the base fee of the block after the
	// newest one reported, which is set before that block runs.
	newest := result.OldestBlock.ToInt().Int64() + int64(len(result.GasUsedRatio)) - 1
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
func (api *infoAPI) blockStatsForHeight(ctx context.Context, height int64, rewardPercentiles []float64) (receipttypes.BlockStats, error) {
	stats, err := api.store.GetBlockStats(receiptContext(ctx), uint64(height)) //nolint:gosec // G115: height is positive here.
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
	baseFee, err := blockBaseFee(ctx, api.backend, api.store, height)
	if err != nil {
		return receipttypes.BlockStats{}, err
	}
	records, err := api.receiptRecordsForHeight(ctx, height)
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

// receiptRecordsForHeight answers height's receipts from the store's one-block read when the store
// supports it, falling back to decoding the block and fetching receipts by hash otherwise.
func (api *infoAPI) receiptRecordsForHeight(ctx context.Context, height int64) ([]receipttypes.ReceiptRecord, error) {
	records, err := storedBlockReceiptRecords(api.store, height)
	if !errors.Is(err, receiptdb.ErrRangeQueryNotSupported) {
		return records, err
	}
	block, err := loadBackendBlock(ctx, api.backend, utils.Some(height))
	if err != nil {
		return nil, fmt.Errorf("read block %d to recompute stats: %w", height, err)
	}
	if block == nil {
		return nil, fmt.Errorf("block %d body is not available to recompute stats", height)
	}
	return receiptRecordsFromBlock(ctx, api.store, block)
}

// blockReceiptRecords returns the receipts stored for block, in transaction
// index order.
func blockReceiptRecords(ctx context.Context, store receiptdb.ReceiptStore, block *abevm.EvmBlock) ([]receipttypes.ReceiptRecord, error) {
	records, err := storedBlockReceiptRecords(store, utils.Clamp[int64](block.Height))
	if errors.Is(err, receiptdb.ErrRangeQueryNotSupported) {
		return receiptRecordsFromBlock(ctx, store, block)
	}
	return records, err
}

// storedBlockReceiptRecords answers height's receipts from the store's one-block read. A block the
// store does not retain has no records.
func storedBlockReceiptRecords(store receiptdb.ReceiptStore, height int64) ([]receipttypes.ReceiptRecord, error) {
	found, err := store.GetBlockReceipts(uint64(height)) //nolint:gosec // G115: height is positive here.
	if err != nil {
		return nil, fmt.Errorf("read receipts for block %d: %w", height, err)
	}
	return found.Or(nil), nil
}

// receiptRecordsFromBlock answers block's receipts by decoding its body and fetching each
// transaction's receipt by hash, for a store that cannot read a block's receipts at once.
func receiptRecordsFromBlock(ctx context.Context, store receiptdb.ReceiptStore, block *abevm.EvmBlock) ([]receipttypes.ReceiptRecord, error) {
	height := utils.Clamp[int64](block.Height)
	records := make([]receipttypes.ReceiptRecord, 0, len(block.Txs))
	for i, txbz := range block.Txs {
		tx, err := decodeBlockTx(txbz, height, i)
		if err != nil {
			return nil, err
		}
		hash := tx.Hash()
		stored, err := receiptFor(ctx, store, hash)
		if err != nil {
			return nil, fmt.Errorf("read receipt %s for block %d: %w", hash, height, err)
		}
		// A replayed transaction keeps the receipt of its original execution, which
		// belongs to another block's stats; a curable rejection has none at all.
		if stored == nil || stored.BlockNumber != uint64(height) || uint64(stored.TransactionIndex) != uint64(i) { //nolint:gosec // G115: height and index are non-negative.
			continue
		}
		records = append(records, receiptRecordFor(hash, stored))
	}
	return records, nil
}

// receiptRecordFor builds the ReceiptRecord of a stored receipt, without a reward.
func receiptRecordFor(hash common.Hash, stored *evmtypes.Receipt) receipttypes.ReceiptRecord {
	return receipttypes.ReceiptRecord{TxHash: hash, Receipt: stored}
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
