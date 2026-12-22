package receiptdb

import (
	"errors"
	"fmt"

	sdk "github.com/sei-protocol/sei-chain/sei-cosmos/types"
	receiptmetrics "github.com/sei-protocol/sei-chain/sei-db/receipt_db/metrics"
	receipttypes "github.com/sei-protocol/sei-chain/sei-db/receipt_db/types"
	tmutils "github.com/sei-protocol/sei-chain/sei-tendermint/libs/utils"
)

// BlockStatsRange returns the blocks in [from, to] that store holds, with the requested price percentiles.
func BlockStatsRange(
	ctx sdk.Context,
	store GigaReceiptStore,
	from uint64,
	to uint64,
	percentiles []float64,
) (map[uint64]receipttypes.BlockStats, error) {
	rows := make(map[uint64]receipttypes.BlockStats)
	for n := from; n <= to; n++ {
		if err := ctx.Context().Err(); err != nil {
			return nil, fmt.Errorf("read block stats for block %d: %w", n, err)
		}
		stats, err := store.GetBlockStats(ctx, n)
		switch {
		case errors.Is(err, ErrNotFound):
			continue
		case err != nil:
			return nil, fmt.Errorf("read block stats for block %d: %w", n, err)
		}
		if !coversPricePercentiles(stats, percentiles) {
			recomputed, err := recomputeBlockStats(store, n, percentiles)
			if err != nil {
				return nil, fmt.Errorf("recompute block stats for block %d: %w", n, err)
			}
			var held bool
			if stats, held = recomputed.Get(); !held {
				// Pruned since its stats were read.
				continue
			}
		}
		rows[n] = stats
	}
	return rows, nil
}

func coversPricePercentiles(stats receipttypes.BlockStats, percentiles []float64) bool {
	// No priced transactions means every requested price is absent, and so every reward is zero.
	if len(stats.PricePercentiles) == 0 {
		return true
	}
	for _, p := range percentiles {
		if _, ok := stats.PriceAt(p); !ok {
			return false
		}
	}
	return true
}

// recomputeBlockStats returns the stats of block number computed from its receipts, or None when store no longer
// holds them.
func recomputeBlockStats(
	store GigaReceiptStore,
	number uint64,
	percentiles []float64,
) (tmutils.Option[receipttypes.BlockStats], error) {
	found, err := store.GetBlockReceipts(number)
	if err != nil {
		return tmutils.None[receipttypes.BlockStats](),
			fmt.Errorf("read receipts for block %d: %w", number, err)
	}
	receipts, ok := found.Get()
	if !ok {
		return tmutils.None[receipttypes.BlockStats](), nil
	}
	return tmutils.Some(receiptmetrics.ComputeIndexedBlockStats(receipts, percentiles)), nil
}
