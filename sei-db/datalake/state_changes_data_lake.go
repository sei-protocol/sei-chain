package datalake

import (
	"context"
	"errors"
	"fmt"

	"github.com/sei-protocol/sei-chain/sei-db/common/threading"
	"github.com/sei-protocol/sei-chain/sei-db/datalake/statelake"
	"github.com/sei-protocol/sei-chain/sei-db/db_engine/cdkdatalake"
	"github.com/sei-protocol/sei-chain/sei-db/state_db/statewal"
	"github.com/sei-protocol/sei-chain/sei-tendermint/libs/utils"
)

// OpenStateChangesDataLake opens the state changes data lake store with no block above highestBlockToKeep, and
// backfills it with the blocks the state WAL holds that the store lacks. It errors unless the store is then empty or
// ends at highestBlockToKeep.
func OpenStateChangesDataLake(
	ctx context.Context,
	config cdkdatalake.DataLakeConfig,
	stateWAL statewal.StateWAL,
	// The block the live state DB stands at.
	highestBlockToKeep uint64,
	// Compresses and decompresses the store's blocks. Must stay open until the store closes.
	compressionPool threading.Pool,
) (*statelake.StateChangesDataLake, error) {
	// A crash or a rollback of the node can leave the store holding blocks the node no longer has.
	if err := statelake.RollBackStateChangesDataLake(ctx, config, highestBlockToKeep); err != nil {
		return nil, fmt.Errorf("roll the store back to block %d: %w", highestBlockToKeep, err)
	}
	lake, err := statelake.NewStateChangesDataLake(ctx, config, utils.Some(compressionPool))
	if err != nil {
		return nil, fmt.Errorf("open the store: %w", err)
	}
	if err := WriteMissingStateChanges(ctx, lake, stateWAL); err != nil {
		return nil, fmt.Errorf("write the state WAL's missing blocks: %w", errors.Join(err, lake.Close()))
	}
	if next, ok := lake.Next().Get(); ok && next != highestBlockToKeep+1 {
		// Only an empty state WAL leaves the store below highestBlockToKeep, and then the next block the node
		// commits is not one the store can take.
		err := fmt.Errorf("the store %q ends at block %d, but the live state DB stands at block %d",
			statelake.StateChangesStoreName, next-1, highestBlockToKeep)
		return nil, fmt.Errorf("check the store's highest block: %w", errors.Join(err, lake.Close()))
	}
	return lake, nil
}

// WriteMissingStateChanges backfills the state changes data lake store with the blocks the state WAL holds above the
// store's highest block. An empty store starts at the lowest block the state WAL holds. It errors when the store ends
// below that block, since the blocks in between would be missing from the data lake.
func WriteMissingStateChanges(
	ctx context.Context,
	lake *statelake.StateChangesDataLake,
	stateWAL statewal.StateWAL,
) (retErr error) {
	stored, first, last, err := stateWAL.GetStoredRange()
	if err != nil {
		return fmt.Errorf("read the state WAL's range: %w", err)
	}
	if !stored {
		return nil
	}
	next := lake.Next().Or(first)
	if err := requireNoGap(next, first); err != nil {
		return fmt.Errorf("check for a gap: %w", err)
	}
	if next > last {
		return nil
	}
	iterator, err := stateWAL.Iterator(next, last)
	if err != nil {
		return fmt.Errorf("iterate the state WAL from block %d to %d: %w", next, last, err)
	}
	defer func() {
		if err := iterator.Close(); err != nil {
			retErr = errors.Join(retErr, fmt.Errorf("close the state WAL iterator: %w", err))
		}
	}()
	for {
		ok, err := iterator.Next()
		if err != nil {
			return fmt.Errorf("read the state WAL: %w", err)
		}
		if !ok {
			return nil
		}
		block, mutations := iterator.Entry()
		if err := lake.Write(ctx, block, mutations); err != nil {
			return fmt.Errorf("write block %d: %w", block, err)
		}
	}
}
