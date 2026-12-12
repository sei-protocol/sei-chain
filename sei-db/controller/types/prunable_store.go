package types

// PrunableStore is a store the StorageGarbageCollector prunes.
type PrunableStore interface {
	// GetRollbackFloor returns the lowest block this store can restore to within rollbackWindow of its own
	// head, or 0 when it has nothing to restore from. It must never return a block above what the store can
	// restore to.
	GetRollbackFloor(rollbackWindow uint64) uint64

	// PruneHistory sets the block below which this store may drop data, and returns without waiting for the
	// deletion. A nil return means the block was recorded, not that the data is gone.
	PruneHistory(blockNumber uint64) error
}
