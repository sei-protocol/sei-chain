package seqlake

import (
	"context"
	"errors"
	"fmt"

	"github.com/sei-protocol/sei-chain/sei-db/db_engine/seqlake/lakecommon"
)

// The keys a rollback leaves in a store, and the batch files it changes to leave them.
type rollbackPlan struct {
	// The store's first key, which the rollback leaves in place.
	firstKey uint64

	// One above the highest key the rollback keeps.
	end uint64

	// The batch holding the key below end, when end lies inside that batch.
	partialBatch BatchDescriptor

	// Whether end lies inside partialBatch, whose batch file is then rewritten to hold only the keys below end.
	hasPartialBatch bool

	// The batch files whose first key is below firstKey.
	prunedFiles []string

	// The batch files whose first key is at or above end.
	discardedFiles []string
}

// Rolls back a store, removing every key at or above the rollback watermark. A crashed rollback is finished by
// applying it again.
//
// A rollback is not safe for concurrent readers. Block access to a publicly readable data lake with a firewall or
// other means until the rollback finishes. A reader that runs during a rollback cannot disrupt it, but the reader's
// own behavior is undefined.
func RollBackDataLake(
	ctx context.Context,
	// Names the store within the bucket. Must match ^[a-zA-Z0-9_-]+$.
	storeName string,
	// Names the bucket holding the store.
	config DataLakeConfig,
	// Every key below it is kept, and every key at or above it is removed. Must not be below the store's
	// first key. At or above every key, nothing is rolled back.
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
		if err := requireNoBatchFiles(ctx, storeBucket); err != nil {
			return fmt.Errorf("roll back store %q: %w", storeName, err)
		}
		return nil
	}

	names, err := storeBucket.ListFilesFrom(ctx, 0)
	if err != nil {
		return fmt.Errorf("list the batch files of store %q: %w", storeName, err)
	}
	plan, err := planRollback(metadata, rollbackWatermark, names)
	if err != nil {
		return fmt.Errorf("roll back store %q: %w", storeName, err)
	}
	// The pruned batch files go first, so that none is left below the deletion watermark the new metadata records,
	// where nothing would ever delete it.
	if err := deleteBatchFiles(ctx, storeBucket, plan.prunedFiles); err != nil {
		return fmt.Errorf("roll back store %q: delete the pruned batch files: %w", storeName, err)
	}
	// The partial batch file is rewritten before the metadata is written, so that the metadata records its size.
	var partialBatchFileSize uint64
	if plan.hasPartialBatch {
		partialBatchFileSize, err = shortenPartialBatch(ctx, storeBucket, config, plan.partialBatch, plan.end)
		if err != nil {
			return fmt.Errorf("roll back store %q: %w", storeName, err)
		}
	}
	if err := writeRolledBackMetadata(ctx, storeBucket, metadata, plan, partialBatchFileSize); err != nil {
		return fmt.Errorf("roll back store %q: %w", storeName, err)
	}
	if err := deleteBatchFiles(ctx, storeBucket, plan.discardedFiles); err != nil {
		return fmt.Errorf("roll back store %q: delete the rolled back batch files: %w", storeName, err)
	}
	return nil
}

// Returns what rolling back a store with the provided metadata and batch files to rollbackWatermark does. Errors if
// rollbackWatermark is below the store's first key, or if the batch files of the keys the rollback keeps are not
// exactly the store's batches.
func planRollback(
	metadata storeMetadata,
	rollbackWatermark uint64,
	// The names of the store's batch files.
	names []string,
) (rollbackPlan, error) {
	firstKey := metadata.ScheduledDeletionWatermark()
	if rollbackWatermark < firstKey {
		return rollbackPlan{}, fmt.Errorf("rollback watermark %d is below the store's first key %d",
			rollbackWatermark, firstKey)
	}
	plan := rollbackPlan{
		firstKey: firstKey,
		end:      min(rollbackWatermark, metadata.DurableWatermark()),
	}
	history := metadata.History()
	kept := make(map[string]struct{})
	for _, name := range names {
		batch, err := parseBatchFileName(name)
		if err != nil {
			return rollbackPlan{}, fmt.Errorf(
				"refuse to roll back a store holding a file this package did not write: %w", err)
		}
		switch {
		case batch.First < firstKey:
			plan.prunedFiles = append(plan.prunedFiles, name)
		case batch.First >= plan.end:
			plan.discardedFiles = append(plan.discardedFiles, name)
		default:
			if expected, ok := history.BatchOf(batch.First); !ok || expected != batch {
				return rollbackPlan{}, fmt.Errorf(
					"the store holds batch file %s, which is not one of its batches", name)
			}
			kept[name] = struct{}{}
		}
	}

	for key := firstKey; key < plan.end; {
		batch, ok := history.BatchOf(key)
		if !ok {
			return rollbackPlan{}, fmt.Errorf(
				"the store's batch size history covers no batch holding key %d", key)
		}
		if _, ok := kept[batch.FileName()]; !ok {
			return rollbackPlan{}, fmt.Errorf(
				"the store has a gap: batch file %s is missing; a rollback to key %d leaves it out",
				batch.FileName(), batch.First)
		}
		if batch.Last >= plan.end {
			plan.partialBatch = batch
			plan.hasPartialBatch = true
		}
		key = batch.End()
	}
	return plan, nil
}

// Deletes the batch files with the provided names.
func deleteBatchFiles(ctx context.Context, storeBucket *storeBucket, names []string) error {
	for _, name := range names {
		if err := storeBucket.DeleteFile(ctx, name); err != nil {
			return fmt.Errorf("delete batch file %s: %w", name, err)
		}
	}
	return nil
}

// Rewrites the batch file of the provided batch to hold only its keys below end, keeping their stored bytes and the
// file's compression, and returns the size of the new batch file.
func shortenPartialBatch(
	ctx context.Context,
	storeBucket *storeBucket,
	config DataLakeConfig,
	batch BatchDescriptor,
	// One above the last key kept. Lies inside the batch, above its first key.
	end uint64,
) (uint64, error) {
	reader, found, err := openBatchFileReader(ctx, storeBucket, config, batch, batch.First)
	if err != nil {
		return 0, fmt.Errorf("open the partial batch %s: %w", batch.FileName(), err)
	}
	if !found {
		return 0, fmt.Errorf("the batch file of the partial batch %s is missing", batch.FileName())
	}
	// The batch file is only read, so closing it cannot lose anything.
	defer func() { _ = reader.Close() }()

	writer := openBatchFileWriter(ctx, storeBucket, batch, reader.Compression(), lakecommon.NewWriteResult(end))
	for reader.NextKey() < end {
		_, stored, _, err := reader.Next(ctx)
		if err != nil {
			writer.Abort(err)
			return 0, fmt.Errorf("read the partial batch %s: %w", batch.FileName(), err)
		}
		writer.WriteNextValue(stored)
	}
	size, err := writer.Close()
	if err != nil {
		return 0, fmt.Errorf("rewrite the partial batch %s: %w", batch.FileName(), err)
	}
	return size, nil
}

// Writes the metadata the provided plan leaves the store with, unless the store's metadata already records it.
func writeRolledBackMetadata(
	ctx context.Context,
	storeBucket *storeBucket,
	// The store's metadata before the rollback.
	metadata storeMetadata,
	plan rollbackPlan,
	// The size of the batch file of plan's partial batch, or 0 if it has none.
	partialBatchFileSize uint64,
) error {
	rolledBack := newStoreMetadata(
		plan.firstKey,
		plan.firstKey,
		plan.end,
		partialBatchFileSize,
		metadata.History().TrimmedTo(plan.firstKey, plan.end),
	)
	if rolledBack.SameContent(metadata) {
		return nil
	}
	if err := rolledBack.Validate(); err != nil {
		return fmt.Errorf("validate the rolled back metadata: %w", err)
	}
	rolledBack = rolledBack.WithSequenceNumber(metadata.SequenceNumber() + 1)
	if err := storeBucket.WriteMetadata(ctx, rolledBack.Serialize()); err != nil {
		return fmt.Errorf("write the rolled back metadata: %w", err)
	}
	return nil
}
