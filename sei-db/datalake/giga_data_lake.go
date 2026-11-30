// Package datalake runs the data lakes of a Giga node.
package datalake

import (
	"context"
	"errors"
	"fmt"

	"github.com/sei-protocol/sei-chain/sei-db/datalake/blocklake"
	"github.com/sei-protocol/sei-chain/sei-db/db_engine/cdkdatalake"
	"github.com/sei-protocol/sei-chain/sei-tendermint/autobahn/blockstore"
)

// GigaDataLake holds a Giga node's data lakes.
type GigaDataLake struct {
	// blockDataLake is the data lake of the block store's blocks. It is nil when NewGigaDataLake was given no config.
	blockDataLake *blocklake.BlockDataLake

	// appQCDataLake is the data lake of the block store's AppQCs. It is nil when NewGigaDataLake was given no config.
	appQCDataLake *blocklake.BlockDataLake
}

// NewGigaDataLake opens each data lake with config and has its store write its records to it. A nil config returns a
// GigaDataLake that opens none.
func NewGigaDataLake(
	ctx context.Context,
	config *cdkdatalake.DataLakeConfig,
	blockStore *blockstore.Store,
) (*GigaDataLake, error) {
	if config == nil {
		return &GigaDataLake{}, nil
	}
	blocks, err := blocklake.NewBlockDataLake(ctx, *config, blockStore)
	if err != nil {
		return nil, fmt.Errorf("open block data lake: %w", err)
	}
	appQCs, err := blocklake.NewAppQCDataLake(ctx, *config, blockStore)
	if err != nil {
		return nil, errors.Join(fmt.Errorf("open AppQC data lake: %w", err), closeDataLake("block", blocks))
	}
	blockStore.SetDataLakes(blocks, appQCs)
	return &GigaDataLake{blockDataLake: blocks, appQCDataLake: appQCs}, nil
}

// Close makes every accepted write crash durable and closes the data lakes.
func (l *GigaDataLake) Close() error {
	if l.blockDataLake == nil {
		return nil
	}
	return errors.Join(closeDataLake("block", l.blockDataLake), closeDataLake("AppQC", l.appQCDataLake))
}

// closeDataLake closes lake, the data lake of the records of kind.
func closeDataLake(kind string, lake *blocklake.BlockDataLake) error {
	if err := lake.Close(); err != nil {
		return fmt.Errorf("close %s data lake: %w", kind, err)
	}
	return nil
}
