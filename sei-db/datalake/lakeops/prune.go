package lakeops

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/sei-protocol/sei-chain/sei-db/common/threading"

	"github.com/sei-protocol/sei-chain/sei-db/db_engine/seqlake"
	"github.com/sei-protocol/sei-chain/sei-tendermint/libs/utils"
)

// prunePollInterval is how often PruneStore checks how far the store's deletes have got.
const prunePollInterval = 100 * time.Millisecond

// PrunePlan is what PruneStore removes from one store.
type PrunePlan struct {
	// The name of the store pruned.
	StoreName string

	// The store's lowest and highest key, or None while it holds none.
	Keys utils.Option[KeyRun]

	// The lowest key kept.
	Key uint64

	// The key below which the prune deletes objects: the first key of the batch holding Key, since an object stays
	// until every key of its batch is pruned.
	DeletionTarget uint64
}

// RemovesAnything reports whether the prune removes any key.
func (p PrunePlan) RemovesAnything() bool {
	keys, ok := p.Keys.Get()
	return ok && p.Key > keys.First
}

// PlanStorePrune returns what pruning the store named storeName below key removes; key is the lowest key kept. A key
// above the store's highest is refused, since a store never prunes its highest key.
func PlanStorePrune(
	ctx context.Context,
	config seqlake.DataLakeConfig,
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
	if keys, ok := storeRange.Keys.Get(); ok && key > keys.Last {
		return PrunePlan{}, fmt.Errorf(
			"%d is above the highest key %d of store %q, which is never pruned", key, keys.Last, storeName)
	}
	deletionTarget, err := batchStart(ctx, config, storeName, key)
	if err != nil {
		return PrunePlan{}, err
	}
	return PrunePlan{
		StoreName:      storeName,
		Keys:           storeRange.Keys,
		Key:            key,
		DeletionTarget: deletionTarget,
	}, nil
}

// PruneStore removes every key below plan's key, and returns once the objects whose every key is pruned are deleted.
// Nothing else may write the store meanwhile. If interrupted, calling it again finishes the deletes.
func PruneStore(
	ctx context.Context,
	config seqlake.DataLakeConfig,
	plan PrunePlan,
	progress ProgressReporter,
) (err error) {
	lake, err := seqlake.NewDataLakeWriter(ctx, plan.StoreName, config, utils.None[threading.Pool]())
	if err != nil {
		return fmt.Errorf("open store %q for writing: %w", plan.StoreName, err)
	}
	defer func() {
		if closeErr := lake.Close(); closeErr != nil {
			err = errors.Join(err, fmt.Errorf("close store %q: %w", plan.StoreName, closeErr))
		}
	}()
	if !plan.RemovesAnything() {
		// Closing the store finishes the deletes of an interrupted prune.
		return nil
	}
	keys, _ := plan.Keys.Get()
	if err := lake.PruneBelow(ctx, plan.Key); err != nil {
		return fmt.Errorf("prune store %q: %w", plan.StoreName, err)
	}

	// The store deletes the pruned objects in the background. Waiting for them here, rather than in Close(), lets
	// the deletes report progress, since a store answers no question while it closes.
	ticker := time.NewTicker(prunePollInterval)
	defer ticker.Stop()
	for {
		watermark := lake.GetDeletionWatermark()
		if watermark >= plan.DeletionTarget {
			return nil
		}
		if lake.GetDurableWatermark() == 0 {
			// The store has stopped; Close() returns why.
			return nil
		}
		progress.ReportProgress(max(watermark, keys.First)-keys.First, plan.DeletionTarget-keys.First)
		select {
		case <-ctx.Done():
			return fmt.Errorf("wait for the deletes of store %q: %w", plan.StoreName, ctx.Err())
		case <-ticker.C:
		}
	}
}
