// Package blocklake writes the records of the Autobahn block store to a data lake.
package blocklake

import (
	"context"
	"errors"
	"fmt"
	"sync"

	datalaketypes "github.com/sei-protocol/sei-chain/sei-db/datalake/types"
	"github.com/sei-protocol/sei-chain/sei-db/db_engine/cdkdatalake"
	"github.com/sei-protocol/sei-chain/sei-tendermint/autobahn/types"
	"github.com/sei-protocol/sei-chain/sei-tendermint/libs/utils"
)

// The names of the data lake stores, in the bucket, of the blocks and of the AppQCs.
const (
	blocksStoreName = "blocks"
	appQCsStoreName = "app_qcs"
)

// BlockDataLake writes the block and AppQC records of a block store to a data lake, in a store each keyed by road
// height.
type BlockDataLake struct {
	// blocks is the data lake store of the block records.
	blocks *recordLake

	// appQCs is the data lake store of the AppQC records.
	appQCs *recordLake
}

// New opens the stores of the blocks and of the AppQCs in the bucket config names.
func New(ctx context.Context, config cdkdatalake.DataLakeConfig) (*BlockDataLake, error) {
	blocks, err := openRecordLake(ctx, config, blocksStoreName)
	if err != nil {
		return nil, err
	}
	appQCs, err := openRecordLake(ctx, config, appQCsStoreName)
	if err != nil {
		return nil, errors.Join(err, blocks.close())
	}
	return &BlockDataLake{blocks: blocks, appQCs: appQCs}, nil
}

// WriteBlock writes record, the bytes of the block of road. A road the data lake already holds is skipped.
func (l *BlockDataLake) WriteBlock(ctx context.Context, road types.RoadHeight, record []byte) error {
	return l.blocks.write(ctx, road, record)
}

// WriteAppQC writes record, the bytes of the AppQC of road. A road the data lake already holds is skipped.
func (l *BlockDataLake) WriteAppQC(ctx context.Context, road types.RoadHeight, record []byte) error {
	return l.appQCs.write(ctx, road, record)
}

// NextBlock returns the road of the next block the data lake takes, or None while it holds no block.
func (l *BlockDataLake) NextBlock() utils.Option[types.RoadHeight] {
	return l.blocks.nextRoad()
}

// NextAppQC returns the road of the next AppQC the data lake takes, or None while it holds no AppQC.
func (l *BlockDataLake) NextAppQC() utils.Option[types.RoadHeight] {
	return l.appQCs.nextRoad()
}

// DurableWatermark returns the lowest road whose block or AppQC record may not be crash durable yet. Every record
// below it is.
func (l *BlockDataLake) DurableWatermark() types.RoadHeight {
	return min(l.blocks.durableWatermark(), l.appQCs.durableWatermark())
}

// Flush makes every accepted write crash durable.
func (l *BlockDataLake) Flush(ctx context.Context) error {
	return errors.Join(l.blocks.flush(ctx), l.appQCs.flush(ctx))
}

// Close waits for an in-flight write, then makes every accepted write crash durable and closes the stores. A later
// write fails.
func (l *BlockDataLake) Close() error {
	return errors.Join(l.blocks.close(), l.appQCs.close())
}

// recordLake is the data lake store of one kind of block store record.
type recordLake struct {
	// name names the store in the bucket.
	name string

	// lake is the store.
	lake datalaketypes.DataLake

	// mu serializes the writes and guards next.
	mu sync.Mutex

	// next is the road of the next record the store takes. It is None while the store is empty.
	next utils.Option[types.RoadHeight]
}

// openRecordLake opens the data lake store named name, in the bucket config names.
func openRecordLake(ctx context.Context, config cdkdatalake.DataLakeConfig, name string) (*recordLake, error) {
	lake, err := cdkdatalake.NewCDKDataLake(ctx, name, false, config)
	if err != nil {
		return nil, fmt.Errorf("open store %q: %w", name, err)
	}
	next := utils.None[types.RoadHeight]()
	if _, ok := lake.GetFirstKey(); ok {
		next = utils.Some(types.RoadHeight(lake.GetDurableWatermark()))
	}
	return &recordLake{name: name, lake: lake, next: next}, nil
}

// write writes record as the record of road. A road the store already holds is skipped, since the block store writes
// a road again when a crash lost it.
func (r *recordLake) write(ctx context.Context, road types.RoadHeight, record []byte) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if next, ok := r.next.Get(); ok && road < next {
		return nil
	}
	if err := r.lake.Put(ctx, uint64(road), record); err != nil {
		return fmt.Errorf("write road %d to %q: %w", road, r.name, err)
	}
	r.next = utils.Some(road + 1)
	return nil
}

// nextRoad returns the road of the next record the store takes, or None while the store is empty.
func (r *recordLake) nextRoad() utils.Option[types.RoadHeight] {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.next
}

// durableWatermark returns the lowest road whose record may not be crash durable yet.
func (r *recordLake) durableWatermark() types.RoadHeight {
	return types.RoadHeight(r.lake.GetDurableWatermark())
}

// flush makes every accepted write crash durable.
func (r *recordLake) flush(ctx context.Context) error {
	if err := r.lake.Flush(ctx); err != nil {
		return fmt.Errorf("flush store %q: %w", r.name, err)
	}
	return nil
}

// close waits for an in-flight write, then makes every accepted write crash durable and closes the store.
func (r *recordLake) close() error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if err := r.lake.Close(); err != nil {
		return fmt.Errorf("close store %q: %w", r.name, err)
	}
	return nil
}
