// Package datalake runs the data lakes of a Giga node.
package datalake

import (
	"context"
	"errors"
	"fmt"

	"github.com/sei-protocol/sei-chain/sei-db/datalake/blocklake"
	"github.com/sei-protocol/sei-chain/sei-db/db_engine/cdkdatalake"
	"github.com/sei-protocol/sei-chain/sei-tendermint/autobahn/blockstore"
	"github.com/sei-protocol/sei-chain/sei-tendermint/autobahn/types"
	"github.com/sei-protocol/sei-chain/sei-tendermint/libs/utils"
)

// GigaDataLake holds a Giga node's data lakes.
type GigaDataLake struct {
	// blockDataLake is the data lake of the block store's records. It is nil when NewGigaDataLake was given no config.
	blockDataLake *blocklake.BlockDataLake
}

// NewGigaDataLake opens each data lake with config, writes to it the records its store holds and it lacks, and has the
// store write each later record to it. A nil config returns a GigaDataLake that opens none. The stores must not be
// written to during the call.
func NewGigaDataLake(
	ctx context.Context,
	config *cdkdatalake.DataLakeConfig,
	blockStore *blockstore.Store,
) (*GigaDataLake, error) {
	if config == nil {
		return &GigaDataLake{}, nil
	}
	blockDataLake, err := blocklake.New(ctx, *config)
	if err != nil {
		return nil, fmt.Errorf("open block data lake: %w", err)
	}
	if err := writeMissingRecords(ctx, blockDataLake, blockStore); err != nil {
		err = fmt.Errorf("write the block store's missing records to the block data lake: %w", err)
		return nil, errors.Join(err, blockDataLake.Close())
	}
	blockStore.SetBlockDataLake(blockDataLake)
	return &GigaDataLake{blockDataLake: blockDataLake}, nil
}

// Close makes every accepted write crash durable and closes the data lakes.
func (l *GigaDataLake) Close() error {
	if l.blockDataLake == nil {
		return nil
	}
	if err := l.blockDataLake.Close(); err != nil {
		return fmt.Errorf("close block data lake: %w", err)
	}
	return nil
}

// writeMissingRecords writes to lake every block and AppQC record blockStore holds that lake lacks.
func writeMissingRecords(ctx context.Context, lake *blocklake.BlockDataLake, blockStore *blockstore.Store) error {
	status, ok := blockStore.Status().Get()
	if !ok {
		return nil
	}
	// An empty data lake starts at the lowest road the block store retains.
	first := blockStore.First()
	err := writeStored(ctx, lake.NextBlock().Or(first), status.NextBlock, blockStore.ReadBlockRecord, lake.WriteBlock)
	if err != nil {
		return fmt.Errorf("write blocks: %w", err)
	}
	err = writeStored(ctx, lake.NextAppQC().Or(first), status.NextAppQC, blockStore.ReadAppQCRecord, lake.WriteAppQC)
	if err != nil {
		return fmt.Errorf("write AppQCs: %w", err)
	}
	return nil
}

// writeStored writes, with write, the record of each road in [from, to) that read reads back from the block store.
func writeStored(
	ctx context.Context,
	from, to types.RoadHeight,
	read func(types.RoadHeight) (utils.Option[[]byte], error),
	write func(context.Context, types.RoadHeight, []byte) error,
) error {
	for road := from; road < to; road++ {
		stored, err := read(road)
		if errors.Is(err, types.ErrPruned) {
			return fmt.Errorf("road %d was pruned from the block store before it was written: %w", road, err)
		}
		if err != nil {
			return fmt.Errorf("read road %d: %w", road, err)
		}
		record, ok := stored.Get()
		if !ok {
			return fmt.Errorf("road %d: %w", road, types.ErrNotFound)
		}
		if err := write(ctx, road, record); err != nil {
			return err
		}
	}
	return nil
}
