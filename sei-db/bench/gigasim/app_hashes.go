package gigasim

import (
	"context"
	"encoding/binary"
	"fmt"

	abevm "github.com/sei-protocol/sei-chain/sei-tendermint/autobahn/evm"

	"github.com/sei-protocol/sei-chain/sei-db/bootstrap"
)

// reportExecutedBlockHash reports height's block hash before that block is committed.
func reportExecutedBlockHash(manager *bootstrap.GigaStorageManager, height abevm.RoadHeight) error {
	var hash [32]byte
	binary.BigEndian.PutUint64(hash[:8], uint64(height))
	// TODO: pass a context that outlives the run. The benchmark cancels its run
	// context to stop, and the block then in flight still reports.
	if err := manager.AppHashBuilder().ReportBlockHash(context.Background(), height, hash); err != nil {
		return fmt.Errorf("report the block hash of block %d: %w", height, err)
	}
	return nil
}
