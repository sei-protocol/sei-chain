package sparselake

import (
	"context"
	"fmt"
	"slices"
)

// recoveredState is a store's state as recovered from the store's part of the bucket.
type recoveredState struct {
	// The store's repaired metadata, or a new store's metadata. The durable watermark is one above the highest key,
	// and never below the scheduled deletion watermark.
	metadata *storeMetadata

	// The keys at or above the scheduled deletion watermark, in ascending order.
	keys []uint64

	// The keys found below the scheduled deletion watermark, in ascending order.
	danglingKeys []uint64
}

// recoverState reads a store's metadata, finishes an interrupted rollback, and lists the store's keys. Every value file
// in the store's part of the bucket at or above the scheduled deletion watermark is one of the store's keys.
func recoverState(ctx context.Context, storeBucket *storeBucket) (*recoveredState, error) {
	metadata, found, err := loadStoreMetadata(ctx, storeBucket)
	if err != nil {
		return nil, fmt.Errorf("load metadata: %w", err)
	}
	if !found {
		return recoverNewState(ctx, storeBucket)
	}
	if err := finishRollback(ctx, storeBucket, metadata); err != nil {
		return nil, fmt.Errorf("finish interrupted rollback: %w", err)
	}

	allKeys, err := storeBucket.ListKeys(ctx)
	if err != nil {
		return nil, fmt.Errorf("list keys: %w", err)
	}
	// Keys below the scheduled deletion watermark have been scheduled for pruning.
	split, _ := slices.BinarySearch(allKeys, metadata.ScheduledDeletionWatermark())
	keysScheduledForPruning := allKeys[:split]
	readableKeys := allKeys[split:]

	// One above the highest readable key, or the scheduled deletion watermark if no key is readable.
	durableWatermark := metadata.ScheduledDeletionWatermark()
	if len(readableKeys) > 0 {
		durableWatermark = max(durableWatermark, readableKeys[len(readableKeys)-1]+1)
	}
	err = metadata.SetWatermarks(
		metadata.ScheduledDeletionWatermark(), metadata.DeletionWatermark(), durableWatermark)
	if err != nil {
		return nil, fmt.Errorf("record repaired durable watermark: %w", err)
	}
	return &recoveredState{
		metadata:     metadata,
		keys:         readableKeys,
		danglingKeys: keysScheduledForPruning,
	}, nil
}

// recoverNewState returns the state of a store without a metadata file.
func recoverNewState(ctx context.Context, storeBucket *storeBucket) (*recoveredState, error) {
	keys, err := storeBucket.ListKeys(ctx)
	if err != nil {
		return nil, fmt.Errorf("list keys: %w", err)
	}
	if len(keys) > 0 {
		return nil, fmt.Errorf("store is corrupt: it holds key %d but has no metadata file", keys[0])
	}
	return &recoveredState{metadata: newStoreMetadata()}, nil
}
