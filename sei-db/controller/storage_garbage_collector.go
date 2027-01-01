package controller

import (
	"context"
	"errors"
	"fmt"
	"math"
	"slices"
	"sync"
	"time"

	"github.com/sei-protocol/seilog"

	"github.com/sei-protocol/sei-chain/sei-db/config"
	controllertypes "github.com/sei-protocol/sei-chain/sei-db/controller/types"
)

var logger = seilog.NewLogger("db", "gc")

// GigaPrunableStores are the stores of a Giga node whose rollback floors the StorageGarbageCollector
// combines. Every store except the data lakes is also pruned. A nil store is one the node does not run.
type GigaPrunableStores struct {
	LiveStateStore       controllertypes.PrunableStore
	StateWAL             controllertypes.PrunableStore
	HistoricalStateStore controllertypes.PrunableStore
	ReceiptStore         controllertypes.PrunableStore
	BlockStore           controllertypes.PrunableStore
	HashVault            controllertypes.PrunableStore
	BlockDataLake        controllertypes.PrunableStore
	StateChangesDataLake controllertypes.PrunableStore
	AppHashDataLake      controllertypes.PrunableStore
}

// StorageGarbageCollector periodically sets how far back each store of a Giga node may drop its
// snapshots and history, based on the RollbackWindow and LookbackWindow settings.
type StorageGarbageCollector struct {
	config *config.StorageGarbageCollectorConfig
	stores GigaPrunableStores
	// runnableStores holds the non-nil stores, which together set the rollback floor.
	runnableStores []controllertypes.PrunableStore
	// Grants how far the local stores that read views use may be pruned, and reports views held too long.
	localViewReferenceCounter *ViewReferenceCounter
	ctx                       context.Context
	stopCh                    chan struct{}
	wg                        sync.WaitGroup
}

// NewStorageGarbageCollector starts a collector that prunes stores every cfg.PruneInterval until
// Close is called or ctx is cancelled.
func NewStorageGarbageCollector(
	ctx context.Context,
	cfg *config.StorageGarbageCollectorConfig,
	stores GigaPrunableStores,
	// Holds the local reservations of the open read views. The local historical state, receipt and block stores
	// are never pruned past what it grants.
	localViewReferenceCounter *ViewReferenceCounter,
) (*StorageGarbageCollector, error) {
	if ctx == nil {
		return nil, fmt.Errorf("context is required")
	}
	if localViewReferenceCounter == nil {
		return nil, fmt.Errorf("local view reference counter is required")
	}
	if err := cfg.Validate(); err != nil {
		return nil, fmt.Errorf("invalid storage garbage collector config: %w", err)
	}

	s := &StorageGarbageCollector{
		config:                    cfg,
		stores:                    stores,
		runnableStores:            stores.runnableStores(),
		localViewReferenceCounter: localViewReferenceCounter,
		ctx:                       ctx,
		stopCh:                    make(chan struct{}),
	}
	s.wg.Add(1)
	go s.run()
	return s, nil
}

// Close stops the run loop and waits for it to exit. Must be called exactly once.
func (s *StorageGarbageCollector) Close() error {
	close(s.stopCh)
	s.wg.Wait()
	return nil
}

func (s *StorageGarbageCollector) run() {
	defer s.wg.Done()

	ticker := time.NewTicker(s.config.PruneInterval)
	defer ticker.Stop()

	for {
		select {
		case <-s.stopCh:
			return
		case <-s.ctx.Done():
			return
		case <-ticker.C:
			if err := s.prune(); err != nil {
				logger.Error("prune cycle failed", "err", err)
			}
			s.reportStaleViews()
		}
	}
}

// runnableStores returns the non-nil stores.
func (g GigaPrunableStores) runnableStores() []controllertypes.PrunableStore {
	all := []controllertypes.PrunableStore{
		g.LiveStateStore, g.StateWAL, g.HistoricalStateStore, g.ReceiptStore, g.BlockStore, g.HashVault,
		g.BlockDataLake, g.StateChangesDataLake, g.AppHashDataLake,
	}
	return slices.DeleteFunc(all, func(store controllertypes.PrunableStore) bool { return store == nil })
}

// prune sets every store's pruning height. Each store deletes on its own schedule.
func (s *StorageGarbageCollector) prune() error {
	if len(s.runnableStores) == 0 {
		return nil
	}
	rollbackFloor := uint64(math.MaxUint64)
	for _, store := range s.runnableStores {
		rollbackFloor = min(rollbackFloor, store.GetRollbackFloor(s.config.RollbackWindow))
	}
	recordMetrics(rollbackFloor)

	cfg := s.config
	defaultLookback := cfg.LookbackWindow
	historicalStateHeight := pruneHeight(rollbackFloor, cfg.HistoricalStateLookbackWindow.Or(defaultLookback))
	receiptHeight := pruneHeight(rollbackFloor, cfg.ReceiptDBLookbackWindow.Or(defaultLookback))
	blockHeight := pruneHeight(rollbackFloor, cfg.BlockDBLookbackWindow.Or(defaultLookback))
	// Read views use these three stores, so open views can hold back their pruning.
	readViewPruneLimit := s.localViewReferenceCounter.RequestPrune(
		max(historicalStateHeight, receiptHeight, blockHeight))

	return errors.Join(
		setPruningHeight("LiveStateStore", s.stores.LiveStateStore, rollbackFloor),
		setPruningHeight("StateWAL", s.stores.StateWAL,
			pruneHeight(rollbackFloor, cfg.StateWALLookbackWindow.Or(defaultLookback))),
		setPruningHeight("HistoricalStateStore", s.stores.HistoricalStateStore,
			min(historicalStateHeight, readViewPruneLimit)),
		// ReceiptDB precedes BlockDB: the EVM RPC serves a receipt only together with its block.
		setPruningHeight("ReceiptDB", s.stores.ReceiptStore, min(receiptHeight, readViewPruneLimit)),
		setPruningHeight("BlockDB", s.stores.BlockStore, min(blockHeight, readViewPruneLimit)),
		setPruningHeight("AppHashVault", s.stores.HashVault,
			pruneHeight(rollbackFloor, cfg.AppHashVaultLookbackWindow.Or(defaultLookback))),
	)
}

// reportStaleViews logs every read view held longer than the stale threshold, and records how many there are and
// how old the oldest is.
func (s *StorageGarbageCollector) reportStaleViews() {
	staleViews := s.localViewReferenceCounter.GetStaleViews(time.Now())
	for _, view := range staleViews {
		logger.Warn("read view held longer than the stale threshold",
			"name", view.Name, "serial", view.Serial, "age", view.Age)
	}
	var oldestAge time.Duration
	if len(staleViews) > 0 {
		oldestAge = staleViews[0].Age
	}
	recordStaleViews(len(staleViews), oldestAge)
}

// setPruningHeight sets store's pruning height, doing nothing for a nil store or a height of 0.
func setPruningHeight(name string, store controllertypes.PrunableStore, pruneHeight uint64) error {
	if store == nil || pruneHeight == 0 {
		return nil
	}
	logger.Info("setting pruning height", "store", name, "pruneHeight", pruneHeight)
	if err := store.SetPruningHeight(pruneHeight); err != nil {
		return fmt.Errorf("failed to set %s pruning height to %d: %w", name, pruneHeight, err)
	}
	recordStorePruneHeight(name, pruneHeight)
	return nil
}

// pruneHeight returns rollbackFloor less lookbackWindow. It returns 0, keeping everything, when
// lookbackWindow is -1 (infinite retention) or reaches below genesis.
func pruneHeight(rollbackFloor uint64, lookbackWindow int64) uint64 {
	if lookbackWindow < 0 || rollbackFloor <= uint64(lookbackWindow) {
		return 0
	}
	return rollbackFloor - uint64(lookbackWindow)
}
