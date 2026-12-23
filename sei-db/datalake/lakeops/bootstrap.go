package lakeops

import (
	"bytes"
	"context"
	"errors"
	"fmt"

	dbutils "github.com/sei-protocol/sei-chain/sei-db/common/utils"
	"github.com/sei-protocol/sei-chain/sei-db/datalake/blocklake"
	datalaketypes "github.com/sei-protocol/sei-chain/sei-db/datalake/types"
	"github.com/sei-protocol/sei-chain/sei-db/db_engine/cdkdatalake"
	"github.com/sei-protocol/sei-chain/sei-tendermint/autobahn/blockstore"
	"github.com/sei-protocol/sei-chain/sei-tendermint/autobahn/types"
	"github.com/sei-protocol/sei-chain/sei-tendermint/libs/utils"
)

// blockDBFlushInterval is the number of blocks BootstrapLocalStorage writes to the block DB between flushes.
const blockDBFlushInterval = 1000

// blockDBInstall is what BootstrapLocalStorage writes to the block DB. Every road below one of the block DB's
// cursors already has its block, AppProposal or AppQC.
type blockDBInstall struct {
	// The first road whose block is written, or above to if no block is.
	nextBlock uint64

	// The highest road whose block is written.
	to uint64

	// Whether AppQCs are written.
	writeAppQCs bool

	// The first road whose AppProposal is written.
	nextAppProposal uint64

	// The first road whose AppQC is written.
	nextAppQC uint64

	// The highest road whose AppQC is written.
	lastAppQC uint64
}

// BootstrapLocalStorage writes every data type from the data lake into the databases a node opens under stateDir,
// the node's Autobahn persistent state dir: blocks and AppQCs go to its block DB. The node must be stopped.
func BootstrapLocalStorage(
	ctx context.Context,
	config cdkdatalake.DataLakeConfig,
	// The node's Autobahn persistent state dir.
	stateDir string,
	// The first block to write into an empty block DB. None writes from the lowest block every written type
	// holds. Must be None when resume is true.
	from utils.Option[uint64],
	// The last block to write. None writes through the highest block the data lake holds.
	to utils.Option[uint64],
	// If true, blocks are not written. AppQCs need their blocks, so skipAppQCs must be true too.
	skipBlocks bool,
	// If true, AppQCs are not written.
	skipAppQCs bool,
	// If true, a block DB that already holds blocks is continued from its last block, once its last block and AppQC
	// are checked to match the data lake's. If false, the block DB must be empty.
	resume bool,
	progress ProgressReporter,
) (
	// The blocks written, or None if none were.
	blocksWritten utils.Option[KeyRun],
	// The AppQCs written, or None if none were.
	appQCsWritten utils.Option[KeyRun],
	err error,
) {
	none := utils.None[KeyRun]()
	if skipBlocks && skipAppQCs {
		return none, none, errors.New("every data type is skipped")
	}
	if skipBlocks {
		return none, none, errors.New(
			"AppQCs need their blocks in the block DB, so skipping blocks requires skipping AppQCs")
	}
	if _, ok := from.Get(); ok && resume {
		return none, none, errors.New(
			"resuming continues from the block DB's last block, so it cannot be given a first block")
	}

	blocks, err := openExistingStore(ctx, config, blocklake.BlocksStoreName)
	if err != nil {
		return none, none, err
	}
	defer func() { err = errors.Join(err, blocks.Close()) }()
	var appQCs *cdkdatalake.ReadOnlyDataLake
	if !skipAppQCs {
		appQCs, err = openExistingStore(ctx, config, blocklake.AppQCsStoreName)
		if err != nil {
			return none, none, err
		}
		defer func() { err = errors.Join(err, appQCs.Close()) }()
	}

	blockDBPath := dbutils.GetAutobahnBlockDBPath(stateDir)
	blockConfig, err := blockstore.DefaultConfig(blockDBPath)
	if err != nil {
		return none, none, fmt.Errorf("build the block DB config: %w", err)
	}
	// As the node opens its block DB.
	blockConfig.Litt.Fsync = true
	store, err := blockstore.New(blockConfig)
	if err != nil {
		return none, none, fmt.Errorf("open the block DB at %s (is a node running on it?): %w",
			blockDBPath, err)
	}
	defer func() { err = errors.Join(err, store.Close()) }()

	install, err := planBlockDBInstall(ctx, blockDBPath, blocks, appQCs, store, from, to, resume)
	if err != nil {
		return none, none, err
	}
	if err := installBlockDB(ctx, blocks, appQCs, store, install, progress); err != nil {
		return none, none, err
	}
	if install.nextBlock <= install.to {
		blocksWritten = utils.Some(KeyRun{First: install.nextBlock, Last: install.to})
	}
	if install.writeAppQCs && install.nextAppQC <= install.lastAppQC {
		appQCsWritten = utils.Some(KeyRun{First: install.nextAppQC, Last: install.lastAppQC})
	}
	return blocksWritten, appQCsWritten, nil
}

// planBlockDBInstall returns what BootstrapLocalStorage writes to store, the block DB at blockDir, from the blocks
// and the AppQCs, which are nil when skipped, in the data lake.
func planBlockDBInstall(
	ctx context.Context,
	blockDir string,
	blocks *cdkdatalake.ReadOnlyDataLake,
	appQCs *cdkdatalake.ReadOnlyDataLake,
	store *blockstore.Store,
	// The first block to write into an empty block DB, or None for the lowest block every written type holds.
	from utils.Option[uint64],
	// The last block to write, or None for the highest block the data lake holds.
	to utils.Option[uint64],
	// If true, a block DB that already holds blocks is continued from its last block.
	resume bool,
) (blockDBInstall, error) {
	blocksFirst, ok := blocks.GetFirstKey()
	if !ok {
		return blockDBInstall{}, errors.New("the data lake holds no blocks")
	}
	blocksHighest, _ := blocks.GetHighestKey()
	var appQCsFirst uint64
	var appQCsHighest uint64
	appQCsNonEmpty := false
	if appQCs != nil {
		appQCsFirst, appQCsNonEmpty = appQCs.GetFirstKey()
		appQCsHighest, _ = appQCs.GetHighestKey()
	}
	last := to.Or(blocksHighest)

	var install blockDBInstall
	if status, ok := store.Status().Get(); ok {
		if !resume {
			if store.First() >= status.NextBlock {
				return blockDBInstall{}, fmt.Errorf(
					"the block DB at %s already holds a seed at %d; resume to continue from its end",
					blockDir, status.NextBlock-1)
			}
			return blockDBInstall{}, fmt.Errorf(
				"the block DB at %s already holds blocks %s; resume to continue from its end",
				blockDir, keySpan(uint64(store.First()), uint64(status.NextBlock)-1))
		}
		if err := requireMatchingEnd(ctx, blocks, appQCs, store, status); err != nil {
			return blockDBInstall{}, err
		}
		install = blockDBInstall{
			nextBlock:       uint64(status.NextBlock),
			nextAppProposal: uint64(status.NextAppProposal),
			nextAppQC:       uint64(status.NextAppQC),
		}
	} else {
		defaultFrom := blocksFirst
		if appQCsNonEmpty {
			defaultFrom = max(defaultFrom, appQCsFirst)
		}
		first := from.Or(defaultFrom)
		if first > last {
			return blockDBInstall{}, fmt.Errorf(
				"the first block %d is above the last block %d", first, last)
		}
		install = blockDBInstall{nextBlock: first, nextAppProposal: first, nextAppQC: first}
	}
	install.to = last
	install.writeAppQCs = appQCs != nil
	if install.nextBlock < blocksFirst || last > blocksHighest {
		return blockDBInstall{}, fmt.Errorf(
			"blocks %s are not all in the data lake, which holds blocks %s",
			roadSpan(install.nextBlock, last), keySpan(blocksFirst, blocksHighest))
	}
	if !install.writeAppQCs {
		return install, nil
	}
	// The block DB takes AppQCs in order, from its first block on.
	if !appQCsNonEmpty || appQCsFirst > install.nextAppQC {
		return blockDBInstall{}, fmt.Errorf(
			"the block DB needs AppQCs from block %d on, but the data lake holds %s",
			install.nextAppQC, describeAppQCs(appQCsNonEmpty, appQCsFirst, appQCsHighest))
	}
	install.lastAppQC = min(last, appQCsHighest)
	return install, nil
}

// requireMatchingEnd returns an error unless the last block (or seed CommitQC) and the last AppQC
// store holds, per status, are of the same chain as the data lake's. AppQCs are not checked when
// appQCs is nil.
func requireMatchingEnd(
	ctx context.Context,
	blocks *cdkdatalake.ReadOnlyDataLake,
	appQCs *cdkdatalake.ReadOnlyDataLake,
	store *blockstore.Store,
	status blockstore.SuffixRange,
) error {
	lastBlock := status.NextBlock - 1
	if lastBlock < store.First() {
		if err := requireMatchingSeedBlock(ctx, blocks, store, lastBlock); err != nil {
			return err
		}
	} else if err := requireMatchingBlock(ctx, blocks, store, lastBlock); err != nil {
		return err
	}
	// status.First is the road of the last AppQC, or NextAppQC when the store holds no AppQC.
	if appQCs == nil || status.NextAppQC <= status.First {
		return nil
	}
	lastAppQC := status.NextAppQC - 1
	if lastAppQC < store.First() && startsAfter(appQCs, lastAppQC) {
		// The data lake has no AppQC to compare with the one of the seed. The block check covers the chain.
		return nil
	}
	return requireMatchingAppQC(ctx, appQCs, store, lastAppQC)
}

// startsAfter returns whether the first key of lake is the road after road, as in the data lake of a node
// restored at road.
func startsAfter(lake *cdkdatalake.ReadOnlyDataLake, road types.RoadHeight) bool {
	first, ok := lake.GetFirstKey()
	return ok && first == uint64(road)+1
}

// requireMatchingSeedBlock returns an error unless the seed CommitQC of road in store is for the data lake's
// block of road, or for the parent of its first block when the data lake starts at the road after.
func requireMatchingSeedBlock(
	ctx context.Context,
	blocks *cdkdatalake.ReadOnlyDataLake,
	store *blockstore.Store,
	road types.RoadHeight,
) error {
	stored, err := store.ReadCommitQC(road)
	if err != nil {
		return fmt.Errorf("read seed CommitQC %d from the block DB: %w", road, err)
	}
	seedQC, ok := stored.Get()
	if !ok {
		return fmt.Errorf("the block DB lacks its seed CommitQC %d", road)
	}
	lakeHash, err := readLakeBlockHash(ctx, blocks, road)
	if err != nil {
		return fmt.Errorf("check the block DB's seed %d against the data lake: %w", road, err)
	}
	if lakeHash != utils.Some(seedQC.Header().Hash()) {
		return fmt.Errorf("the block DB's seed %d differs from the data lake's block, so the block DB holds a "+
			"different chain", road)
	}
	return nil
}

// readLakeBlockHash returns the header hash of the block of road in the data lake. When the data lake starts at
// the road after, it returns the parent hash that its first block names, which is None if it names none.
func readLakeBlockHash(
	ctx context.Context,
	blocks *cdkdatalake.ReadOnlyDataLake,
	road types.RoadHeight,
) (utils.Option[types.RoadBlockHeaderHash], error) {
	none := utils.None[types.RoadBlockHeaderHash]()
	readParent := startsAfter(blocks, road)
	if readParent {
		road++
	}
	value, err := readLakeValue(ctx, blocks, uint64(road))
	if err != nil {
		return none, err
	}
	block, err := blockstore.DecodeBlock(value)
	if err != nil {
		return none, fmt.Errorf("decode data lake block %d: %w", road, err)
	}
	if readParent {
		return block.Header().ParentHash(), nil
	}
	return utils.Some(block.Header().Hash()), nil
}

// requireMatchingBlock returns an error unless the data lake holds exactly the bytes that store holds for the
// block of road.
func requireMatchingBlock(
	ctx context.Context,
	blocks *cdkdatalake.ReadOnlyDataLake,
	store *blockstore.Store,
	road types.RoadHeight,
) error {
	stored, err := store.ReadBlockRecord(road)
	if err != nil {
		return fmt.Errorf("read block %d from the block DB: %w", road, err)
	}
	local, ok := stored.Get()
	if !ok {
		return fmt.Errorf("the block DB lacks its last block %d", road)
	}
	value, err := readLakeValue(ctx, blocks, uint64(road))
	if err != nil {
		return fmt.Errorf("check the block DB's last block %d against the data lake: %w", road, err)
	}
	if !bytes.Equal(value, local) {
		return fmt.Errorf("the block DB's block %d differs from the data lake's, so the block DB holds a "+
			"different chain", road)
	}
	return nil
}

// requireMatchingAppQC returns an error unless the AppQCs of road in store and in the data lake certify the same
// AppProposal. Their signatures can differ, because each validator builds an AppQC from the votes it receives first.
func requireMatchingAppQC(
	ctx context.Context,
	appQCs *cdkdatalake.ReadOnlyDataLake,
	store *blockstore.Store,
	road types.RoadHeight,
) error {
	stored, err := store.ReadAppQC(road)
	if err != nil {
		return fmt.Errorf("read AppQC %d from the block DB: %w", road, err)
	}
	local, ok := stored.Get()
	if !ok {
		return fmt.Errorf("the block DB lacks its last AppQC %d", road)
	}
	value, err := readLakeValue(ctx, appQCs, uint64(road))
	if err != nil {
		return fmt.Errorf("check the block DB's last AppQC %d against the data lake: %w", road, err)
	}
	lakeAppQC, err := types.AppQCConv.Unmarshal(value)
	if err != nil {
		return fmt.Errorf("decode data lake AppQC %d: %w", road, err)
	}
	if appVoteHash(local) != appVoteHash(lakeAppQC) {
		return fmt.Errorf("the block DB's AppQC %d is for a different AppProposal than the data lake's, so the "+
			"block DB holds a different chain", road)
	}
	return nil
}

// appVoteHash returns the hash of the vote that the signers of appQC signed.
func appVoteHash(appQC *types.AppQC) types.Hash[*types.AppVote] {
	return types.NewHashed(types.NewAppVote(appQC.Proposal())).Hash()
}

// readLakeValue returns the value of key in lake.
func readLakeValue(ctx context.Context, lake *cdkdatalake.ReadOnlyDataLake, key uint64) (value []byte, err error) {
	iterator, err := lake.Iterator(ctx, key, false, false)
	if err != nil {
		return nil, fmt.Errorf("iterate the data lake: %w", err)
	}
	defer func() { err = errors.Join(err, iterator.Close()) }()
	return nextValue(ctx, iterator, key)
}

// describeAppQCs describes the AppQCs the data lake holds.
func describeAppQCs(nonEmpty bool, first uint64, highest uint64) string {
	if !nonEmpty {
		return "none"
	}
	return "AppQCs " + keySpan(first, highest)
}

// roadSpan describes the roads from first to last, or says there are none if first is above last.
func roadSpan(first uint64, last uint64) string {
	if first > last {
		return "(none)"
	}
	return keySpan(first, last)
}

// installBlockDB writes install's blocks and AppQCs, read from the data lake, to store, in road order: each road's
// block, then its AppProposal and AppQC, as the block DB requires.
func installBlockDB(
	ctx context.Context,
	blocks *cdkdatalake.ReadOnlyDataLake,
	appQCs *cdkdatalake.ReadOnlyDataLake,
	store *blockstore.Store,
	install blockDBInstall,
	progress ProgressReporter,
) (err error) {
	blockIterator, err := blocks.Iterator(ctx, install.nextBlock, true, false)
	if err != nil {
		return fmt.Errorf("iterate the blocks: %w", err)
	}
	defer func() { err = errors.Join(err, blockIterator.Close()) }()
	start := install.nextBlock
	var appQCIterator datalaketypes.DataLakeIterator
	if install.writeAppQCs {
		appQCIterator, err = appQCs.Iterator(ctx, install.nextAppQC, true, false)
		if err != nil {
			return fmt.Errorf("iterate the AppQCs: %w", err)
		}
		defer func() { err = errors.Join(err, appQCIterator.Close()) }()
		start = min(start, install.nextAppQC)
	}

	for road := start; road <= install.to; road++ {
		if road >= install.nextBlock {
			if err := installBlock(ctx, blockIterator, store, road); err != nil {
				return err
			}
		}
		if install.writeAppQCs && road >= install.nextAppQC && road <= install.lastAppQC {
			writeAppProposal := road >= install.nextAppProposal
			if err := installAppQC(ctx, appQCIterator, store, road, writeAppProposal); err != nil {
				return err
			}
		}
		if (road-start+1)%blockDBFlushInterval == 0 {
			if err := store.Flush(); err != nil {
				return fmt.Errorf("flush the block DB: %w", err)
			}
		}
		progress.ReportProgress(road-start+1, install.to-start+1)
	}
	if err := store.Flush(); err != nil {
		return fmt.Errorf("flush the block DB: %w", err)
	}
	return nil
}

// installBlock writes the block of road, the next key of iterator, to store.
func installBlock(
	ctx context.Context,
	iterator datalaketypes.DataLakeIterator,
	store *blockstore.Store,
	road uint64,
) error {
	value, err := nextValue(ctx, iterator, road)
	if err != nil {
		return fmt.Errorf("read block %d: %w", road, err)
	}
	block, err := blockstore.DecodeBlock(value)
	if err != nil {
		return fmt.Errorf("decode block %d: %w", road, err)
	}
	if uint64(block.QC().Height()) != road {
		return fmt.Errorf("the object of block %d holds block %d", road, block.QC().Height())
	}
	if err := store.WriteBlock(ctx, block); err != nil {
		return fmt.Errorf("write block %d: %w", road, err)
	}
	return nil
}

// installAppQC writes the AppQC of road, the next key of iterator, to store, after the AppProposal it holds when
// store lacks that.
func installAppQC(
	ctx context.Context,
	iterator datalaketypes.DataLakeIterator,
	store *blockstore.Store,
	road uint64,
	// True if store lacks the AppProposal of road.
	writeAppProposal bool,
) error {
	value, err := nextValue(ctx, iterator, road)
	if err != nil {
		return fmt.Errorf("read AppQC %d: %w", road, err)
	}
	appQC, err := types.AppQCConv.Unmarshal(value)
	if err != nil {
		return fmt.Errorf("decode AppQC %d: %w", road, err)
	}
	if uint64(appQC.Proposal().Height()) != road {
		return fmt.Errorf("the object of AppQC %d holds the AppQC of block %d", road, appQC.Proposal().Height())
	}
	if writeAppProposal {
		if err := store.WriteAppProposal(appQC.Proposal()); err != nil {
			return fmt.Errorf("write AppProposal %d: %w", road, err)
		}
	}
	if err := store.WriteAppQC(ctx, appQC); err != nil {
		return fmt.Errorf("write AppQC %d: %w", road, err)
	}
	return nil
}

// nextValue advances iterator and returns the value of its next key, which must be key.
func nextValue(ctx context.Context, iterator datalaketypes.DataLakeIterator, key uint64) ([]byte, error) {
	ok, err := iterator.Next(ctx)
	if err != nil {
		return nil, fmt.Errorf("iterate: %w", err)
	}
	if !ok || iterator.Key() != key {
		return nil, fmt.Errorf("key %d is not in the data lake", key)
	}
	value, err := iterator.Value(ctx)
	if err != nil {
		return nil, fmt.Errorf("read: %w", err)
	}
	return value, nil
}
