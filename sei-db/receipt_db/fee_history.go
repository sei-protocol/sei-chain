package receiptdb

import (
	"errors"
	"fmt"
	"math/big"

	sdk "github.com/sei-protocol/sei-chain/sei-cosmos/types"
	receiptmetrics "github.com/sei-protocol/sei-chain/sei-db/receipt_db/metrics"
	receipttypes "github.com/sei-protocol/sei-chain/sei-db/receipt_db/types"
)

// BlockStatsRange returns the available blocks in [from, to] with the requested reward percentiles.
// fallback is the base fee for receipts whose block recorded none.
func BlockStatsRange(ctx sdk.Context, store GigaReceiptStore, from, to uint64, percentiles []float64, fallback *big.Int) (map[uint64]receipttypes.BlockStats, error) {
	rows := make(map[uint64]receipttypes.BlockStats)
	for n := from; n <= to; n++ {
		if err := ctx.Context().Err(); err != nil {
			return nil, err
		}
		stats, err := store.GetBlockStats(ctx, n)
		switch {
		case errors.Is(err, ErrNotFound):
			continue
		case errors.Is(err, ErrBlockStatsNotSupported), err == nil && !coversRewardPercentiles(stats, percentiles):
			stats, err = recomputeBlockStats(store, n, percentiles, stats.BaseFee, fallback)
		}
		if err != nil {
			return nil, fmt.Errorf("read block stats for block %d: %w", n, err)
		}
		rows[n] = stats
	}
	return rows, nil
}

func coversRewardPercentiles(stats receipttypes.BlockStats, percentiles []float64) bool {
	// No eligible transactions means every requested reward is zero.
	if len(stats.RewardPercentiles) == 0 {
		return true
	}
	for _, p := range percentiles {
		if _, ok := stats.RewardAt(p); !ok {
			return false
		}
	}
	return true
}

func recomputeBlockStats(store GigaReceiptStore, number uint64, percentiles []float64, baseFee, fallback *big.Int) (receipttypes.BlockStats, error) {
	found, err := store.GetBlockReceipts(number)
	if err != nil {
		return receipttypes.BlockStats{}, fmt.Errorf("read receipts for block %d: %w", number, err)
	}
	if baseFee == nil {
		baseFee = fallback
	}
	records := found.Or(nil)
	for i := range records {
		if price := records[i].Receipt.EffectiveGasPrice; price != 0 {
			records[i].Reward = receiptmetrics.PriorityFee(new(big.Int).SetUint64(price), baseFee)
		}
	}
	stats := receiptmetrics.ComputeBlockStats(records, percentiles)
	stats.BaseFee = baseFee
	return stats, nil
}
