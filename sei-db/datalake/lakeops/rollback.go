package lakeops

import (
	"context"
	"fmt"

	"github.com/sei-protocol/sei-chain/sei-db/db_engine/cdkdatalake"
)

// RollbackPlan is what RollBackStore removes from one store.
type RollbackPlan struct {
	// The name of the store rolled back.
	StoreName string

	// Whether the store allows gaps between its keys.
	GapsAllowed bool

	// Whether the store holds any key.
	NonEmpty bool

	// The store's lowest key. Meaningless unless NonEmpty is true.
	First uint64

	// The store's highest key. Meaningless unless NonEmpty is true.
	Highest uint64

	// The highest key kept.
	Key uint64
}

// RemovesAnything reports whether the rollback removes any key.
func (p RollbackPlan) RemovesAnything() bool {
	return p.NonEmpty && p.Key < p.Highest
}

// EmptiesStore reports whether the rollback removes every key of the store.
func (p RollbackPlan) EmptiesStore() bool {
	return p.RemovesAnything() && p.Key < p.First
}

// PlanStoreRollback returns what rolling the store named storeName back to key removes: key is the highest key kept,
// and every key above it is removed.
func PlanStoreRollback(
	ctx context.Context,
	config cdkdatalake.DataLakeConfig,
	storeName string,
	key uint64,
) (RollbackPlan, error) {
	storeRange, err := ReadStoreRange(ctx, config, storeName)
	if err != nil {
		return RollbackPlan{}, err
	}
	if !storeRange.Found {
		return RollbackPlan{}, fmt.Errorf("the bucket holds no store named %q", storeName)
	}
	return RollbackPlan{
		StoreName:   storeName,
		GapsAllowed: storeRange.GapsAllowed,
		NonEmpty:    storeRange.NonEmpty,
		First:       storeRange.First,
		Highest:     storeRange.Highest,
		Key:         key,
	}, nil
}

// RollBackStore removes every key of plan's store above plan's key. Nothing else may write the store meanwhile. If
// interrupted, calling it again or the store's next open finishes the rollback.
func RollBackStore(ctx context.Context, config cdkdatalake.DataLakeConfig, plan RollbackPlan) error {
	if !plan.RemovesAnything() {
		return nil
	}
	// The rollback keeps every key strictly below its watermark.
	watermark := plan.Key + 1
	err := cdkdatalake.RollBackCDKDataLake(ctx, plan.StoreName, plan.GapsAllowed, config, watermark)
	if err != nil {
		return fmt.Errorf("roll back store %q: %w", plan.StoreName, err)
	}
	return nil
}
