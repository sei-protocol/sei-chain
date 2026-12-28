package seqlake

import (
	"context"
	"fmt"
)

// Reads the store's current metadata to explain why the batch file holding the provided key, which a read expected to
// find, is missing.
func explainMissingBatchFile(
	ctx context.Context,
	reader *bucketReader,
	key uint64,
	// The sequence number of the metadata the read started from. Current metadata with a lower one means the
	// store's metadata went backwards.
	minSequenceNumber uint64,
) (
	// True if the key has been pruned since the read started.
	pruned bool,
	// Why the batch file is missing: the key was pruned or rolled back, or the store may be corrupt. Never nil.
	err error,
) {
	metadata, _, err := loadStoreMetadata(ctx, reader)
	if err != nil {
		return false, fmt.Errorf("read the metadata to explain the missing batch file of key %d: %w", key, err)
	}
	if metadata.SequenceNumber() < minSequenceNumber {
		return false, fmt.Errorf("the store's metadata went backwards, from write %d to write %d, while "+
			"explaining the missing batch file of key %d", minSequenceNumber, metadata.SequenceNumber(),
			key)
	}
	if key >= metadata.DurableWatermark() {
		return false, fmt.Errorf("key %d has been rolled back: the store's durable keys now end below key %d",
			key, metadata.DurableWatermark())
	}
	if key < metadata.ScheduledDeletionWatermark() {
		return true, fmt.Errorf("key %d has been pruned: the store now starts at key %d",
			key, metadata.ScheduledDeletionWatermark())
	}
	return false, fmt.Errorf("possible data corruption: the batch file holding key %d is missing, although the "+
		"store's metadata says keys %d up to %d are readable",
		key, metadata.ScheduledDeletionWatermark(), metadata.DurableWatermark())
}
