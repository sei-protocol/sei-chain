package seqlake

import (
	"context"
	"errors"
	"fmt"

	"github.com/sei-protocol/sei-chain/sei-db/db_engine/seqlake/lakecommon"
)

// Deletes every key from the start of the batch holding rollbackWatermark up from the store named storeName in the
// bucket the provided config names, for writing different values there after a fork. A rollbackWatermark above every
// key deletes nothing. It deletes durable keys, so a concurrent reader of the store may fail. The store must not be
// open while it runs. Once its metadata write lands, the rollback takes effect even if it is interrupted: the next
// open of the store finishes deleting.
func RollBackDataLake(
	ctx context.Context,
	// Names the store within the bucket. Must match ^[a-zA-Z0-9_-]+$.
	storeName string,
	config DataLakeConfig,
	// Every key below the start of the batch holding this key is kept.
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
	reader := newBucketReader(ctx, storeBucket, config)
	defer reader.Close()
	metrics, err := newDataLakeMetrics(storeName)
	if err != nil {
		return fmt.Errorf("create the metrics of store %q: %w", storeName, err)
	}
	writer := newBucketWriter(ctx, storeBucket, config, metrics)
	defer writer.Close()

	metadata, found, err := loadStoreMetadata(ctx, reader)
	if err != nil {
		return fmt.Errorf("load metadata of store %q: %w", storeName, err)
	}
	if found {
		rolledBack := rolledBackMetadata(metadata, rollbackWatermark)
		if !rolledBack.SameContent(metadata) {
			rolledBack = rolledBack.WithSequenceNumber(metadata.SequenceNumber() + 1)
			if err := writer.WriteMetadata(rolledBack.Serialize()).Wait(); err != nil {
				return fmt.Errorf("write the rollback of store %q: %w", storeName, err)
			}
		}
		metadata = rolledBack
	}
	if err := sweepObjectsFrom(ctx, reader, writer, metadata.DurableWatermark()); err != nil {
		return fmt.Errorf("roll back store %q: %w", storeName, err)
	}
	return nil
}

// Returns the provided metadata with every key from the start of the batch holding rollbackWatermark up removed: the
// watermarks lowered to that key if they are above it, and the history trimmed to the keys that remain.
// Metadata with no key at or above rollbackWatermark is returned unchanged.
func rolledBackMetadata(metadata storeMetadata, rollbackWatermark uint64) storeMetadata {
	if rollbackWatermark >= metadata.DurableWatermark() {
		return metadata
	}
	newEnd := rollbackWatermark
	if batch, ok := metadata.History().BatchOf(rollbackWatermark); ok {
		newEnd = batch.First
	}
	deletionWatermark := min(metadata.DeletionWatermark(), newEnd)
	// newEnd starts a batch or lies below every batch, so no batch below it is partial.
	return newStoreMetadata(
		min(metadata.ScheduledDeletionWatermark(), newEnd),
		deletionWatermark,
		newEnd,
		0,
		metadata.History().TrimmedTo(deletionWatermark, newEnd),
	).WithSequenceNumber(metadata.SequenceNumber())
}
