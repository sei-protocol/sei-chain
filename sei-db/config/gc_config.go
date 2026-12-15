package config

import (
	"fmt"
	"maps"
	"slices"
	"time"

	controllertypes "github.com/sei-protocol/sei-chain/sei-db/controller/types"
	"github.com/sei-protocol/sei-chain/sei-tendermint/libs/utils"
)

// StorageGarbageCollectorConfig configures a StorageGarbageCollector.
//
// With F = LatestBlock - RollbackWindow - W, where W is a store's lookback window (see LookbackWindowFor),
// storage garbage collection guarantees the following invariants for each store:
//
//  1. Garbage collection will not delete any data that is necessary to roll back to any block
//     between LatestBlock and (LatestBlock - RollbackWindow), inclusive.
//  2. Garbage collection will not delete data at or after F. This ensures that even if the system
//     rolls back to block (LatestBlock - RollbackWindow), it is still possible to read any of the
//     W blocks below that point.
//  3. Garbage collection will eventually delete data older than F.
//
// A lookback window of -1 puts F at genesis, so no history is ever deleted.
type StorageGarbageCollectorConfig struct {
	// RollbackWindow is how many blocks behind head the system must remain able to roll back to.
	//
	// 0 waives the guarantee: each store then reports its own head as the earliest height a
	// rollback may target, or its newest snapshot if it keeps snapshots.
	RollbackWindow uint64

	// LookbackWindow is how much queryable history is kept below the rollback window, in blocks.
	// It is extra on top of RollbackWindow rather than a total that includes it, so at least
	// LookbackWindow blocks stay readable below wherever a rollback lands.
	//
	// -1 means infinite: history is never pruned, though snapshots below the rollback floor are
	// still reclaimed. Every other value is a block count and must be >= 0.
	LookbackWindow int64

	// BlockDBLookbackWindow replaces LookbackWindow for the block store.
	BlockDBLookbackWindow utils.Option[int64]

	// ReceiptDBLookbackWindow replaces LookbackWindow for the receipt store. GigaStorageConfig refuses one
	// that keeps more history than the block store.
	ReceiptDBLookbackWindow utils.Option[int64]

	// StateWALLookbackWindow replaces LookbackWindow for the state WAL.
	StateWALLookbackWindow utils.Option[int64]

	// HistoricalStateLookbackWindow replaces LookbackWindow for the historical state store.
	HistoricalStateLookbackWindow utils.Option[int64]

	// AppHashVaultLookbackWindow replaces LookbackWindow for the app hash vault.
	AppHashVaultLookbackWindow utils.Option[int64]

	// PruneInterval is how often the collector runs a prune cycle. Must be > 0.
	PruneInterval time.Duration
}

// DefaultStorageGarbageCollectorConfig returns the default collector config.
func DefaultStorageGarbageCollectorConfig() *StorageGarbageCollectorConfig {
	return &StorageGarbageCollectorConfig{
		RollbackWindow: 1_000,
		LookbackWindow: 12 * 60 * 60 * 100, // 12 hours at 100 blocks/s
		PruneInterval:  5 * time.Minute,
	}
}

// LookbackWindowFor returns the lookback window of the store named store: its override when one is set,
// LookbackWindow otherwise.
func (c *StorageGarbageCollectorConfig) LookbackWindowFor(store string) int64 {
	return c.lookbackWindowOverrides()[store].Or(c.LookbackWindow)
}

// Validate checks that required fields are set to usable values. Every lookback window must be >= 0, or
// -1 for infinite retention.
func (c *StorageGarbageCollectorConfig) Validate() error {
	if c == nil {
		return fmt.Errorf("config is required")
	}
	if c.PruneInterval <= 0 {
		return fmt.Errorf("prune interval must be greater than 0")
	}
	if c.LookbackWindow < -1 {
		return fmt.Errorf("lookback window must be >= 0, or -1 for infinite retention (got %d)", c.LookbackWindow)
	}
	overrides := c.lookbackWindowOverrides()
	for _, store := range slices.Sorted(maps.Keys(overrides)) {
		if window, ok := overrides[store].Get(); ok && window < -1 {
			return fmt.Errorf("%s lookback window must be >= 0, or -1 for infinite retention (got %d)",
				store, window)
		}
	}
	return nil
}

// lookbackWindowOverrides maps each store that can take a lookback window override to its override.
func (c *StorageGarbageCollectorConfig) lookbackWindowOverrides() map[string]utils.Option[int64] {
	return map[string]utils.Option[int64]{
		controllertypes.BlockDBStoreName:         c.BlockDBLookbackWindow,
		controllertypes.ReceiptDBStoreName:       c.ReceiptDBLookbackWindow,
		controllertypes.StateWALStoreName:        c.StateWALLookbackWindow,
		controllertypes.HistoricalStateStoreName: c.HistoricalStateLookbackWindow,
		controllertypes.AppHashVaultStoreName:    c.AppHashVaultLookbackWindow,
	}
}
