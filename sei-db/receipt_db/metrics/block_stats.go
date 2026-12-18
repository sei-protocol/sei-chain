package metrics

import (
	"math/big"
	"sort"

	"github.com/ethereum/go-ethereum/common/bitutil"
	ethtypes "github.com/ethereum/go-ethereum/core/types"

	"github.com/sei-protocol/sei-chain/giga/apphash/receipthash"
	receipttypes "github.com/sei-protocol/sei-chain/sei-db/receipt_db/types"
)

// DefaultRewardPercentiles is the percentile set stored when ReceiptStoreConfig.RewardPercentiles is
// empty. It covers the sets real eth_feeHistory callers ask for: MetaMask ([50]), older MetaMask
// ([20,30,50]), ethers/alloy-style ([20,50,90]), adaptive pricing ([25,50,75,90]), and
// explorer/dashboard views ([25,50,75]).
var DefaultRewardPercentiles = []float64{0, 10, 20, 25, 30, 50, 75, 90, 100}

// PriorityFee returns effectiveGasPrice less baseFee, a nil baseFee counting as zero, or nil when
// effectiveGasPrice is below baseFee. It is the reward a receipt records for its transaction.
func PriorityFee(effectiveGasPrice, baseFee *big.Int) *big.Int {
	fee := new(big.Int).Set(effectiveGasPrice)
	if baseFee != nil {
		fee.Sub(fee, baseFee)
	}
	if fee.Sign() < 0 {
		return nil
	}
	return fee
}

type rewardEntry struct {
	reward  *big.Int
	gasUsed uint64
}

// ComputeBlockStats aggregates one block's receipts into TotalGasUsed, TxCount, and a
// gas-weighted reward-percentile walk over records with a non-nil Reward.
func ComputeBlockStats(records []receipttypes.ReceiptRecord, percentiles []float64) receipttypes.BlockStats {
	b := BlockStatsBuilder{entries: make([]rewardEntry, 0, len(records))}
	for _, r := range records {
		if r.Receipt != nil {
			b.Add(r.Receipt.GasUsed, r.Reward)
		}
	}
	return b.Stats(percentiles)
}

// ComputeIndexedBlockStats aggregates one block's receipts into TotalGasUsed, TxCount, and a gas-weighted
// reward-percentile walk, where each receipt with a nonzero effective gas price rewards its PriorityFee() above
// baseFee.
func ComputeIndexedBlockStats(
	// The block's receipts.
	receipts []receipthash.IndexedReceipt,
	// The block's base fee. Nil counts as zero.
	baseFee *big.Int,
	// The reward percentiles to compute.
	percentiles []float64,
) receipttypes.BlockStats {
	b := BlockStatsBuilder{entries: make([]rewardEntry, 0, len(receipts))}
	for i := range receipts {
		var reward *big.Int
		if price := receipts[i].Receipt.EffectiveGasPrice(); price.Sign() != 0 {
			reward = PriorityFee(price, baseFee)
		}
		b.Add(receipts[i].Receipt.GasUsed(), reward)
	}
	return b.Stats(percentiles)
}

// BlockStatsBuilder aggregates one block of gas and priority fees.
type BlockStatsBuilder struct {
	stats   receipttypes.BlockStats
	entries []rewardEntry
}

// Add includes a transaction's gas in the total and its non-nil reward in the percentile calculation.
func (b *BlockStatsBuilder) Add(gasUsed uint64, reward *big.Int) {
	b.stats.TotalGasUsed += gasUsed
	b.stats.TxCount++
	if reward != nil {
		b.entries = append(b.entries, rewardEntry{reward: reward, gasUsed: gasUsed})
		b.stats.RewardGasUsed += gasUsed
	}
}

// Stats returns the block totals and gas-weighted reward percentiles.
func (b *BlockStatsBuilder) Stats(percentiles []float64) receipttypes.BlockStats {
	stats, entries := b.stats, b.entries
	if len(percentiles) == 0 || len(entries) == 0 {
		return stats
	}
	sort.SliceStable(entries, func(i, j int) bool {
		return entries[i].reward.Cmp(entries[j].reward) < 0
	})
	sortedPercentiles := append([]float64(nil), percentiles...)
	sort.Float64s(sortedPercentiles)

	stats.RewardPercentiles = make([]receipttypes.RewardPercentile, 0, len(sortedPercentiles))
	var txIndex int
	sumGasUsed := entries[0].gasUsed
	for _, p := range sortedPercentiles {
		threshold := uint64(float64(stats.RewardGasUsed) * p / 100)
		for sumGasUsed < threshold && txIndex < len(entries)-1 {
			txIndex++
			sumGasUsed += entries[txIndex].gasUsed
		}
		stats.RewardPercentiles = append(stats.RewardPercentiles, receipttypes.RewardPercentile{
			Percentile: p,
			Reward:     entries[txIndex].reward.Uint64(),
		})
	}
	return stats
}

// LogsBloom returns the union of the receipts' logs blooms.
func LogsBloom(receipts []receipthash.IndexedReceipt) ethtypes.Bloom {
	var bloom ethtypes.Bloom
	for i := range receipts {
		bitutil.ORBytes(bloom[:], bloom[:], receipts[i].LogsBloom[:])
	}
	return bloom
}
