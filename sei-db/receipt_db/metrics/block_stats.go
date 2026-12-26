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

// BlockStatsBuilder aggregates one block of gas and effective gas prices.
type BlockStatsBuilder struct {
	stats   receipttypes.BlockStats
	entries []priceEntry
}

type priceEntry struct {
	price   *big.Int
	gasUsed uint64
}

// ComputeIndexedBlockStats aggregates one block's receipts into TotalGasUsed, TxCount, and gas-weighted percentiles
// of the nonzero effective gas prices.
func ComputeIndexedBlockStats(
	// The block's receipts.
	receipts []receipthash.IndexedReceipt,
	// The price percentiles to compute.
	percentiles []float64,
) receipttypes.BlockStats {
	b := BlockStatsBuilder{entries: make([]priceEntry, 0, len(receipts))}
	for i := range receipts {
		b.Add(receipts[i].Receipt.GasUsed(), receipts[i].Receipt.EffectiveGasPrice())
	}
	return b.Stats(percentiles)
}

// Add includes a transaction's gas in the total and, when price is nonzero, its price in the percentile calculation.
func (b *BlockStatsBuilder) Add(gasUsed uint64, price *big.Int) {
	b.stats.TotalGasUsed += gasUsed
	b.stats.TxCount++
	if price.Sign() != 0 {
		b.entries = append(b.entries, priceEntry{price: price, gasUsed: gasUsed})
		b.stats.PricedGasUsed += gasUsed
	}
}

// Stats returns the block totals and gas-weighted price percentiles.
func (b *BlockStatsBuilder) Stats(percentiles []float64) receipttypes.BlockStats {
	stats, entries := b.stats, b.entries
	if len(percentiles) == 0 || len(entries) == 0 {
		return stats
	}
	sort.SliceStable(entries, func(i, j int) bool {
		return entries[i].price.Cmp(entries[j].price) < 0
	})
	sortedPercentiles := append([]float64(nil), percentiles...)
	sort.Float64s(sortedPercentiles)

	stats.PricePercentiles = make([]receipttypes.PricePercentile, 0, len(sortedPercentiles))
	var txIndex int
	sumGasUsed := entries[0].gasUsed
	for _, p := range sortedPercentiles {
		threshold := uint64(float64(stats.PricedGasUsed) * p / 100)
		for sumGasUsed < threshold && txIndex < len(entries)-1 {
			txIndex++
			sumGasUsed += entries[txIndex].gasUsed
		}
		stats.PricePercentiles = append(stats.PricePercentiles, receipttypes.PricePercentile{
			Percentile: p,
			Price:      new(big.Int).Set(entries[txIndex].price),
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
