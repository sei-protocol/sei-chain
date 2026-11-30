// Package blocklake writes the records of the Autobahn block store to a data lake.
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
	"github.com/sei-protocol/sei-chain/sei-tendermint/libs/utils"
)

var logger = seilog.NewLogger("db", "datalake", "blocklake")

// The names of the data lake stores, in the bucket, of the blocks and of the AppQCs.
const (
	blocksStoreName = "blocks"
	appQCsStoreName = "app_qcs"
)

// BlockDataLake writes the blocks and AppQCs of a block store to a data lake, in a store each keyed by road height,
// as the bytes the block store holds. Writing runs in the background and never holds up the block store.
type BlockDataLake struct {
	// store is the block store whose records it writes.
	store *blockstore.Store

	// blocks is the data lake store of the blocks.
	blocks datalaketypes.DataLake

	// appQCs is the data lake store of the AppQCs.
	appQCs datalaketypes.DataLake

	// cancel stops the writing.
	cancel context.CancelFunc

	// done is closed once the writing has stopped.
	done chan struct{}
}

// New opens the stores of the blocks and of the AppQCs in the bucket config names and starts writing the records of
// store to them. Each resumes at the road after its highest key; an empty one starts at the lowest road the block
// store retains.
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

// Close stops writing, then makes every accepted write crash durable and closes the stores.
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

// run writes records until ctx ends or a write fails. A failure is logged and stops the writing.
func (l *BlockDataLake) run(ctx context.Context) {
	defer close(l.done)
	err := l.writeRecords(ctx)
	if ctx.Err() == nil {
		logger.Error("stopped writing the block store's records to the data lake", "err", err)
	}
}

// writeRecords writes each block in road order, and after each block every AppQC the block store has written, until
// ctx ends or a write fails.
func (l *BlockDataLake) writeRecords(ctx context.Context) error {
	road, err := l.firstBlockToWrite(ctx)
	if err != nil {
		return fmt.Errorf("find the first block to write: %w", err)
	}
	nextAppQC := types.RoadHeight(l.appQCs.GetDurableWatermark())
	logger.Info("writing the block store's records to the data lake", "block", road, "appQC", nextAppQC)
	for ; ; road++ {
		if err := l.writeBlock(ctx, road); err != nil {
			return err
		}
		if nextAppQC, err = l.writeAppQCs(ctx, nextAppQC); err != nil {
			return err
		}
	}
}

// firstBlockToWrite returns the road after the highest key of the blocks store, or, for an empty store, the lowest
// road the block store retains once it holds a durable block.
func (l *BlockDataLake) firstBlockToWrite(ctx context.Context) (types.RoadHeight, error) {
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

// writeBlock writes the block of road once the block store has made it durable.
func (l *BlockDataLake) writeBlock(ctx context.Context, road types.RoadHeight) error {
	// At the head, WaitForBlock serves the block from memory without reading it.
	if _, err := l.store.WaitForBlock(ctx, road); err != nil {
		return readError("block", road, err)
	}
	return writeRecord(ctx, l.blocks, "block", road, l.store.ReadBlockRecord)
}

// writeAppQCs writes every AppQC the block store has written from road next on, and returns the road of the next
// AppQC to write.
func (l *BlockDataLake) writeAppQCs(ctx context.Context, next types.RoadHeight) (types.RoadHeight, error) {
	status, ok := l.store.Status().Get()
	if !ok {
		return next, nil
	}
	if _, ok := l.appQCs.GetFirstKey(); !ok {
		// An empty store starts at the lowest road the block store retains.
		next = l.store.First()
	}
	for ; next < status.NextAppQC; next++ {
		if err := writeRecord(ctx, l.appQCs, "AppQC", next, l.store.ReadAppQCRecord); err != nil {
			return next, err
		}
	}
	return next, nil
}

// writeRecord writes to lake, as stored, the record of kind that read returns for road.
func writeRecord(
	ctx context.Context,
	lake datalaketypes.DataLake,
	kind string,
	road types.RoadHeight,
	read func(types.RoadHeight) (utils.Option[[]byte], error),
) error {
	record, err := read(road)
	if err != nil {
		return readError(kind, road, err)
	}
	value, ok := record.Get()
	if !ok {
		return fmt.Errorf("%s %d: %w", kind, road, types.ErrNotFound)
	}
	if err := lake.Put(ctx, uint64(road), value); err != nil {
		return fmt.Errorf("write %s %d: %w", kind, road, err)
	}
	return nil
}

// readError describes a failure to read the record of kind at road from the block store.
func readError(kind string, road types.RoadHeight, err error) error {
	if errors.Is(err, types.ErrPruned) {
		return fmt.Errorf("%s %d was pruned from the block store before it was written: %w", kind, road, err)
	}
	return fmt.Errorf("read %s %d: %w", kind, road, err)
}
