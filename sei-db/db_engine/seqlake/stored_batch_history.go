package seqlake

import (
	"context"
	"errors"
	"fmt"

	"github.com/sei-protocol/sei-chain/sei-db/db_engine/seqlake/lakecommon"
)

// A store's batch size history as its metadata records it, which tells which batch, and so which object, holds each
// key. Tooling that inspects a bucket directly uses it; readers of the store's values do not need it.
type BatchHistory struct {
	// The recorded history.
	history batchHistory
}

// Reads the batch size history of the store named storeName in the bucket the provided config names.
func ReadBatchHistory(
	ctx context.Context,
	// Names the store within the bucket. Must match ^[a-zA-Z0-9_-]+$.
	storeName string,
	config DataLakeConfig,
) (
	history BatchHistory,
	// False if the store has no metadata object.
	found bool,
	err error,
) {
	if !lakecommon.StoreNameRegex.MatchString(storeName) {
		return BatchHistory{}, false,
			fmt.Errorf("invalid store name %q, must match %s", storeName, lakecommon.StoreNameRegex)
	}
	bucket, err := openBucket(ctx, config)
	if err != nil {
		return BatchHistory{}, false, fmt.Errorf("open the bucket of store %q: %w", storeName, err)
	}
	defer func() {
		if closeErr := bucket.Close(); closeErr != nil {
			err = errors.Join(err, fmt.Errorf("close bucket: %w", closeErr))
		}
	}()
	reader := newBucketReader(ctx, newStoreBucket(bucket, storeName), config)
	defer reader.Close()

	metadata, found, err := loadStoreMetadata(ctx, reader)
	if err != nil {
		return BatchHistory{}, false, fmt.Errorf("read store %q: %w", storeName, err)
	}
	if !found {
		return BatchHistory{}, false, nil
	}
	return BatchHistory{history: metadata.History()}, true, nil
}

// Returns the first and last keys of the batch that holds the provided key, or would hold it once written.
func (h BatchHistory) BatchOf(key uint64) (
	first uint64,
	last uint64,
	// False if the history covers no batch holding the key.
	ok bool,
) {
	batch, ok := h.history.BatchOf(key)
	return batch.First, batch.Last, ok
}

// Returns the batch size the store last recorded.
func (h BatchHistory) BatchSize() (
	size uint64,
	// False if the store has recorded no batch.
	ok bool,
) {
	return h.history.LastBatchSize()
}
