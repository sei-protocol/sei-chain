package littidx

import controllertypes "github.com/sei-protocol/sei-chain/sei-db/controller/types"

// littReceiptStore joins the shared prune cycle as a contiguous store: it holds every block from its
// retention floor up to its head, so any height in between can serve a rollback.
//
// Only the littidx backend participates. The pebble backend delegates to the state store, which
// prunes on its own KeepRecent schedule.
var _ controllertypes.PrunableStore = (*littReceiptStore)(nil)

// ExternalPruning reports config.ExternalPruning, the value runsLocalPruner consults before starting
// the KeepRecent pruner. It is fixed at construction, and false for a store running without a collector.
func (s *littReceiptStore) ExternalPruning() bool {
	return s.externalPruning
}

// PruneHistory sets the block the collector pruner advances the retention floor to, and returns without
// waiting for it. A block at or below one already set is a no-op. Reads below the floor return
// not-found once the pruner has advanced it (see pruneBlocksBelow).
func (s *littReceiptStore) PruneHistory(blockNumber uint64) error {
	for {
		current := s.pruneBelow.Load()
		if blockNumber <= current {
			return nil
		}
		if s.pruneBelow.CompareAndSwap(current, blockNumber) {
			break
		}
	}
	select {
	case s.pruneRequested <- struct{}{}:
	default: // a signal is already pending, and the pruner reads pruneBelow when it takes it
	}
	return nil
}

// startCollectorPruning starts the pruner that applies each block PruneHistory sets. A block set
// before Close is applied before the pruner exits.
func (s *littReceiptStore) startCollectorPruning() {
	s.backgroundWg.Add(1)
	go func() {
		defer s.backgroundWg.Done()
		for {
			select {
			case <-s.pruneRequested:
				s.applyPruneRequest()
			case <-s.stopBackground:
				select {
				case <-s.pruneRequested:
					s.applyPruneRequest()
				default:
				}
				return
			}
		}
	}()
}

// applyPruneRequest prunes below the block PruneHistory last set.
func (s *littReceiptStore) applyPruneRequest() {
	cutoff := s.pruneBelow.Load()
	if err := s.pruneBlocksBelow(cutoff); err != nil {
		logger.Error("failed to prune littdb receipt store", "before-block", cutoff, "err", err)
	}
}

// GetRollbackFloor returns head - rollbackWindow, measured against this store's own head. It returns
// 0 — nothing here is eligible for pruning — when the window is deeper than the whole history, which
// includes a store that has written nothing, or when the head cannot be read.
func (s *littReceiptStore) GetRollbackFloor(rollbackWindow uint64) uint64 {
	head, err := s.GetLatestBlock()
	if err != nil || head <= rollbackWindow {
		return 0
	}
	return head - rollbackWindow
}

// GetLatestBlock returns the newest block whose receipts have been written, or 0 when none have.
func (s *littReceiptStore) GetLatestBlock() (uint64, error) {
	latest := s.latestVersion.Load()
	if latest <= 0 {
		return 0, nil
	}
	return uint64(latest), nil //nolint:gosec // guarded non-negative above
}
