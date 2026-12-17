// Package apphashlake writes the app hash data of each block to a data lake.
package apphashlake

import (
	"context"
	"fmt"

	"github.com/sei-protocol/sei-chain/giga/apphash"
	"github.com/sei-protocol/sei-chain/sei-db/common/threading"
	controllertypes "github.com/sei-protocol/sei-chain/sei-db/controller/types"
	datalaketypes "github.com/sei-protocol/sei-chain/sei-db/datalake/types"
	"github.com/sei-protocol/sei-chain/sei-db/db_engine/cdkdatalake"
	"github.com/sei-protocol/sei-chain/sei-tendermint/libs/utils"
)

// AppHashesStoreName is the name of the app hashes data lake store in its bucket.
const AppHashesStoreName = "app_hashes"

var _ controllertypes.PrunableStore = (*AppHashDataLake)(nil)

// AppHashDataLake writes the app hash data of each block to the app hashes data lake store, keyed by block height.
// That data lake store never skips a block. Write() must not run concurrently with itself or Next().
type AppHashDataLake struct {
	// The app hashes data lake store.
	lake datalaketypes.DataLake

	// The next block the app hashes data lake store takes. None while that data lake store is empty.
	next utils.Option[uint64]
}

// NewAppHashDataLake opens the app hashes data lake store in the configured bucket.
func NewAppHashDataLake(
	ctx context.Context,
	config cdkdatalake.DataLakeConfig,
	// Compresses and decompresses the store's values. Must stay open until Close() returns. When None, the store
	// runs a single-worker pool of its own.
	pool utils.Option[threading.Pool],
) (*AppHashDataLake, error) {
	lake, err := cdkdatalake.NewCDKDataLake(ctx, AppHashesStoreName, false, config, pool)
	if err != nil {
		return nil, fmt.Errorf("open store %q: %w", AppHashesStoreName, err)
	}
	next := utils.None[uint64]()
	if _, ok := lake.GetFirstKey(); ok {
		// Opening the data lake store makes every write it holds crash durable, so the durable watermark is one
		// above its highest block.
		next = utils.Some(lake.GetDurableWatermark())
	}
	return &AppHashDataLake{lake: lake, next: next}, nil
}

// RollBackAppHashDataLake deletes the top blocks of the app hashes data lake store in the configured bucket, and
// leaves a store that does not exist alone. The store must not be open.
func RollBackAppHashDataLake(
	ctx context.Context,
	config cdkdatalake.DataLakeConfig,
	// The app hashes data lake store keeps no block above this one.
	highestBlockToKeep uint64,
) error {
	err := cdkdatalake.RollBackCDKDataLake(ctx, AppHashesStoreName, false, config, highestBlockToKeep+1)
	if err != nil {
		return fmt.Errorf("roll back store %q to block %d: %w", AppHashesStoreName, highestBlockToKeep, err)
	}
	return nil
}

// Write writes a block's app hash data as its canonical serialization, which it does not retain. An empty app hashes
// data lake store takes any block; after that, the block must be Next(). Errors on a record that cannot be
// serialized.
func (l *AppHashDataLake) Write(ctx context.Context, record *apphash.AppHashData) error {
	block := uint64(record.BlockHeight())
	serialized, err := record.Serialize()
	if err != nil {
		return fmt.Errorf("serialize block %d for %q: %w", block, AppHashesStoreName, err)
	}
	if err := l.lake.Put(ctx, block, serialized); err != nil {
		return fmt.Errorf("write block %d to %q: %w", block, AppHashesStoreName, err)
	}
	l.next = utils.Some(block + 1)
	return nil
}

// Next returns the next block the app hashes data lake store takes, or None while it holds no block.
func (l *AppHashDataLake) Next() utils.Option[uint64] {
	return l.next
}

// DurableWatermark returns the lowest block whose write may not be crash durable yet. Every block below it is.
func (l *AppHashDataLake) DurableWatermark() uint64 {
	return l.lake.GetDurableWatermark()
}

// Flush makes every accepted write crash durable.
func (l *AppHashDataLake) Flush(ctx context.Context) error {
	if err := l.lake.Flush(ctx); err != nil {
		return fmt.Errorf("flush store %q: %w", AppHashesStoreName, err)
	}
	return nil
}

// Close makes every accepted write crash durable and closes the app hashes data lake store. A later write fails.
func (l *AppHashDataLake) Close() error {
	if err := l.lake.Close(); err != nil {
		return fmt.Errorf("close store %q: %w", AppHashesStoreName, err)
	}
	return nil
}

// Name returns the name of the app hashes data lake store.
func (l *AppHashDataLake) Name() string {
	return "AppHashDataLake"
}

// ExternalPruning returns true: the app hashes data lake store never prunes itself.
func (l *AppHashDataLake) ExternalPruning() bool {
	return true
}

// PruneHistory does nothing: the app hashes data lake store is never pruned.
func (l *AppHashDataLake) PruneHistory(uint64) error {
	return nil
}

// PruneSnapshots does nothing: the app hashes data lake store keeps no snapshots.
func (l *AppHashDataLake) PruneSnapshots(uint64) error {
	return nil
}

// GetRollbackFloor returns the highest crash durable block minus rollbackWindow. It returns 0 when no block is crash
// durable, or when rollbackWindow reaches back to block 0.
func (l *AppHashDataLake) GetRollbackFloor(rollbackWindow uint64) uint64 {
	// Measured against the highest crash durable block rather than the highest written, so the floor stays below
	// every block this store could still lose to a crash, and the hash vault keeps those blocks to backfill it.
	head, err := l.GetLatestBlock()
	if err != nil || head <= rollbackWindow {
		return 0
	}
	return head - rollbackWindow
}

// GetLatestBlock returns the highest crash durable block, or 0 when no block is crash durable.
func (l *AppHashDataLake) GetLatestBlock() (uint64, error) {
	// Next() may be read only by the goroutine that writes, and the collector calls from its own.
	durableWatermark := l.lake.GetDurableWatermark()
	if durableWatermark == 0 {
		return 0, nil
	}
	return durableWatermark - 1, nil
}
