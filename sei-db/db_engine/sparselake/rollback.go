package sparselake

import (
	"context"
	"errors"
	"fmt"

	"github.com/sei-protocol/sei-chain/sei-db/db_engine/seqlake/lakecommon"
)

// Deletes every key at or above rollbackWatermark from the store named storeName in the bucket the provided config
// names. The store must not be open while it runs. Once recorded, a rollback takes effect even if it is interrupted:
// the next call or the next open of the store finishes it.
func RollBackSparseDataLake(
	ctx context.Context,
	// Names the store within the bucket. Must match ^[a-zA-Z0-9_-]+$.
	storeName string,
	config SparseDataLakeConfig,
	// Every key strictly less than this watermark is kept.
	rollbackWatermark uint64,
) (err error) {
	if !lakecommon.StoreNameRegex.MatchString(storeName) {
		return fmt.Errorf("invalid store name %q, must match %s", storeName, lakecommon.StoreNameRegex)
	}

	bucket, err := openBucket(ctx, config)
	if err != nil {
		return fmt.Errorf("open the bucket of store %q: %w", storeName, err)
	}
	defer func() {
		if closeErr := bucket.Close(); closeErr != nil {
			err = errors.Join(err, fmt.Errorf("close bucket: %w", closeErr))
		}
	}()
	storeBucket := newStoreBucket(bucket, storeName)
	metadata, found, err := loadStoreMetadata(ctx, storeBucket)
	if err != nil {
		return fmt.Errorf("load metadata of store %q: %w", storeName, err)
	}
	if !found {
		// A store that has never been written holds nothing to roll back.
		return nil
	}

	if err := finishRollback(ctx, storeBucket, metadata); err != nil {
		return fmt.Errorf("finish interrupted rollback of store %q: %w", storeName, err)
	}
	if err := metadata.StartRollback(rollbackWatermark); err != nil {
		return fmt.Errorf("record rollback of store %q: %w", storeName, err)
	}
	if err := storeBucket.WriteMetadata(ctx, metadata.Serialize()); err != nil {
		return fmt.Errorf("write rollback of store %q: %w", storeName, err)
	}
	if err := finishRollback(ctx, storeBucket, metadata); err != nil {
		return fmt.Errorf("roll back store %q: %w", storeName, err)
	}
	return nil
}

// Completes the rollback the provided metadata records, if one is in progress: it deletes every key at or above the
// rollback watermark and records the rollback as finished.
func finishRollback(ctx context.Context, storeBucket *storeBucket, metadata *storeMetadata) error {
	if !metadata.RollbackInProgress() {
		return nil
	}
	keys, err := storeBucket.ListKeys(ctx)
	if err != nil {
		return fmt.Errorf("list keys: %w", err)
	}
	// One above the highest key left, or 0 if none is left.
	var remainingEnd uint64
	for _, key := range keys {
		if key < metadata.RollbackWatermark() {
			remainingEnd = key + 1
			continue
		}
		if err := storeBucket.Delete(ctx, key); err != nil {
			return fmt.Errorf("delete key %d at or above %d: %w", key, metadata.RollbackWatermark(), err)
		}
	}
	if err := metadata.FinishRollback(remainingEnd); err != nil {
		return fmt.Errorf("record finished rollback: %w", err)
	}
	if err := storeBucket.WriteMetadata(ctx, metadata.Serialize()); err != nil {
		return fmt.Errorf("write metadata: %w", err)
	}
	return nil
}
