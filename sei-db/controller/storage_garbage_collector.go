package controller

import (
	"context"
	"errors"
	"fmt"
	"math"
	"strings"
	"sync"
	"time"

	controllertypes "github.com/sei-protocol/sei-chain/sei-db/controller/types"

	"github.com/sei-protocol/seilog"

	"github.com/sei-protocol/sei-chain/sei-db/config"
)

var logger = seilog.NewLogger("db", "gc")

// StorageGarbageCollector periodically prunes a set of PrunableStores which prune
// old snapshots/checkpoints and history data based on RollbackWindow and LookbackWindow setting.
type StorageGarbageCollector struct {
	config *config.StorageGarbageCollectorConfig
	stores []controllertypes.PrunableStore
	ctx    context.Context
	stopCh chan struct{}
	wg     sync.WaitGroup
}

// NewStorageGarbageCollector starts a collector that prunes stores every cfg.PruneInterval until
// Close is called or ctx is cancelled. Both ctx and cfg are required.
func NewStorageGarbageCollector(
	ctx context.Context,
	cfg *config.StorageGarbageCollectorConfig,
	stores []controllertypes.PrunableStore,
) (*StorageGarbageCollector, error) {
	if ctx == nil {
		return nil, fmt.Errorf("context is required")
	}
	if err := cfg.Validate(); err != nil {
		return nil, fmt.Errorf("invalid storage garbage collector config: %w", err)
	}

	s := &StorageGarbageCollector{
		config: cfg,
		stores: stores,
		ctx:    ctx,
		stopCh: make(chan struct{}),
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
			if err := prune(s.config, s.stores); err != nil {
				logger.Error("prune cycle failed", "err", err)
			}
		}
	}
}

// prune runs one prune cycle. Each cycle:
//
//  1. every store reports GetRollbackFloor(RollbackWindow)
//  2. snapshotCutLine = the minimum of those answers
//  3. each store's historyCutLine = snapshotCutLine - LookbackWindowFor(store), or 0 when that window
//     is -1
//  4. every store reporting ExternalPruning gets PruneSnapshots(snapshotCutLine), then
//     PruneHistory(its historyCutLine)
func prune(cfg *config.StorageGarbageCollectorConfig, stores []controllertypes.PrunableStore) error {
	if len(stores) == 0 {
		return nil
	}

	// Answers are positional so duplicate Name() values cannot mis-attribute one.
	decisions := make([]storeDecision, len(stores))
	snapshotCutLine := uint64(math.MaxUint64)
	for i, store := range stores {
		decisions[i].externalPruning = store.ExternalPruning()
		decisions[i].floor = store.GetRollbackFloor(cfg.RollbackWindow)
		snapshotCutLine = min(snapshotCutLine, decisions[i].floor)
	}
	for i, store := range stores {
		decisions[i].historyCutLine = getHistoryCutLine(snapshotCutLine, cfg.LookbackWindowFor(store.Name()))
	}

	logger.Info("pruning stores",
		"rollbackWindow", cfg.RollbackWindow,
		"lookbackWindow", cfg.LookbackWindow,
		"snapshotCutLine", snapshotCutLine,
		"historyCutLineByStore", describeHistoryCutLines(stores, decisions),
		"decisionByStore", describeDecisions(stores, decisions),
	)
	recordCycle(stores, decisions, snapshotCutLine)
	return pruneStores(stores, decisions, snapshotCutLine)
}

// pruneStores issues the cycle's deletions one store at a time, in store order: snapshots below
// snapshotHeight and each store's history below its own history cut line. A height of 0 is skipped,
// and a store that prunes itself is left alone.
func pruneStores(
	stores []controllertypes.PrunableStore,
	decisions []storeDecision,
	snapshotHeight uint64,
) error {
	// No history cut line is above snapshotHeight, so at 0 there is nothing to delete.
	if snapshotHeight == 0 {
		return nil
	}
	var errs error
	for i, store := range stores {
		if !decisions[i].externalPruning {
			continue
		}
		started := time.Now()
		err := pruneStore(store, snapshotHeight, decisions[i].historyCutLine)
		recordStorePrune(store, time.Since(started), err)
		errs = errors.Join(errs, err)
	}
	return errs
}

// pruneStore removes one store's snapshots below snapshotHeight and its history below historyHeight,
// skipping a height of 0. A failure to prune snapshots does not stop history from being pruned.
func pruneStore(store controllertypes.PrunableStore, snapshotHeight uint64, historyHeight uint64) error {
	var errs error
	if snapshotHeight > 0 {
		if err := store.PruneSnapshots(snapshotHeight); err != nil {
			errs = errors.Join(errs, fmt.Errorf("failed to prune %s snapshots below %d: %w",
				store.Name(), snapshotHeight, err))
		}
	}
	if historyHeight > 0 {
		if err := store.PruneHistory(historyHeight); err != nil {
			errs = errors.Join(errs, fmt.Errorf("failed to prune %s history below %d: %w",
				store.Name(), historyHeight, err))
		}
	}
	return errs
}

// storeDecision records what one store answered and the history cut line the cycle gave it.
type storeDecision struct {
	floor           uint64
	externalPruning bool
	historyCutLine  uint64
}

// describeDecisions renders one "name=floor" entry per store, in store order, for the prune log. A
// store that prunes itself is tagged selfPruned.
func describeDecisions(stores []controllertypes.PrunableStore, decisions []storeDecision) string {
	var sb strings.Builder
	for i, store := range stores {
		if i > 0 {
			sb.WriteString(" ")
		}
		if decisions[i].externalPruning {
			fmt.Fprintf(&sb, "%s=%d", store.Name(), decisions[i].floor)
			continue
		}
		fmt.Fprintf(&sb, "%s=%d(selfPruned)", store.Name(), decisions[i].floor)
	}
	return sb.String()
}

// describeHistoryCutLines renders one "name=historyCutLine" entry per store, in store order, for the
// prune log.
func describeHistoryCutLines(stores []controllertypes.PrunableStore, decisions []storeDecision) string {
	var sb strings.Builder
	for i, store := range stores {
		if i > 0 {
			sb.WriteString(" ")
		}
		fmt.Fprintf(&sb, "%s=%d", store.Name(), decisions[i].historyCutLine)
	}
	return sb.String()
}

// getHistoryCutLine returns the height history may be pruned below: snapshotCutLine less
// lookbackWindow. It returns 0 — keep everything — when lookbackWindow is -1 (infinite retention)
// or when the window reaches below genesis.
func getHistoryCutLine(snapshotCutLine uint64, lookbackWindow int64) uint64 {
	if lookbackWindow < 0 {
		return 0 // infinite retention
	}
	window := uint64(lookbackWindow)
	if snapshotCutLine <= window {
		return 0
	}
	return snapshotCutLine - window
}
