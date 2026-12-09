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

// GigaDataLake holds a Giga node's blocks and AppQCs data lake stores.
type GigaDataLake struct {
	// Whether blocks or AppQCs are stored.
	blockDataLakeEnabled bool

	// The block data lake. Nil when neither blocks nor AppQCs are stored.
	blockDataLake *blocklake.BlockDataLake
}

// NewGigaDataLake opens the blocks and AppQCs data lake stores the config enables, rolls each back or backfills it to
// match the block store, and has the block store write each later record to it. An empty block store counts as being
// just below the initial height.
func NewGigaDataLake(
	ctx context.Context,
	config seidbconfig.GigaDataLakeConfig,
	blockStore *blockstore.Store,
	// The chain's initial height.
	initialHeight types.RoadHeight,
	// Compresses and decompresses the stores' values. Must stay open until Close() returns. Unused when neither
	// blocks nor AppQCs are stored.
	compressionPool threading.Pool,
) (*GigaDataLake, error) {
	lake := &GigaDataLake{}
	if config.BlockConfig.Enabled || config.AppQCConfig.Enabled {
		blockDataLake, err := openBlockDataLake(ctx, config, blockStore, initialHeight, compressionPool)
		if err != nil {
			return nil, fmt.Errorf("open the block data lake: %w", err)
		}
		lake.blockDataLakeEnabled = true
		lake.blockDataLake = blockDataLake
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

// Close makes every accepted write crash durable and closes the enabled blocks and AppQCs data lake stores.
func (l *GigaDataLake) Close() error {
	if !l.blockDataLakeEnabled {
		return nil
	}
	if err := l.blockDataLake.Close(); err != nil {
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
	if err := requireNoGap(uint64(next), uint64(lowest)); err != nil {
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
	if err := requireNoGap(uint64(next), uint64(lowest)); err != nil {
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

// requireNoGap returns an error if backfilling a data lake store from its source would leave heights missing from
// the store.
func requireNoGap(
	// The next height of the data lake store.
	next uint64,
	// The lowest height the source holds.
	first uint64,
) error {
	if next >= first {
		return nil
	}
	return fmt.Errorf("the store ends at height %d, but its source holds nothing below height %d, "+
		"so heights %d to %d would be missing from the data lake", next-1, first, next, first-1)
}
