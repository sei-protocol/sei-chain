package lakeops

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/sei-protocol/sei-chain/sei-db/db_engine/cdkdatalake"
)

// prunePollInterval is how often PruneStore checks how far the store's deletes have got.
const prunePollInterval = 100 * time.Millisecond

// PrunePlan is what PruneStore removes from one store.
type PrunePlan struct {
	// The name of the store pruned.
	StoreName string

	// Whether the store allows gaps between its keys.
	GapsAllowed bool

	// Whether the store holds any key.
	NonEmpty bool

	// The store's lowest key. Meaningless unless NonEmpty is true.
	First uint64

	// The store's highest key. Meaningless unless NonEmpty is true.
	Highest uint64

	// The lowest key kept.
	Key uint64
}

// RemovesAnything reports whether the prune removes any key.
func (p PrunePlan) RemovesAnything() bool {
	return p.NonEmpty && p.Key > p.First
}

// PlanStorePrune returns what pruning the store named storeName below key removes; key is the lowest key kept. A key
// above the store's highest is refused, since a store never prunes its highest key.
func PlanStorePrune(
	ctx context.Context,
	config cdkdatalake.DataLakeConfig,
	storeName string,
	key uint64,
) (plan PrunePlan, err error) {
	storeRange, err := ReadStoreRange(ctx, config, storeName)
	if err != nil {
		return PrunePlan{}, err
	}
	if !storeRange.Found {
		return PrunePlan{}, fmt.Errorf("the bucket holds no store named %q", storeName)
	}
	if storeRange.NonEmpty && key > storeRange.Highest {
		return PrunePlan{}, fmt.Errorf(
			"%d is above the highest key %d of store %q, which is never pruned",
			key, storeRange.Highest, storeName)
	}
	return PrunePlan{
		StoreName:   storeName,
		GapsAllowed: storeRange.GapsAllowed,
		NonEmpty:    storeRange.NonEmpty,
		First:       storeRange.First,
		Highest:     storeRange.Highest,
		Key:         key,
	}, nil
}

// PruneStore removes every key of plan's store below plan's key, and returns once their objects are deleted. Nothing
// else may write the store meanwhile. If interrupted, the store's next open finishes the deletes.
func PruneStore(
	ctx context.Context,
	config cdkdatalake.DataLakeConfig,
	plan PrunePlan,
	progress ProgressReporter,
) (err error) {
	if !plan.RemovesAnything() {
		return nil
	}
	lake, err := cdkdatalake.NewCDKDataLake(ctx, plan.StoreName, plan.GapsAllowed, config)
	if err != nil {
		return fmt.Errorf("open store %q for writing: %w", plan.StoreName, err)
	}
	defer func() {
		if closeErr := lake.Close(); closeErr != nil {
			err = errors.Join(err, fmt.Errorf("close store %q: %w", plan.StoreName, closeErr))
		}
	}()
	if err := lake.PruneBelow(ctx, plan.Key); err != nil {
		return fmt.Errorf("prune store %q: %w", plan.StoreName, err)
	}

	// The store deletes the pruned objects in the background. Waiting for them here, rather than in Close(), lets
	// the deletes report progress, since a store answers no question while it closes.
	ticker := time.NewTicker(prunePollInterval)
	defer ticker.Stop()
	for {
		watermark := lake.GetDeletionWatermark()
		if watermark >= plan.Key {
			return nil
		}
		if lake.GetDurableWatermark() == 0 {
			// The store has stopped; Close() returns why.
			return nil
		}
		progress.ReportProgress(max(watermark, plan.First)-plan.First, plan.Key-plan.First)
		select {
		case <-ctx.Done():
			return fmt.Errorf("wait for the deletes of store %q: %w", plan.StoreName, ctx.Err())
		case <-ticker.C:
		}
	}
}
