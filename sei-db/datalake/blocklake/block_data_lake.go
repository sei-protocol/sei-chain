// Package blocklake implements the data lakes of the records of the Autobahn block store.
package blocklake

import (
	"context"
	"errors"
	"fmt"
	"sync"

	datalaketypes "github.com/sei-protocol/sei-chain/sei-db/datalake/types"
	"github.com/sei-protocol/sei-chain/sei-db/db_engine/cdkdatalake"
	"github.com/sei-protocol/sei-chain/sei-tendermint/autobahn/blockstore"
	"github.com/sei-protocol/sei-chain/sei-tendermint/autobahn/types"
	"github.com/sei-protocol/sei-chain/sei-tendermint/libs/utils"
)

// The names of the data lake stores, in the bucket, of the blocks and of the AppQCs.
const (
	blocksStoreName = "blocks"
	appQCsStoreName = "app_qcs"
)

var _ datalaketypes.DataLake = (*BlockDataLake)(nil)

// BlockDataLake is the data lake of one kind of block store record, keyed by road height. Its writes first fill, from
// the block store, any road below the written one that it lacks, and ignore a road it already holds.
type BlockDataLake struct {
	// DataLake is the store the records are kept in.
	datalaketypes.DataLake

	// name names the store in the bucket.
	name string

	// store is the block store whose records it keeps.
	store *blockstore.Store

	// read reads a record of the kind back from the block store.
	read func(types.RoadHeight) (utils.Option[[]byte], error)

	// mu serializes the writes and guards next.
	mu sync.Mutex

	// next is the road of the next record to write. It is None before the first write to an empty data lake.
	next utils.Option[types.RoadHeight]
}

// NewBlockDataLake opens the data lake of the block records of store, in the bucket config names.
func NewBlockDataLake(
	ctx context.Context,
	config cdkdatalake.DataLakeConfig,
	store *blockstore.Store,
) (*BlockDataLake, error) {
	return open(ctx, config, blocksStoreName, store, store.ReadBlockRecord)
}

// NewAppQCDataLake opens the data lake of the AppQC records of store, in the bucket config names.
func NewAppQCDataLake(
	ctx context.Context,
	config cdkdatalake.DataLakeConfig,
	store *blockstore.Store,
) (*BlockDataLake, error) {
	return open(ctx, config, appQCsStoreName, store, store.ReadAppQCRecord)
}

// open opens the data lake store named name, of the records of store that read reads.
func open(
	ctx context.Context,
	config cdkdatalake.DataLakeConfig,
	name string,
	store *blockstore.Store,
	read func(types.RoadHeight) (utils.Option[[]byte], error),
) (*BlockDataLake, error) {
	lake, err := cdkdatalake.NewCDKDataLake(ctx, name, false, config)
	if err != nil {
		return nil, fmt.Errorf("open store %q: %w", name, err)
	}
	next := utils.None[types.RoadHeight]()
	if _, ok := lake.GetFirstKey(); ok {
		next = utils.Some(types.RoadHeight(lake.GetDurableWatermark()))
	}
	return &BlockDataLake{DataLake: lake, name: name, store: store, read: read, next: next}, nil
}

// Put writes value as the record of road key, as write does.
func (l *BlockDataLake) Put(ctx context.Context, key uint64, value []byte) error {
	_, err := l.write(ctx, types.RoadHeight(key), func() error {
		return l.DataLake.Put(ctx, key, value)
	})
	return err
}

// PutStream writes the bytes read from value as the record of road key, as write does.
func (l *BlockDataLake) PutStream(ctx context.Context, key uint64, value datalaketypes.DataLakeStream) error {
	handedOver, err := l.write(ctx, types.RoadHeight(key), func() error {
		return l.DataLake.PutStream(ctx, key, value)
	})
	if !handedOver {
		_ = value.Close()
	}
	return err
}

// write writes the record of road with put, after writing from the block store each road below it that the data lake
// lacks. A road the data lake already holds is not written, since the block store writes a road again when a crash
// lost it. It reports whether it called put.
func (l *BlockDataLake) write(ctx context.Context, road types.RoadHeight, put func() error) (bool, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	// An empty data lake starts at the lowest road the block store retains.
	next := l.next.Or(l.store.First())
	if road < next {
		return false, nil
	}
	for ; next < road; next++ {
		if err := l.writeStored(ctx, next); err != nil {
			return false, err
		}
		l.next = utils.Some(next + 1)
	}
	if err := put(); err != nil {
		return true, err
	}
	l.next = utils.Some(road + 1)
	return true, nil
}

// writeStored writes the record of road, read back from the block store.
func (l *BlockDataLake) writeStored(ctx context.Context, road types.RoadHeight) error {
	stored, err := l.read(road)
	if errors.Is(err, types.ErrPruned) {
		return fmt.Errorf("road %d was pruned from the block store before it was written to %q: %w", road, l.name, err)
	}
	if err != nil {
		return fmt.Errorf("read road %d for %q: %w", road, l.name, err)
	}
	value, ok := stored.Get()
	if !ok {
		return fmt.Errorf("road %d for %q: %w", road, l.name, types.ErrNotFound)
	}
	if err := l.DataLake.Put(ctx, uint64(road), value); err != nil {
		return fmt.Errorf("write road %d to %q: %w", road, l.name, err)
	}
	return nil
}
