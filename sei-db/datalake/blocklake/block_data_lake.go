// Package blocklake writes the records of the Autobahn block store to a data lake.
package blocklake

import (
	"context"
	"errors"
	"fmt"
	"math"

	"github.com/sei-protocol/sei-chain/sei-db/common/threading"
	controllertypes "github.com/sei-protocol/sei-chain/sei-db/controller/types"
	datalaketypes "github.com/sei-protocol/sei-chain/sei-db/datalake/types"
	"github.com/sei-protocol/sei-chain/sei-db/db_engine/cdkdatalake"
	"github.com/sei-protocol/sei-chain/sei-tendermint/autobahn/types"
	"github.com/sei-protocol/sei-chain/sei-tendermint/libs/utils"
)

// The names of the data lake stores, in the bucket, of the blocks and of the AppQCs.
const (
	BlocksStoreName = "blocks"
	AppQCsStoreName = "app_qcs"
)

var _ controllertypes.PrunableStore = (*BlockDataLake)(nil)

// BlockDataLake writes the block and AppQC records of a block store to a data lake, in a store each keyed by road
// height. Each of the two data lake stores is optional: writes to one that is off do nothing.
type BlockDataLake struct {
	// Whether blocks are stored.
	blocksEnabled bool

	// The blocks data lake store. Nil when blocks are not stored.
	blocks datalaketypes.DataLake

	// Whether AppQCs are stored.
	appQCsEnabled bool

	// The AppQCs data lake store. Nil when AppQCs are not stored.
	appQCs datalaketypes.DataLake
}

// DefaultBlocksDataLakeConfig returns the default configuration of the blocks data lake store.
func DefaultBlocksDataLakeConfig() cdkdatalake.DataLakeConfig {
	config := cdkdatalake.DefaultDataLakeConfig()
	// About twice the largest Road block consensus allows: up to 100 lanes, each advancing by up to 10 lane blocks
	// of up to 2,048,000 transaction bytes.
	config.MaxValueSize = 4 << 30 // 4 GiB
	return config
}

// NewBlockDataLake opens each enabled one of the blocks data lake store and the AppQCs data lake store, in its
// configured bucket. At least one of the two configs must be enabled.
func NewBlockDataLake(
	ctx context.Context,
	blocks cdkdatalake.DataLakeConfig,
	appQCs cdkdatalake.DataLakeConfig,
	// Compresses and decompresses the records of both stores. Must stay open until Close() returns. When None, each
	// store runs a single-worker pool of its own.
	pool utils.Option[threading.Pool],
) (*BlockDataLake, error) {
	if !blocks.Enabled && !appQCs.Enabled {
		return nil, errors.New("neither blocks nor AppQCs are stored")
	}
	lake := &BlockDataLake{}
	if blocks.Enabled {
		store, err := cdkdatalake.NewCDKDataLake(ctx, BlocksStoreName, false, blocks, pool)
		if err != nil {
			return nil, fmt.Errorf("open store %q: %w", BlocksStoreName, err)
		}
		lake.blocksEnabled = true
		lake.blocks = store
	}
	if appQCs.Enabled {
		store, err := cdkdatalake.NewCDKDataLake(ctx, AppQCsStoreName, false, appQCs, pool)
		if err != nil {
			return nil, fmt.Errorf("open store %q: %w", AppQCsStoreName, errors.Join(err, lake.Close()))
		}
		lake.appQCsEnabled = true
		lake.appQCs = store
	}
	return lake, nil
}

// RollBackBlockDataLake removes, from each enabled one of the blocks data lake store and the AppQCs data lake store,
// every road at or above that store's given next road. A store that does not exist is left alone. The stores must not
// be open, and nextAppQC must not be above nextBlock.
func RollBackBlockDataLake(
	ctx context.Context,
	// The config of the blocks data lake store.
	blocks cdkdatalake.DataLakeConfig,
	// The config of the AppQCs data lake store.
	appQCs cdkdatalake.DataLakeConfig,
	// The blocks data lake store keeps every road below this one.
	nextBlock types.RoadHeight,
	// The AppQCs data lake store keeps every road below this one.
	nextAppQC types.RoadHeight,
) error {
	if nextAppQC > nextBlock {
		// The block store hands a block to execution only once it is crash durable, so no AppQC can outrun its
		// block.
		return fmt.Errorf("AppQCs cannot end above blocks, but the next AppQC is road %d and the next block "+
			"road %d", nextAppQC, nextBlock)
	}
	if blocks.Enabled {
		err := cdkdatalake.RollBackCDKDataLake(ctx, BlocksStoreName, false, blocks, uint64(nextBlock))
		if err != nil {
			return fmt.Errorf("roll store %q back to road %d: %w", BlocksStoreName, nextBlock, err)
		}
	}
	if appQCs.Enabled {
		err := cdkdatalake.RollBackCDKDataLake(ctx, AppQCsStoreName, false, appQCs, uint64(nextAppQC))
		if err != nil {
			return fmt.Errorf("roll store %q back to road %d: %w", AppQCsStoreName, nextAppQC, err)
		}
	}
	return nil
}

// StoresBlocks reports whether blocks are stored.
func (l *BlockDataLake) StoresBlocks() bool {
	return l.blocksEnabled
}

// StoresAppQCs reports whether AppQCs are stored.
func (l *BlockDataLake) StoresAppQCs() bool {
	return l.appQCsEnabled
}

// WriteBlock writes the record of the block at a road: the bytes the block store holds for it. The road must be the
// next road of the blocks data lake store, or any road while that store is empty. Every road is ignored while blocks
// are not stored.
func (l *BlockDataLake) WriteBlock(ctx context.Context, road types.RoadHeight, record []byte) error {
	if !l.blocksEnabled {
		return nil
	}
	if err := l.blocks.Put(ctx, uint64(road), record); err != nil {
		return fmt.Errorf("write road %d to store %q: %w", road, BlocksStoreName, err)
	}
	return nil
}

// WriteAppQC writes the record of the AppQC at a road: the bytes the block store holds for it. The road must be the
// next road of the AppQCs data lake store, or any road while that store is empty. Every road is ignored while AppQCs
// are not stored.
func (l *BlockDataLake) WriteAppQC(ctx context.Context, road types.RoadHeight, record []byte) error {
	if !l.appQCsEnabled {
		return nil
	}
	if err := l.appQCs.Put(ctx, uint64(road), record); err != nil {
		return fmt.Errorf("write road %d to store %q: %w", road, AppQCsStoreName, err)
	}
	return nil
}

// NextBlock returns the road after the highest crash durable block in the blocks data lake store, which right after
// the store opens is the next road it takes. It returns None while the store holds no block or blocks are not stored.
func (l *BlockDataLake) NextBlock() utils.Option[types.RoadHeight] {
	if !l.blocksEnabled {
		return utils.None[types.RoadHeight]()
	}
	if _, ok := l.blocks.GetFirstKey(); !ok {
		return utils.None[types.RoadHeight]()
	}
	return utils.Some(types.RoadHeight(l.blocks.GetDurableWatermark()))
}

// NextAppQC returns the road after the highest crash durable AppQC in the AppQCs data lake store, which right after
// the store opens is the next road it takes. It returns None while the store holds no AppQC or AppQCs are not stored.
func (l *BlockDataLake) NextAppQC() utils.Option[types.RoadHeight] {
	if !l.appQCsEnabled {
		return utils.None[types.RoadHeight]()
	}
	if _, ok := l.appQCs.GetFirstKey(); !ok {
		return utils.None[types.RoadHeight]()
	}
	return utils.Some(types.RoadHeight(l.appQCs.GetDurableWatermark()))
}

// DurableWatermark returns the lowest road whose stored block or AppQC record may not be crash durable yet. Every
// stored record below it is.
func (l *BlockDataLake) DurableWatermark() types.RoadHeight {
	watermark := types.RoadHeight(math.MaxUint64)
	if l.blocksEnabled {
		watermark = min(watermark, types.RoadHeight(l.blocks.GetDurableWatermark()))
	}
	if l.appQCsEnabled {
		watermark = min(watermark, types.RoadHeight(l.appQCs.GetDurableWatermark()))
	}
	return watermark
}

// Flush makes every accepted write crash durable.
func (l *BlockDataLake) Flush(ctx context.Context) error {
	var err error
	if l.blocksEnabled {
		if flushErr := l.blocks.Flush(ctx); flushErr != nil {
			err = errors.Join(err, fmt.Errorf("flush store %q: %w", BlocksStoreName, flushErr))
		}
	}
	if l.appQCsEnabled {
		if flushErr := l.appQCs.Flush(ctx); flushErr != nil {
			err = errors.Join(err, fmt.Errorf("flush store %q: %w", AppQCsStoreName, flushErr))
		}
	}
	if err != nil {
		return fmt.Errorf("flush block data lake: %w", err)
	}
	return nil
}

// Close makes every accepted write crash durable and closes the stores. A later write fails.
func (l *BlockDataLake) Close() error {
	var err error
	if l.blocksEnabled {
		if closeErr := l.blocks.Close(); closeErr != nil {
			err = errors.Join(err, fmt.Errorf("close store %q: %w", BlocksStoreName, closeErr))
		}
	}
	if l.appQCsEnabled {
		if closeErr := l.appQCs.Close(); closeErr != nil {
			err = errors.Join(err, fmt.Errorf("close store %q: %w", AppQCsStoreName, closeErr))
		}
	}
	if err != nil {
		return fmt.Errorf("close block data lake: %w", err)
	}
	return nil
}

// Returns the name of the block data lake.
func (l *BlockDataLake) Name() string {
	return "BlockDataLake"
}

// Returns true: the block data lake never prunes itself.
func (l *BlockDataLake) ExternalPruning() bool {
	return true
}

// Does nothing: the block data lake is never pruned.
func (l *BlockDataLake) PruneHistory(uint64) error {
	return nil
}

// Does nothing: the block data lake keeps no snapshots.
func (l *BlockDataLake) PruneSnapshots(uint64) error {
	return nil
}

// Returns the highest crash durable block minus rollbackWindow, or 0 when no block is crash durable or rollbackWindow
// reaches back to block 0.
func (l *BlockDataLake) GetRollbackFloor(rollbackWindow uint64) uint64 {
	// Measured against the highest crash durable block rather than the highest written, so the floor stays below
	// every block this data lake could still lose to a crash, and the block store keeps those blocks to backfill
	// it.
	head, err := l.GetLatestBlock()
	if err != nil || head <= rollbackWindow {
		return 0
	}
	return head - rollbackWindow
}

// Returns the highest block whose records in every enabled store are crash durable, or 0 when there is none.
func (l *BlockDataLake) GetLatestBlock() (uint64, error) {
	durableWatermark := l.DurableWatermark()
	if durableWatermark == 0 {
		return 0, nil
	}
	return uint64(durableWatermark) - 1, nil
}
