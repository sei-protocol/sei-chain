// Package blocklake copies the Autobahn block store into a data lake.
package blocklake

import (
	"context"
	"errors"
	"fmt"

	"github.com/sei-protocol/seilog"

	datalaketypes "github.com/sei-protocol/sei-chain/sei-db/datalake/types"
	"github.com/sei-protocol/sei-chain/sei-db/db_engine/cdkdatalake"
	"github.com/sei-protocol/sei-chain/sei-tendermint/autobahn/blockstore"
	"github.com/sei-protocol/sei-chain/sei-tendermint/autobahn/types"
)

var logger = seilog.NewLogger("db", "datalake", "blocklake")

// The names of the data lake stores, in the bucket, of the blocks and of the AppQCs.
const (
	blocksStoreName = "blocks"
	appQCsStoreName = "app_qcs"
)

// BlockDataLake copies the blocks and AppQCs of a block store into a data lake, in a store each keyed by road height,
// encoded as the block store encodes them. Copying runs in the background and never holds up the block store.
type BlockDataLake struct {
	// store is the block store it copies.
	store *blockstore.Store

	// blocks is the data lake store of the blocks.
	blocks datalaketypes.DataLake

	// appQCs is the data lake store of the AppQCs.
	appQCs datalaketypes.DataLake

	// cancel stops the copying.
	cancel context.CancelFunc

	// done is closed once the copying has stopped.
	done chan struct{}
}

// New opens the stores of the blocks and of the AppQCs in the bucket config names and starts copying store into them.
// Each resumes at the road after its highest key; an empty one starts at the lowest road the block store retains.
func New(ctx context.Context, config cdkdatalake.DataLakeConfig, store *blockstore.Store) (*BlockDataLake, error) {
	blocks, err := cdkdatalake.NewCDKDataLake(ctx, blocksStoreName, false, config)
	if err != nil {
		return nil, fmt.Errorf("open store %q: %w", blocksStoreName, err)
	}
	appQCs, err := cdkdatalake.NewCDKDataLake(ctx, appQCsStoreName, false, config)
	if err != nil {
		err = fmt.Errorf("open store %q: %w", appQCsStoreName, err)
		return nil, errors.Join(err, closeStore(blocksStoreName, blocks))
	}
	runCtx, cancel := context.WithCancel(context.Background())
	lake := &BlockDataLake{store: store, blocks: blocks, appQCs: appQCs, cancel: cancel, done: make(chan struct{})}
	go lake.run(runCtx)
	return lake, nil
}

// Close stops copying, then makes every accepted write crash durable and closes the stores.
func (l *BlockDataLake) Close() error {
	l.cancel()
	<-l.done
	return errors.Join(closeStore(blocksStoreName, l.blocks), closeStore(appQCsStoreName, l.appQCs))
}

// closeStore closes the data lake store named name.
func closeStore(name string, lake datalaketypes.DataLake) error {
	if err := lake.Close(); err != nil {
		return fmt.Errorf("close store %q: %w", name, err)
	}
	return nil
}

// run copies records until ctx ends or a copy fails. A failure is logged and stops the copying.
func (l *BlockDataLake) run(ctx context.Context) {
	defer close(l.done)
	err := l.copyRecords(ctx)
	if ctx.Err() == nil {
		logger.Error("stopped copying the block store to the data lake", "err", err)
	}
}

// copyRecords copies each block in road order, and after each block every AppQC the block store has written, until
// ctx ends or a copy fails.
func (l *BlockDataLake) copyRecords(ctx context.Context) error {
	road, err := l.firstBlockToCopy(ctx)
	if err != nil {
		return fmt.Errorf("find the first block to copy: %w", err)
	}
	nextAppQC := types.RoadHeight(l.appQCs.GetDurableWatermark())
	logger.Info("copying the block store to the data lake", "block", road, "appQC", nextAppQC)
	for ; ; road++ {
		if err := l.copyBlock(ctx, road); err != nil {
			return err
		}
		if nextAppQC, err = l.copyAppQCs(ctx, nextAppQC); err != nil {
			return err
		}
	}
}

// firstBlockToCopy returns the road after the highest key of the blocks store, or, for an empty store, the lowest
// road the block store retains once it holds a durable block.
func (l *BlockDataLake) firstBlockToCopy(ctx context.Context) (types.RoadHeight, error) {
	if _, ok := l.blocks.GetFirstKey(); ok {
		return types.RoadHeight(l.blocks.GetDurableWatermark()), nil
	}
	for {
		// First is 0 until the block store holds a block, so a store starting above road 0 ends this wait in
		// ErrPruned, as pruning past first does.
		first := l.store.First()
		_, err := l.store.WaitForBlock(ctx, first)
		if !errors.Is(err, types.ErrPruned) {
			return first, err
		}
	}
}

// copyBlock copies the block of road once the block store has made it durable.
func (l *BlockDataLake) copyBlock(ctx context.Context, road types.RoadHeight) error {
	block, err := l.store.WaitForBlock(ctx, road)
	if errors.Is(err, types.ErrPruned) {
		return fmt.Errorf("block %d was pruned from the block store before it was copied: %w", road, err)
	}
	if err != nil {
		return fmt.Errorf("read block %d: %w", road, err)
	}
	if err := l.blocks.Put(ctx, uint64(road), blockstore.EncodeBlock(block)); err != nil {
		return fmt.Errorf("put block %d: %w", road, err)
	}
	return nil
}

// copyAppQCs copies every AppQC the block store has written from road next on, and returns the road of the next
// AppQC to copy.
func (l *BlockDataLake) copyAppQCs(ctx context.Context, next types.RoadHeight) (types.RoadHeight, error) {
	status, ok := l.store.Status().Get()
	if !ok {
		return next, nil
	}
	if _, ok := l.appQCs.GetFirstKey(); !ok {
		// An empty store starts at the lowest road the block store retains.
		next = l.store.First()
	}
	for ; next < status.NextAppQC; next++ {
		appQC, err := l.store.ReadAppQC(next)
		if errors.Is(err, types.ErrPruned) {
			return next, fmt.Errorf("AppQC %d was pruned from the block store before it was copied: %w", next, err)
		}
		if err != nil {
			return next, fmt.Errorf("read AppQC %d: %w", next, err)
		}
		qc, ok := appQC.Get()
		if !ok {
			return next, fmt.Errorf("AppQC %d: %w", next, types.ErrNotFound)
		}
		if err := l.appQCs.Put(ctx, uint64(next), types.AppQCConv.Marshal(qc)); err != nil {
			return next, fmt.Errorf("put AppQC %d: %w", next, err)
		}
	}
	return next, nil
}
