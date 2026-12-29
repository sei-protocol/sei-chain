package seqlake

import (
	"context"
	"errors"
	"fmt"

	"github.com/sei-protocol/sei-chain/sei-db/db_engine/seqlake/lakecommon"
)

// Rolls back the store named storeName in the bucket the provided config names to the start of the batch holding
// rollbackWatermark, leaving it as if no key from there up had ever been written. Below that point, the store keeps the
// keys whose batch files remain, which may include pruned keys. A rollbackWatermark above every key rolls nothing back.
// The store must not be open, and no reader of it may be in use, while it runs. After an interruption, run it again.
func RollBackDataLake(
	ctx context.Context,
	// Names the store within the bucket. Must match ^[a-zA-Z0-9_-]+$.
	storeName string,
	config DataLakeConfig,
	// Every key below the start of the batch holding this key may be kept.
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
		if err := sweepFilesFrom(ctx, storeBucket, 0); err != nil {
			return fmt.Errorf("roll back store %q: %w", storeName, err)
		}
		return nil
	}

	names, err := storeBucket.ListFilesFrom(ctx, 0)
	if err != nil {
		return fmt.Errorf("list the batch files of store %q: %w", storeName, err)
	}
	present := make(map[string]struct{}, len(names))
	for _, name := range names {
		if _, err := parseBatchFileName(name); err != nil {
			return fmt.Errorf("refuse to roll back a store holding a file this package did not write: %w",
				err)
		}
		present[name] = struct{}{}
	}
	rolledBack, kept := rolledBackMetadata(metadata, rollbackWatermark, present)
	if !rolledBack.SameContent(metadata) {
		rolledBack = rolledBack.WithSequenceNumber(metadata.SequenceNumber() + 1)
		if err := storeBucket.WriteMetadata(ctx, rolledBack.Serialize()); err != nil {
			return fmt.Errorf("write the rollback of store %q: %w", storeName, err)
		}
	}
	for _, name := range names {
		if _, ok := kept[name]; ok {
			continue
		}
		if err := storeBucket.DeleteFile(ctx, name); err != nil {
			return fmt.Errorf("roll back store %q: delete batch file %s: %w", storeName, name, err)
		}
	}
	return nil
}

// Returns the provided metadata rolled back to rollbackWatermark, and the names of the batch files the store keeps. Its
// keys end at the first key of the batch holding rollbackWatermark, or where they already end if that is lower, and
// start at the first key of the unbroken run of batches ending there whose batch files are all present. Nothing is left
// pending deletion.
func rolledBackMetadata(
	metadata storeMetadata,
	rollbackWatermark uint64,
	// The names of the store's batch files.
	present map[string]struct{},
) (storeMetadata, map[string]struct{}) {
	end := metadata.DurableWatermark()
	partialBatchFileSize := metadata.PartialBatchFileSize()
	if rollbackWatermark < end {
		end = rollbackWatermark
		if batch, ok := metadata.History().BatchOf(rollbackWatermark); ok {
			end = batch.First
		}
		// end starts a batch or lies below every batch, so no batch below it is partial.
		partialBatchFileSize = 0
	}
	firstKey, kept := keptBatchFiles(metadata.History(), end, present)
	return newStoreMetadata(
		firstKey,
		firstKey,
		end,
		partialBatchFileSize,
		metadata.History().TrimmedTo(firstKey, end),
	).WithSequenceNumber(metadata.SequenceNumber()), kept
}

// Returns the batches the store keeps after a rollback that ends its keys at the provided key: the unbroken run of
// batches ending there whose batch files are all present. Also returns the run's first key, which is end if the run is
// empty.
func keptBatchFiles(
	history BatchHistory,
	// One above the last key kept. Starts a batch, or lies below every batch.
	end uint64,
	// The names of the store's batch files.
	present map[string]struct{},
) (firstKey uint64, kept map[string]struct{}) {
	kept = make(map[string]struct{})
	firstKey = end
	for firstKey > 0 {
		batch, ok := history.BatchOf(firstKey - 1)
		if !ok {
			break
		}
		if _, ok := present[batch.FileName()]; !ok {
			break
		}
		kept[batch.FileName()] = struct{}{}
		firstKey = batch.First
	}
	return firstKey, kept
}
