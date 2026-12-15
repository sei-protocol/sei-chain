package lakeops

import (
	"context"
	"fmt"
	"math"

	"github.com/sei-protocol/sei-chain/sei-db/db_engine/seqlake"
	"github.com/sei-protocol/sei-chain/sei-tendermint/libs/utils"
)

// RollbackPlan is what RollBackStore removes from one store.
type RollbackPlan struct {
	// The name of the store rolled back.
	StoreName string

	// The store's lowest and highest key, or None while it holds none.
	Keys utils.Option[KeyRun]

	// The highest key the caller asked to keep.
	Key uint64

	// The first key the rollback removes: the first key of the batch after Key, or of the batch holding it if Key
	// is not the last key of its batch. math.MaxUint64 when Key is at or above the highest key.
	FirstRemoved uint64
}

// RemovesAnything reports whether the rollback removes any key.
func (p RollbackPlan) RemovesAnything() bool {
	keys, ok := p.Keys.Get()
	return ok && p.FirstRemoved <= keys.Last
}

// EmptiesStore reports whether the rollback removes every key of the store.
func (p RollbackPlan) EmptiesStore() bool {
	keys, ok := p.Keys.Get()
	return ok && p.FirstRemoved <= keys.First
}

// Returns what rolling the store named storeName back to the provided key removes: every key from the start of the
// batch holding the key after it up, or nothing when the provided key is at or above the highest key. That keeps the
// provided key when it is the last key of its batch, and otherwise removes the keys of its batch too.
func PlanStoreRollback(
	ctx context.Context,
	config seqlake.DataLakeConfig,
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
	// Keeping the highest key keeps every key.
	firstRemoved := uint64(math.MaxUint64)
	if keys, ok := storeRange.Keys.Get(); ok && key < keys.Last {
		firstRemoved, err = batchStart(ctx, config, storeName, key+1)
		if err != nil {
			return RollbackPlan{}, fmt.Errorf("find the batch holding key %d: %w", key+1, err)
		}
	}
	return RollbackPlan{
		StoreName:    storeName,
		Keys:         storeRange.Keys,
		Key:          key,
		FirstRemoved: firstRemoved,
	}, nil
}

// RollBackStore removes every key from plan's first removed key up, deleting their objects, and deletes the objects a
// crash or an interrupted rollback left at or above the store's durable watermark. Nothing else may use the store
// meanwhile. If interrupted, calling it again or the store's next open finishes deleting.
func RollBackStore(ctx context.Context, config seqlake.DataLakeConfig, plan RollbackPlan) error {
	if err := seqlake.RollBackDataLake(ctx, plan.StoreName, config, plan.FirstRemoved); err != nil {
		return fmt.Errorf("roll back store %q: %w", plan.StoreName, err)
	}
	return nil
}
