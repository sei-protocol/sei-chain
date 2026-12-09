// Package datalake runs the data lakes of a Giga node.
package datalake

import (
	"context"
	"errors"
	"fmt"

	"github.com/sei-protocol/sei-chain/sei-db/common/threading"
	seidbconfig "github.com/sei-protocol/sei-chain/sei-db/config"
	"github.com/sei-protocol/sei-chain/sei-db/datalake/blocklake"
	"github.com/sei-protocol/sei-chain/sei-tendermint/autobahn/blockstore"
	"github.com/sei-protocol/sei-chain/sei-tendermint/autobahn/types"
	"github.com/sei-protocol/sei-chain/sei-tendermint/libs/utils"
)

// GigaDataLake holds a Giga node's data lakes.
type GigaDataLake struct {
	// Whether blocks or AppQCs are stored.
	blockDataLakeEnabled bool

	// The block data lake. Nil when neither blocks nor AppQCs are stored.
	blockDataLake *blocklake.BlockDataLake

	// Compresses and decompresses the values of every data lake store. Nil when neither blocks nor AppQCs are
	// stored.
	compressionPool threading.Pool
}

// NewGigaDataLake opens each data lake store the config enables, rolls it back or backfills it to match the block
// store, and has the block store write each later record to it. An empty block store counts as being just below the
// initial height.
func NewGigaDataLake(
	ctx context.Context,
	config seidbconfig.GigaDataLakeConfig,
	blockStore *blockstore.Store,
	// The chain's initial height.
	initialHeight types.RoadHeight,
) (*GigaDataLake, error) {
	lake := &GigaDataLake{}
	if config.BlockConfig.Enabled || config.AppQCConfig.Enabled {
		threads := config.CompressionThreadCount
		compressionPool := threading.NewFixedPool("datalake-compression", threads, threads)
		blockDataLake, err := openBlockDataLake(ctx, config, blockStore, initialHeight, compressionPool)
		if err != nil {
			compressionPool.Close()
			return nil, fmt.Errorf("open the block data lake: %w", err)
		}
		lake.blockDataLakeEnabled = true
		lake.blockDataLake = blockDataLake
		lake.compressionPool = compressionPool
	}
	return lake, nil
}

// openBlockDataLake opens the enabled blocks and AppQCs data lake stores at the block store's heights, and has the
// block store write each later block and AppQC to them.
func openBlockDataLake(
	ctx context.Context,
	config seidbconfig.GigaDataLakeConfig,
	blockStore *blockstore.Store,
	// The chain's initial height.
	initialHeight types.RoadHeight,
	// Compresses and decompresses the values of the stores. Must stay open until the block data lake closes.
	compressionPool threading.Pool,
) (*blocklake.BlockDataLake, error) {
	status, stored := blockStore.Status().Get()
	nextBlock := status.NextBlock
	nextAppQC := status.NextAppQC
	if !stored {
		// The block store is empty only at genesis: any other start bootstraps it through state sync, which
		// seeds it before the data lake opens. So the node writes the initial height first.
		nextBlock = initialHeight
		nextAppQC = initialHeight
	}
	err := blocklake.RollBackBlockDataLake(ctx, config.BlockConfig, config.AppQCConfig, nextBlock, nextAppQC)
	if err != nil {
		return nil, fmt.Errorf("roll back the block data lake: %w", err)
	}
	lake, err := blocklake.NewBlockDataLake(
		ctx, config.BlockConfig, config.AppQCConfig, utils.Some(compressionPool))
	if err != nil {
		return nil, fmt.Errorf("open the stores: %w", err)
	}
	if err := WriteMissingBlockRecords(ctx, lake, blockStore); err != nil {
		return nil, fmt.Errorf("write the block store's missing records: %w", errors.Join(err, lake.Close()))
	}
	blockStore.SetBlockDataLake(lake)
	return lake, nil
}

// Close makes every accepted write crash durable, closes every enabled data lake store, and stops the compression
// threads.
func (l *GigaDataLake) Close() error {
	if !l.blockDataLakeEnabled {
		return nil
	}
	err := l.blockDataLake.Close()
	// After the stores close, since they compress on the pool until then.
	l.compressionPool.Close()
	if err != nil {
		return fmt.Errorf("close the block data lake: %w", err)
	}
	return nil
}

// WriteMissingBlockRecords backfills each enabled blocks or AppQCs data lake store with the records the block store
// holds that the data lake store lacks. An empty data lake store starts at the lowest road the block store holds. It
// errors when a data lake store ends below that road, since the roads in between would be missing from the data lake.
func WriteMissingBlockRecords(ctx context.Context, lake *blocklake.BlockDataLake, blockStore *blockstore.Store) error {
	status, ok := blockStore.Status().Get()
	if !ok {
		return nil
	}
	first := blockStore.First()
	if lake.StoresBlocks() {
		if err := writeMissingBlocks(ctx, lake, blockStore, first, status.NextBlock); err != nil {
			return fmt.Errorf("write blocks: %w", err)
		}
	}
	if lake.StoresAppQCs() {
		if err := writeMissingAppQCs(ctx, lake, blockStore, first, status.NextAppQC); err != nil {
			return fmt.Errorf("write AppQCs: %w", err)
		}
	}
	return nil
}

// writeMissingBlocks writes to the blocks data lake store every block the block store holds above the store's highest
// road. It fails when the data lake store ends below the block store's lowest road.
func writeMissingBlocks(
	ctx context.Context,
	lake *blocklake.BlockDataLake,
	blockStore *blockstore.Store,
	// The lowest road the block store holds.
	lowest types.RoadHeight,
	// The block store's next block.
	nextBlock types.RoadHeight,
) error {
	next := lake.NextBlock().Or(lowest)
	if err := requireNoGap(blocklake.BlocksStoreName, next, lowest); err != nil {
		return fmt.Errorf("check for a gap: %w", err)
	}
	for road := next; road < nextBlock; road++ {
		stored, err := blockStore.ReadBlockRecord(road)
		if err != nil {
			return fmt.Errorf("read block %d: %w", road, err)
		}
		record, ok := stored.Get()
		if !ok {
			return fmt.Errorf("block %d: %w", road, types.ErrNotFound)
		}
		if err := lake.WriteBlock(ctx, road, record); err != nil {
			return fmt.Errorf("write block %d: %w", road, err)
		}
	}
	return nil
}

// writeMissingAppQCs writes to the AppQCs data lake store every AppQC the block store holds above the store's highest
// road. It fails when the data lake store ends below the block store's lowest road.
func writeMissingAppQCs(
	ctx context.Context,
	lake *blocklake.BlockDataLake,
	blockStore *blockstore.Store,
	// The lowest road the block store holds.
	lowest types.RoadHeight,
	// The block store's next AppQC.
	nextAppQC types.RoadHeight,
) error {
	next := lake.NextAppQC().Or(lowest)
	if err := requireNoGap(blocklake.AppQCsStoreName, next, lowest); err != nil {
		return fmt.Errorf("check for a gap: %w", err)
	}
	for road := next; road < nextAppQC; road++ {
		stored, err := blockStore.ReadAppQCRecord(road)
		if err != nil {
			return fmt.Errorf("read AppQC %d: %w", road, err)
		}
		record, ok := stored.Get()
		if !ok {
			return fmt.Errorf("AppQC %d: %w", road, types.ErrNotFound)
		}
		if err := lake.WriteAppQC(ctx, road, record); err != nil {
			return fmt.Errorf("write AppQC %d: %w", road, err)
		}
	}
	return nil
}

// requireNoGap returns an error if a data lake store whose next road is next cannot be backfilled from a block store
// whose lowest road is first without leaving a gap.
func requireNoGap(
	// The name of the data lake store.
	storeName string,
	// The next road of the data lake store.
	next types.RoadHeight,
	// The lowest road the block store holds.
	first types.RoadHeight,
) error {
	if next >= first {
		return nil
	}
	return fmt.Errorf("the data lake store %q ends at road %d, but the block store holds nothing below road %d, "+
		"so roads %d to %d would be missing from the data lake", storeName, next-1, first, next, first-1)
}
