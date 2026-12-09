package lakeops

import (
	"context"
	"fmt"

	"github.com/sei-protocol/sei-chain/sei-db/common/threading"

	"github.com/sei-protocol/sei-chain/sei-db/db_engine/cdkdatalake"
	"github.com/sei-protocol/sei-chain/sei-tendermint/libs/utils"
)

// RollbackPlan is what RollBackStore removes from one store.
type RollbackPlan struct {
	// The name of the store rolled back.
	StoreName string

	// Whether the store allows gaps between its keys.
	GapsAllowed bool

	// The store's lowest and highest key, or None while it holds none.
	Keys utils.Option[KeyRun]

	// The highest key kept.
	Key uint64
}

// RemovesAnything reports whether the rollback removes any key.
func (p RollbackPlan) RemovesAnything() bool {
	keys, ok := p.Keys.Get()
	return ok && p.Key < keys.Last
}

// EmptiesStore reports whether the rollback removes every key of the store.
func (p RollbackPlan) EmptiesStore() bool {
	keys, ok := p.Keys.Get()
	return ok && p.Key < keys.First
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
		Keys:        storeRange.Keys,
		Key:         key,
	}, nil
}

// RollBackStore finishes any interrupted rollback of plan's store, then removes every key above plan's key. Nothing
// else may write the store meanwhile. If interrupted, calling it again or the store's next open finishes the rollback.
func RollBackStore(ctx context.Context, config cdkdatalake.DataLakeConfig, plan RollbackPlan) error {
	if !plan.RemovesAnything() {
		// Opening the store as its writer finishes an interrupted rollback, as when a node opens the store.
		lake, err := cdkdatalake.NewCDKDataLake(
			ctx, plan.StoreName, plan.GapsAllowed, config, utils.None[threading.Pool]())
		if err != nil {
			return fmt.Errorf("open store %q for writing: %w", plan.StoreName, err)
		}
		if err := lake.Close(); err != nil {
			return fmt.Errorf("close store %q: %w", plan.StoreName, err)
		}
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
