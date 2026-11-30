// Package datalake runs the data lakes of a Giga node.
package datalake

import (
	"context"
	"fmt"

	"github.com/sei-protocol/sei-chain/sei-db/datalake/blocklake"
	"github.com/sei-protocol/sei-chain/sei-db/db_engine/cdkdatalake"
	"github.com/sei-protocol/sei-chain/sei-tendermint/autobahn/blockstore"
)

// GigaDataLake holds a Giga node's data lakes, one for each store whose records it writes.
type GigaDataLake struct {
	// blockDataLake is the block store's data lake. It is nil when NewGigaDataLake was given no config.
	blockDataLake *blocklake.BlockDataLake
}

// NewGigaDataLake opens a data lake for each store with config and starts writing the store's records to it. A nil
// config returns a GigaDataLake that writes nothing.
func NewGigaDataLake(
	ctx context.Context,
	config *cdkdatalake.DataLakeConfig,
	blockStore *blockstore.Store,
) (*GigaDataLake, error) {
	if config == nil {
		return &GigaDataLake{}, nil
	}
	blockDataLake, err := blocklake.New(ctx, *config, blockStore)
	if err != nil {
		return nil, fmt.Errorf("open block data lake: %w", err)
	}
	return &GigaDataLake{blockDataLake: blockDataLake}, nil
}

// Close stops writing, then makes every accepted write crash durable and closes the data lakes.
func (l *GigaDataLake) Close() error {
	if l.blockDataLake == nil {
		return nil
	}
	if err := l.blockDataLake.Close(); err != nil {
		return fmt.Errorf("close block data lake: %w", err)
	}
	return nil
}
