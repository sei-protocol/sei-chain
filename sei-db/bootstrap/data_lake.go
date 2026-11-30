package bootstrap

import (
	"context"
	"fmt"

	"github.com/sei-protocol/sei-chain/sei-db/config"
	"github.com/sei-protocol/sei-chain/sei-db/datalake/blocklake"
	"github.com/sei-protocol/sei-chain/sei-tendermint/autobahn/blockstore"
)

// dataLake is a Giga node's data lake: a data lake per store it copies, each opened from
// GigaStorageConfig.DataLakeConfig.
type dataLake struct {
	// blocks copies the block store.
	blocks *blocklake.BlockDataLake
}

// openDataLake starts copying the stores into the data lake, returning nil when none is configured.
func openDataLake(
	ctx context.Context,
	cfg *config.GigaStorageConfig,
	blockStore *blockstore.Store,
) (*dataLake, error) {
	if cfg.DataLakeConfig == nil {
		return nil, nil
	}
	blocks, err := blocklake.New(ctx, *cfg.DataLakeConfig, blockStore)
	if err != nil {
		return nil, fmt.Errorf("open block data lake: %w", err)
	}
	return &dataLake{blocks: blocks}, nil
}

// Close stops copying, then makes every accepted write crash durable and closes the data lakes.
func (l *dataLake) Close() error {
	if err := l.blocks.Close(); err != nil {
		return fmt.Errorf("close block data lake: %w", err)
	}
	return nil
}
