package datalake

import (
	"context"
	"errors"
	"fmt"

	"github.com/sei-protocol/sei-chain/giga/apphash"
	"github.com/sei-protocol/sei-chain/giga/apphash/vault"
	"github.com/sei-protocol/sei-chain/sei-db/common/threading"
	"github.com/sei-protocol/sei-chain/sei-db/datalake/apphashlake"
	"github.com/sei-protocol/sei-chain/sei-db/db_engine/cdkdatalake"
	abevm "github.com/sei-protocol/sei-chain/sei-tendermint/autobahn/evm"
	"github.com/sei-protocol/sei-chain/sei-tendermint/libs/utils"
)

// OpenAppHashDataLake opens the app hashes data lake store with no block above highestBlockToKeep, and backfills it
// with the app hashes the hash vault holds up to that block that the store lacks. The vault must not be in use by
// anything else for the duration of the call.
func OpenAppHashDataLake(
	ctx context.Context,
	config cdkdatalake.DataLakeConfig,
	hashVault vault.HashVault,
	// The first block whose app hash is computed.
	gigaActivationHeight uint64,
	// The store keeps no block above this one, and is backfilled up to it.
	highestBlockToKeep uint64,
	// Compresses and decompresses the store's values. Must stay open until the store closes.
	compressionPool threading.Pool,
) (*apphashlake.AppHashDataLake, error) {
	// A crash or a rollback of the node can leave the store holding blocks the node has yet to execute again.
	if err := apphashlake.RollBackAppHashDataLake(ctx, config, highestBlockToKeep); err != nil {
		return nil, fmt.Errorf("roll the store back to block %d: %w", highestBlockToKeep, err)
	}
	lake, err := apphashlake.NewAppHashDataLake(ctx, config, utils.Some(compressionPool))
	if err != nil {
		return nil, fmt.Errorf("open the store: %w", err)
	}
	err = WriteMissingAppHashes(ctx, lake, hashVault, gigaActivationHeight, highestBlockToKeep)
	if err != nil {
		return nil, fmt.Errorf("write the hash vault's missing app hashes: %w", errors.Join(err, lake.Close()))
	}
	return lake, nil
}

// WriteMissingAppHashes backfills the app hashes data lake store with the app hash data the hash vault holds above the
// store's highest block, up to highestBlockToWrite. An empty store starts at the lowest block the vault holds the app
// hash data of. It errors when the store ends below that block, since the blocks in between would be missing from the
// data lake.
func WriteMissingAppHashes(
	ctx context.Context,
	lake *apphashlake.AppHashDataLake,
	hashVault vault.HashVault,
	// The first block whose app hash is computed.
	gigaActivationHeight uint64,
	// No block above this one is written.
	highestBlockToWrite uint64,
) (retErr error) {
	first, last, err := appHashDataRange(hashVault, gigaActivationHeight)
	if err != nil {
		return fmt.Errorf("read the hash vault's range: %w", err)
	}
	last = min(last, highestBlockToWrite)
	next := lake.Next().Or(first)
	if err := requireNoGap(next, first); err != nil {
		return fmt.Errorf("check for a gap: %w", err)
	}
	if next > last {
		return nil
	}
	iterator, err := hashVault.Iterator(abevm.EvmHeight(next), abevm.EvmHeight(last))
	if err != nil {
		return fmt.Errorf("iterate the hash vault from block %d to %d: %w", next, last, err)
	}
	defer func() {
		if err := iterator.Close(); err != nil {
			retErr = errors.Join(retErr, fmt.Errorf("close the hash vault iterator: %w", err))
		}
	}()
	for {
		ok, err := iterator.Next()
		if err != nil {
			return fmt.Errorf("read the hash vault: %w", err)
		}
		if !ok {
			return nil
		}
		record := iterator.Entry()
		if err := lake.Write(ctx, record); err != nil {
			return fmt.Errorf("write block %d: %w", record.BlockHeight(), err)
		}
	}
}

// appHashDataRange returns the lowest and highest blocks the hash vault holds the app hash data of: every block it
// knows except the block before gigaActivationHeight and a restore anchor, which hold only an app hash. first is above
// last when there is no such block.
func appHashDataRange(
	hashVault vault.HashVault,
	// The first block whose app hash is computed.
	gigaActivationHeight uint64,
) (first uint64, last uint64, err error) {
	lowest, highest, err := hashVault.Bounds()
	if err != nil {
		return 0, 0, fmt.Errorf("read the hash vault's bounds: %w", err)
	}
	first = max(uint64(lowest), gigaActivationHeight)
	if first > uint64(highest) {
		return first, uint64(highest), nil
	}
	record, err := readVaultRecord(hashVault, first)
	if err != nil {
		return 0, 0, fmt.Errorf("read the lowest stored record: %w", err)
	}
	if record.IsRestoreAnchor() {
		// A restore anchor can only be the lowest stored record.
		first++
	}
	return first, uint64(highest), nil
}

// readVaultRecord returns the hash vault's record of a block it knows.
func readVaultRecord(hashVault vault.HashVault, block uint64) (_ *apphash.AppHashData, retErr error) {
	iterator, err := hashVault.Iterator(abevm.EvmHeight(block), abevm.EvmHeight(block))
	if err != nil {
		return nil, fmt.Errorf("iterate the hash vault at block %d: %w", block, err)
	}
	defer func() {
		if err := iterator.Close(); err != nil {
			retErr = errors.Join(retErr, fmt.Errorf("close the hash vault iterator: %w", err))
		}
	}()
	ok, err := iterator.Next()
	if err != nil {
		return nil, fmt.Errorf("read block %d from the hash vault: %w", block, err)
	}
	if !ok {
		return nil, fmt.Errorf("the hash vault holds no record of block %d", block)
	}
	return iterator.Entry(), nil
}
