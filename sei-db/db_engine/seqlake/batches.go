package seqlake

import (
	"context"
	"errors"
	"fmt"
	"math"
	"slices"
	"sort"

	"github.com/sei-protocol/sei-chain/sei-db/db_engine/seqlake/lakecommon"
)

// BatchHistory maps each key of a store to the batch that holds it.
type BatchHistory struct {
	// The batch size changes, in strictly ascending order of start. Never modified in place, so copies of a history
	// share it safely.
	changes []BatchSizeChange
}

// BatchSizeChange records that the batches from start on hold batchSize keys each, until the next change.
type BatchSizeChange struct {
	// The first key of the first batch the change covers.
	start uint64

	// The number of keys each batch the change covers holds.
	batchSize uint64
}

// BatchDescriptor describes one batch of a store, which one object holds.
type BatchDescriptor struct {
	// The lowest key of the batch.
	First uint64

	// The highest key of the batch.
	Last uint64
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
	return metadata.History(), true, nil
}

// Returns the history made of the provided changes, which must be in strictly ascending order of start.
func newBatchHistory(changes []BatchSizeChange) BatchHistory {
	return BatchHistory{changes: changes}
}

// Changes returns the history's batch size changes in ascending order of start. The caller must not modify them.
func (h BatchHistory) Changes() []BatchSizeChange {
	return h.changes
}

// LastBatchSize returns the batch size of the last change, and false if the history has no change.
func (h BatchHistory) LastBatchSize() (uint64, bool) {
	if len(h.changes) == 0 {
		return 0, false
	}
	return h.changes[len(h.changes)-1].batchSize, true
}

// Returns the batch that holds the provided key, or would hold it once written, and false if the key lies below every
// change.
func (h BatchHistory) BatchOf(key uint64) (BatchDescriptor, bool) {
	// The number of changes starting at or below key.
	covering := sort.Search(len(h.changes), func(i int) bool { return h.changes[i].start > key })
	if covering == 0 {
		return BatchDescriptor{}, false
	}
	change := h.changes[covering-1]
	first := change.start + (key-change.start)/change.batchSize*change.batchSize
	return BatchDescriptor{First: first, Last: lastKeyOfBatch(first, change.batchSize)}, true
}

// Returns the history with batches of batchSize keys from the provided start key on, in place of every change at or
// above that key.
func (h BatchHistory) WithBatchSizeFrom(start uint64, batchSize uint64) BatchHistory {
	kept := sort.Search(len(h.changes), func(i int) bool { return h.changes[i].start >= start })
	changes := append(slices.Clone(h.changes[:kept]), BatchSizeChange{start: start, batchSize: batchSize})
	return BatchHistory{changes: changes}
}

// Returns the history with only the changes needed to find the batches of the keys in the provided range.
func (h BatchHistory) TrimmedTo(
	// The lowest key of the range.
	firstKey uint64,
	// One above the highest key of the range.
	endKey uint64,
) BatchHistory {
	kept := sort.Search(len(h.changes), func(i int) bool { return h.changes[i].start >= endKey })
	changes := h.changes[:kept]
	// The number of leading changes the next change also starts at or below firstKey.
	dropped := 0
	for dropped+1 < len(changes) && changes[dropped+1].start <= firstKey {
		dropped++
	}
	return BatchHistory{changes: changes[dropped:]}
}

// Returns an error unless the provided changes are a valid history: their starts strictly ascending and their batch
// sizes positive.
func validateBatchSizeChanges(changes []BatchSizeChange) error {
	for i, change := range changes {
		if change.batchSize == 0 {
			return fmt.Errorf("batch size change %d has batch size 0", i)
		}
		if i > 0 && change.start <= changes[i-1].start {
			return fmt.Errorf("batch size change %d starts at %d, not above the previous change's start %d",
				i, change.start, changes[i-1].start)
		}
	}
	return nil
}

// End returns one above the highest key of the batch.
func (b BatchDescriptor) End() uint64 {
	return b.Last + 1
}

// Len returns the number of keys in the batch.
func (b BatchDescriptor) Len() uint64 {
	return b.Last - b.First + 1
}

// ObjectName returns the name, within its store, of the object holding the batch: its key alone for a batch of one
// key, and otherwise its first and last keys joined by a hyphen.
func (b BatchDescriptor) ObjectName() string {
	if b.First == b.Last {
		return formatObjectNameKey(b.First)
	}
	return formatObjectNameKey(b.First) + "-" + formatObjectNameKey(b.Last)
}

// Returns the last key of a batch of the provided size starting at the provided first key, capped below
// math.MaxUint64, which is never a key.
func lastKeyOfBatch(first uint64, size uint64) uint64 {
	if size > math.MaxUint64-1-first {
		return math.MaxUint64 - 1
	}
	return first + size - 1
}
