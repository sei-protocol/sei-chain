// Package datalake runs the data lakes of a Giga node.
package datalake

import (
	"context"
	"errors"
	"fmt"

	"github.com/sei-protocol/sei-chain/giga/apphash"
	"github.com/sei-protocol/sei-chain/giga/apphash/vault"
	"github.com/sei-protocol/sei-chain/sei-db/common/threading"
	controllertypes "github.com/sei-protocol/sei-chain/sei-db/controller/types"
	"github.com/sei-protocol/sei-chain/sei-db/datalake/apphashlake"
	"github.com/sei-protocol/sei-chain/sei-db/datalake/blocklake"
	"github.com/sei-protocol/sei-chain/sei-db/datalake/statelake"
	"github.com/sei-protocol/sei-chain/sei-db/state_db/giga/types/mutation"
	"github.com/sei-protocol/sei-chain/sei-db/state_db/statewal"
	"github.com/sei-protocol/sei-chain/sei-tendermint/autobahn/blockstore"
	"github.com/sei-protocol/sei-chain/sei-tendermint/autobahn/types"
	"github.com/sei-protocol/sei-chain/sei-tendermint/libs/utils"
)

// Encapsulates all data lake stores. Operations on a disabled store do nothing.
type GigaDataLake struct {
	// Compresses and decompresses the values of every store. Nil when no store is enabled.
	compressionPool threading.Pool

	// The block data lake. Nil when neither blocks nor AppQCs are stored.
	blockDataLake *blocklake.BlockDataLake

	// The state changes data lake. Nil when state changes are not stored.
	stateChangesDataLake *statelake.StateChangesDataLake

	// The app hash data lake. Nil when app hashes are not stored.
	appHashDataLake *apphashlake.AppHashDataLake
}

// NewGigaDataLake rolls back, then opens, the data lake stores the config enables. It writes nothing to them: the
// Repair methods backfill each store from its source.
func NewGigaDataLake(
	ctx context.Context,
	config GigaDataLakeConfig,
	// The blocks store keeps every block below this road block number.
	nextBlock types.RoadHeight,
	// The AppQCs store keeps every AppQC below this road block number. Must not be above nextBlock.
	nextAppQC types.RoadHeight,
	// The state changes and app hashes stores keep no block above this one.
	stateTarget uint64,
) (_ *GigaDataLake, retErr error) {
	lake := &GigaDataLake{}
	blockDataLakeEnabled := config.BlockConfig.Enabled || config.AppQCConfig.Enabled
	if !blockDataLakeEnabled && !config.StateChangeConfig.Enabled && !config.AppHashConfig.Enabled {
		return lake, nil
	}
	threads := config.CompressionThreadCount
	lake.compressionPool = threading.NewFixedPool("datalake-compression", threads, threads)
	defer func() {
		if retErr != nil {
			retErr = errors.Join(retErr, lake.Close())
		}
	}()
	if blockDataLakeEnabled {
		err := blocklake.RollBackBlockDataLake(
			ctx, config.BlockConfig, config.AppQCConfig, nextBlock, nextAppQC)
		if err != nil {
			return nil, fmt.Errorf("roll back the block data lake: %w", err)
		}
		lake.blockDataLake, err = blocklake.NewBlockDataLake(
			ctx, config.BlockConfig, config.AppQCConfig, utils.Some(lake.compressionPool))
		if err != nil {
			return nil, fmt.Errorf("open the block data lake: %w", err)
		}
	}
	if config.StateChangeConfig.Enabled {
		err := statelake.RollBackStateChangesDataLake(ctx, config.StateChangeConfig, stateTarget)
		if err != nil {
			return nil, fmt.Errorf("roll back the state changes data lake to block %d: %w",
				stateTarget, err)
		}
		lake.stateChangesDataLake, err = statelake.NewStateChangesDataLake(
			ctx, config.StateChangeConfig, utils.Some(lake.compressionPool))
		if err != nil {
			return nil, fmt.Errorf("open the state changes data lake: %w", err)
		}
	}
	if config.AppHashConfig.Enabled {
		err := apphashlake.RollBackAppHashDataLake(ctx, config.AppHashConfig, stateTarget)
		if err != nil {
			return nil, fmt.Errorf("roll back the app hash data lake to block %d: %w", stateTarget, err)
		}
		lake.appHashDataLake, err = apphashlake.NewAppHashDataLake(
			ctx, config.AppHashConfig, utils.Some(lake.compressionPool))
		if err != nil {
			return nil, fmt.Errorf("open the app hash data lake: %w", err)
		}
	}
	return lake, nil
}

// Backfills the blocks and AppQCs stores with the blocks and AppQCs the block store holds above each store's highest
// block, then has the block store write each later block and AppQC to them. Errors if that would leave a gap in a
// store.
func (l *GigaDataLake) RepairBlocks(
	ctx context.Context,
	blockStore *blockstore.Store,
) error {
	if l.blockDataLake == nil {
		return nil
	}
	err := WriteMissingBlockRecords(ctx, l.blockDataLake, blockStore)
	if err != nil {
		return fmt.Errorf("write the block store's missing blocks and AppQCs: %w", err)
	}
	// TODO: the block store should not write to the data lake. Block and AppQC writes are planned to move into
	// GigaDataLake, as WriteBlock() and WriteAppQC(), called by a BlockDB layer that sits between consensus and the
	// stores.
	blockStore.SetBlockDataLake(l.blockDataLake)
	return nil
}

// Backfills the app hashes store with the app hash data the hash vault holds above the store's highest block, up to
// highestBlockToWrite. Errors if that would leave a gap in the store. The vault must not be in use by anything else for
// the duration of the call.
func (l *GigaDataLake) RepairAppHashes(
	ctx context.Context,
	hashVault vault.HashVault,
	// The first block whose app hash is computed.
	gigaActivationHeight uint64,
	// The highest block to backfill.
	highestBlockToWrite uint64,
) (retErr error) {
	if l.appHashDataLake == nil {
		return nil
	}
	lowest, highest, err := hashVault.Bounds()
	if err != nil {
		return fmt.Errorf("read the hash vault's bounds: %w", err)
	}
	// The vault knows the block before the giga activation height without storing it, and that block has no app
	// hash data.
	first := max(lowest, gigaActivationHeight)
	if first <= highest {
		lowestRecord, err := hashVault.Iterator(first, first)
		if err != nil {
			return fmt.Errorf("iterate the hash vault at block %d: %w", first, err)
		}
		hasRecord, err := lowestRecord.Next()
		isRestoreAnchor := hasRecord && lowestRecord.Entry().IsRestoreAnchor()
		if err := errors.Join(err, lowestRecord.Close()); err != nil {
			return fmt.Errorf("read block %d from the hash vault: %w", first, err)
		}
		if !hasRecord {
			return fmt.Errorf("the hash vault holds no record of block %d", first)
		}
		if isRestoreAnchor {
			// A restore anchor holds only an app hash, and can only be the lowest stored record.
			first++
		}
	}
	last := min(highest, highestBlockToWrite)
	next := l.appHashDataLake.Next().Or(first)
	if err := requireNoGap(next, first); err != nil {
		return fmt.Errorf("check for a gap: %w", err)
	}
	if next > last {
		return nil
	}
	iterator, err := hashVault.Iterator(next, last)
	if err != nil {
		return fmt.Errorf("iterate the hash vault from block %d to %d: %w", next, last, err)
	}
	defer func() {
		if err := iterator.Close(); err != nil {
			retErr = errors.Join(retErr, fmt.Errorf("close the hash vault iterator: %w", err))
		}
	}()
	for {
		hasNext, err := iterator.Next()
		if err != nil {
			return fmt.Errorf("read the hash vault: %w", err)
		}
		if !hasNext {
			return nil
		}
		record := iterator.Entry()
		if err := l.appHashDataLake.Write(ctx, record); err != nil {
			return fmt.Errorf("write block %d: %w", record.BlockHeight(), err)
		}
	}
}

// Backfills the state changes store with the state changes the state WAL holds above the store's highest block. Errors
// if that would leave a gap in the store, or if the store then holds blocks but does not end at the live state DB's
// block.
func (l *GigaDataLake) RepairStateChanges(
	ctx context.Context,
	stateWAL statewal.StateWAL,
	// The block the live state DB stands at.
	liveStateDBVersion uint64,
) error {
	if l.stateChangesDataLake == nil {
		return nil
	}
	if err := l.writeMissingStateChanges(ctx, stateWAL); err != nil {
		return fmt.Errorf("write the state WAL's missing blocks: %w", err)
	}
	next, hasBlocks := l.stateChangesDataLake.Next().Get()
	if hasBlocks && next != liveStateDBVersion+1 {
		// Only an empty state WAL leaves the store below the live state DB, and then the next block the live
		// state DB commits would leave a gap in the store.
		return fmt.Errorf("the store %q ends at block %d, but the live state DB stands at block %d",
			statelake.StateChangesStoreName, next-1, liveStateDBVersion)
	}
	return nil
}

// Writes to the state changes store the blocks the state WAL holds above the store's highest block. Errors if that
// would leave a gap in the store.
func (l *GigaDataLake) writeMissingStateChanges(
	ctx context.Context,
	stateWAL statewal.StateWAL,
) (retErr error) {
	hasRecords, first, last, err := stateWAL.GetStoredRange()
	if err != nil {
		return fmt.Errorf("read the state WAL's range: %w", err)
	}
	if !hasRecords {
		return nil
	}
	next := l.stateChangesDataLake.Next().Or(first)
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
		hasNext, err := iterator.Next()
		if err != nil {
			return fmt.Errorf("read the state WAL: %w", err)
		}
		if !hasNext {
			return nil
		}
		block, mutations := iterator.Entry()
		if err := l.stateChangesDataLake.Write(ctx, block, mutations); err != nil {
			return fmt.Errorf("write block %d: %w", block, err)
		}
	}
}

// WriteStateChanges writes a block's mutations to the state changes store, and does nothing when state changes are
// not stored. An empty store takes any block; after that, each block must follow the last one written.
func (l *GigaDataLake) WriteStateChanges(ctx context.Context, block uint64, mutations []mutation.Mutation) error {
	if l.stateChangesDataLake == nil {
		return nil
	}
	if err := l.stateChangesDataLake.Write(ctx, block, mutations); err != nil {
		return fmt.Errorf("write to the state changes data lake: %w", err)
	}
	return nil
}

// WriteAppHash writes a block's app hash data to the app hashes data lake store, and does nothing when app hashes are
// not stored. An empty store takes any block; after that, each block must follow the last one written.
func (l *GigaDataLake) WriteAppHash(ctx context.Context, record *apphash.AppHashData) error {
	if l.appHashDataLake == nil {
		return nil
	}
	if err := l.appHashDataLake.Write(ctx, record); err != nil {
		return fmt.Errorf("write to the app hash data lake: %w", err)
	}
	return nil
}

// PrunableStores returns the opened data lake stores that can join a prune cycle.
func (l *GigaDataLake) PrunableStores() []controllertypes.PrunableStore {
	stores := make([]controllertypes.PrunableStore, 0, 3)
	if l.blockDataLake != nil {
		stores = append(stores, l.blockDataLake)
	}
	if l.stateChangesDataLake != nil {
		stores = append(stores, l.stateChangesDataLake)
	}
	if l.appHashDataLake != nil {
		stores = append(stores, l.appHashDataLake)
	}
	return stores
}

// Close makes every accepted write crash durable, closes the enabled data lake stores, and closes the compression
// pool.
func (l *GigaDataLake) Close() error {
	var errs error
	if l.blockDataLake != nil {
		if err := l.blockDataLake.Close(); err != nil {
			errs = fmt.Errorf("close the block data lake: %w", err)
		}
	}
	if l.stateChangesDataLake != nil {
		if err := l.stateChangesDataLake.Close(); err != nil {
			errs = errors.Join(errs, fmt.Errorf("close the state changes data lake: %w", err))
		}
	}
	if l.appHashDataLake != nil {
		if err := l.appHashDataLake.Close(); err != nil {
			errs = errors.Join(errs, fmt.Errorf("close the app hash data lake: %w", err))
		}
	}
	if l.compressionPool != nil {
		// After the stores, which compress on it until they close.
		l.compressionPool.Close()
	}
	return errs
}

// Backfills each enabled blocks or AppQCs data lake store with the records the block store holds above the store's
// highest block. Errors if that would leave a gap in a store.
func WriteMissingBlockRecords(
	ctx context.Context,
	lake *blocklake.BlockDataLake,
	blockStore *blockstore.Store,
) error {
	if lake.StoresBlocks() {
		if err := writeMissingBlocks(ctx, lake, blockStore); err != nil {
			return fmt.Errorf("write blocks: %w", err)
		}
	}
	if lake.StoresAppQCs() {
		if err := writeMissingAppQCs(ctx, lake, blockStore); err != nil {
			return fmt.Errorf("write AppQCs: %w", err)
		}
	}
	return nil
}

// Backfills the blocks data lake store with the blocks the block store holds above the store's highest block. Errors if
// that would leave a gap in the store.
func writeMissingBlocks(
	ctx context.Context,
	lake *blocklake.BlockDataLake,
	blockStore *blockstore.Store,
) error {
	status, hasRecords := blockStore.Status().Get()
	if !hasRecords || status.NextBlock == 0 {
		// The block store also holds no block when its next block is 0, and subtracting 1 from that would wrap
		// around.
		return nil
	}
	first := blockStore.First()
	last := status.NextBlock - 1
	next := lake.NextBlock().Or(first)
	if err := requireNoGap(uint64(next), uint64(first)); err != nil {
		return fmt.Errorf("check for a gap: %w", err)
	}
	if next > last {
		return nil
	}
	for block := next; block <= last; block++ {
		stored, err := blockStore.ReadBlockRecord(block)
		if err != nil {
			return fmt.Errorf("read block %d from the block store: %w", block, err)
		}
		record, found := stored.Get()
		if !found {
			return fmt.Errorf("the block store holds no block %d", block)
		}
		if err := lake.WriteBlock(ctx, block, record); err != nil {
			return fmt.Errorf("write block %d: %w", block, err)
		}
	}
	return nil
}

// Backfills the AppQCs data lake store with the AppQCs the block store holds above the store's highest AppQC. Errors if
// that would leave a gap in the store.
func writeMissingAppQCs(
	ctx context.Context,
	lake *blocklake.BlockDataLake,
	blockStore *blockstore.Store,
) error {
	status, hasRecords := blockStore.Status().Get()
	if !hasRecords || status.NextAppQC == 0 {
		// The block store also holds no AppQC when its next AppQC is 0, and subtracting 1 from that would wrap
		// around.
		return nil
	}
	first := blockStore.First()
	last := status.NextAppQC - 1
	next := lake.NextAppQC().Or(first)
	if err := requireNoGap(uint64(next), uint64(first)); err != nil {
		return fmt.Errorf("check for a gap: %w", err)
	}
	if next > last {
		return nil
	}
	for block := next; block <= last; block++ {
		stored, err := blockStore.ReadAppQCRecord(block)
		if err != nil {
			return fmt.Errorf("read AppQC %d from the block store: %w", block, err)
		}
		record, found := stored.Get()
		if !found {
			return fmt.Errorf("the block store holds no AppQC %d", block)
		}
		if err := lake.WriteAppQC(ctx, block, record); err != nil {
			return fmt.Errorf("write AppQC %d: %w", block, err)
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
