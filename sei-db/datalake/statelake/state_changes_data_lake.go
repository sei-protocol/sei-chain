// Package statelake writes the state changes of each block to a data lake.
package statelake

import (
	"context"
	"fmt"

	controllertypes "github.com/sei-protocol/sei-chain/sei-db/controller/types"
	datalaketypes "github.com/sei-protocol/sei-chain/sei-db/datalake/types"
	"github.com/sei-protocol/sei-chain/sei-db/db_engine/cdkdatalake"
	"github.com/sei-protocol/sei-chain/sei-db/state_db/giga/types/mutation"
	"github.com/sei-protocol/sei-chain/sei-tendermint/libs/utils"
)

// StateChangesStoreName is the name of the state changes data lake store in its bucket.
const StateChangesStoreName = "state_changes"

var _ controllertypes.PrunableStore = (*StateChangesDataLake)(nil)

// StateChangesDataLake writes the mutations of each block to the state changes data lake store, keyed by block number.
// That data lake store never skips a block. Write() must not run concurrently with itself or Next().
type StateChangesDataLake struct {
	// The state changes data lake store.
	lake datalaketypes.DataLake

	// The next block the state changes data lake store takes. None while that data lake store is empty.
	next utils.Option[uint64]
}

// NewStateChangesDataLake opens the state changes data lake store in the configured bucket.
func NewStateChangesDataLake(ctx context.Context, config cdkdatalake.DataLakeConfig) (*StateChangesDataLake, error) {
	lake, err := cdkdatalake.NewCDKDataLake(ctx, StateChangesStoreName, false, config)
	if err != nil {
		return nil, fmt.Errorf("open store %q: %w", StateChangesStoreName, err)
	}
	next := utils.None[uint64]()
	if _, ok := lake.GetFirstKey(); ok {
		// Opening the data lake store makes every write it holds crash durable, so the durable watermark is one
		// above its highest block.
		next = utils.Some(lake.GetDurableWatermark())
	}
	return &StateChangesDataLake{lake: lake, next: next}, nil
}

// RollBackStateChangesDataLake deletes the top blocks of the state changes data lake store in the configured bucket,
// and leaves a store that does not exist alone. The store must not be open.
func RollBackStateChangesDataLake(
	ctx context.Context,
	config cdkdatalake.DataLakeConfig,
	// The state changes data lake store keeps no block above this one.
	highestBlockToKeep uint64,
) error {
	err := cdkdatalake.RollBackCDKDataLake(ctx, StateChangesStoreName, false, config, highestBlockToKeep+1)
	if err != nil {
		return fmt.Errorf("roll back store %q to block %d: %w", StateChangesStoreName, highestBlockToKeep, err)
	}
	return nil
}

// Write writes a block's mutations, which it does not retain. An empty state changes data lake store takes any block;
// after that, the block must be Next().
func (l *StateChangesDataLake) Write(ctx context.Context, block uint64, mutations []mutation.Mutation) error {
	serialized, err := mutation.SerializeMutations(mutations)
	if err != nil {
		return fmt.Errorf("serialize block %d for %q: %w", block, StateChangesStoreName, err)
	}
	if err := l.lake.Put(ctx, block, serialized); err != nil {
		return fmt.Errorf("write block %d to %q: %w", block, StateChangesStoreName, err)
	}
	l.next = utils.Some(block + 1)
	return nil
}

// Next returns the next block the state changes data lake store takes, or None while it holds no block.
func (l *StateChangesDataLake) Next() utils.Option[uint64] {
	return l.next
}

// DurableWatermark returns the lowest block whose write may not be crash durable yet. Every block below it is.
func (l *StateChangesDataLake) DurableWatermark() uint64 {
	return l.lake.GetDurableWatermark()
}

// Flush makes every accepted write crash durable.
func (l *StateChangesDataLake) Flush(ctx context.Context) error {
	if err := l.lake.Flush(ctx); err != nil {
		return fmt.Errorf("flush store %q: %w", StateChangesStoreName, err)
	}
	return nil
}

// Close makes every accepted write crash durable and closes the state changes data lake store. A later write fails.
func (l *StateChangesDataLake) Close() error {
	if err := l.lake.Close(); err != nil {
		return fmt.Errorf("close store %q: %w", StateChangesStoreName, err)
	}
	return nil
}

// Name returns the name of the state changes data lake store.
func (l *StateChangesDataLake) Name() string {
	return "StateChangesDataLake"
}

// ExternalPruning returns true: the state changes data lake store is pruned only when the collector asks.
func (l *StateChangesDataLake) ExternalPruning() bool {
	return true
}

// PruneHistory removes the blocks below blockNumber, but never the highest crash durable block. It does nothing when
// the store holds no crash durable block.
func (l *StateChangesDataLake) PruneHistory(blockNumber uint64) error {
	durableWatermark := l.lake.GetDurableWatermark()
	first, ok := l.lake.GetFirstKey()
	if !ok || durableWatermark == 0 {
		return nil
	}
	// PruneBelow() refuses a key above the highest one in the store, and a cut above the head must not empty it.
	cut := min(blockNumber, durableWatermark-1)
	if cut <= first {
		return nil
	}
	if err := l.lake.PruneBelow(context.Background(), cut); err != nil {
		return fmt.Errorf("prune store %q below block %d: %w", StateChangesStoreName, cut, err)
	}
	return nil
}

// PruneSnapshots does nothing: the state changes data lake store keeps no snapshots.
func (l *StateChangesDataLake) PruneSnapshots(uint64) error {
	return nil
}

// GetRollbackFloor returns the highest crash durable block minus rollbackWindow. It returns 0 when no block is crash
// durable, or when rollbackWindow reaches back to block 0.
func (l *StateChangesDataLake) GetRollbackFloor(rollbackWindow uint64) uint64 {
	// Measured against the highest crash durable block rather than the highest written, so the floor stays below
	// every block this store could still lose to a crash, and the state WAL keeps those blocks to backfill it.
	head, err := l.GetLatestBlock()
	if err != nil || head <= rollbackWindow {
		return 0
	}
	return head - rollbackWindow
}

// GetLatestBlock returns the highest crash durable block, or 0 when no block is crash durable.
func (l *StateChangesDataLake) GetLatestBlock() (uint64, error) {
	// Next() may be read only by the goroutine that writes, and the collector calls from its own.
	durableWatermark := l.lake.GetDurableWatermark()
	if durableWatermark == 0 {
		return 0, nil
	}
	return durableWatermark - 1, nil
}
