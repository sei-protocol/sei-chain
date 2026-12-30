// Package bootstrap opens and owns the set of databases a Giga node runs on.
package bootstrap

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/sei-protocol/sei-chain/giga/apphash/bud"
	"github.com/sei-protocol/sei-chain/giga/apphash/builder"
	"github.com/sei-protocol/sei-chain/giga/apphash/receipthash"
	"github.com/sei-protocol/sei-chain/giga/apphash/vault"
	"github.com/sei-protocol/sei-chain/sei-db/archive"
	"github.com/sei-protocol/sei-chain/sei-db/common/utils"
	"github.com/sei-protocol/sei-chain/sei-db/config"
	"github.com/sei-protocol/sei-chain/sei-db/controller"
	"github.com/sei-protocol/sei-chain/sei-db/datalake"
	receiptdb "github.com/sei-protocol/sei-chain/sei-db/receipt_db"
	"github.com/sei-protocol/sei-chain/sei-db/state_db/giga"
	gigatypes "github.com/sei-protocol/sei-chain/sei-db/state_db/giga/types"
	"github.com/sei-protocol/sei-chain/sei-db/state_db/sc/flatkv"
	"github.com/sei-protocol/sei-chain/sei-db/state_db/sc/flatkv/lthash"
	"github.com/sei-protocol/sei-chain/sei-db/state_db/sc/hashlog"
	"github.com/sei-protocol/sei-chain/sei-db/state_db/ss/undolog"
	"github.com/sei-protocol/sei-chain/sei-tendermint/autobahn/blockstore"
	"github.com/sei-protocol/sei-chain/sei-tendermint/autobahn/types"
	tmutils "github.com/sei-protocol/sei-chain/sei-tendermint/libs/utils"
	"github.com/sei-protocol/seilog"
)

var logger = seilog.NewLogger("db", "giga")

// GigaStorageManager owns every database a Giga node reads and writes, plus the
// checkpoint schedule and prune cycle that run above them.
type GigaStorageManager struct {
	// cfg is the config the stores were opened with.
	cfg *config.GigaStorageConfig

	// openHeight is the live state DB's version when the stores opened.
	openHeight uint64

	// blockStore.Close closes the block database it was built over.
	blockStore *blockstore.Store

	// receiptDB is nil when ReceiptDBConfig.Enable is false.
	receiptDB receiptdb.GigaReceiptStore

	// archive and archiveReader are nil when ArchiveConfig is nil.
	archive       archive.ArchivalStore
	archiveReader archive.ArchivalReader

	// Encapsulates all data lake stores. Appropriate operations on this object become no-ops if any of the data
	// lake stores are disabled.
	dataLake *datalake.GigaDataLake

	// stateDB owns the live state DB, the historical state DB and the state WAL they share, along
	// with the checkpoint schedule those stores run on.
	stateDB *giga.StateDB

	// gc runs the prune cycle over every store above.
	gc *controller.StorageGarbageCollector

	// localViewReferenceCounter holds the local reservations of the open read views, so that gc never prunes from
	// the local stores a block an open read view may read. It does not cover the archive.
	localViewReferenceCounter *controller.ViewReferenceCounter

	// appHashBuilder builds the app hash of each block from the hashes reported to it.
	appHashBuilder builder.AppHashBuilder

	// appHashVault holds the app hashes appHashBuilder stores.
	appHashVault vault.HashVault

	// receiptHasher reports the receipt hash of each executed block to appHashBuilder.
	receiptHasher *receipthash.ReceiptHasher

	// budHasher reports the BUD hash of each block the state DB commits to appHashBuilder.
	budHasher bud.BUDHasher

	// stateSyncProofExport writes state sync proof files once StartStateSyncProofExport starts it.
	stateSyncProofExport stateSyncProofExport

	// stateSyncUpload uploads state sync archives once StartStateSyncUpload starts it.
	stateSyncUpload stateSyncUpload
}

// NewGigaStorageManager opens every store a Giga node runs on, first aligning the state stores and the receipt
// store on the lowest height they, the app hash vault and the history archive hold (see alignStores()). It
// refuses to start when any store is ahead of a non-empty block store.
//
// The app hash builder's setup is completed at the aligned height. The builder halts the node before setup
// completes if the aligned state disagrees with the app hash it already stores for that height. A failed call
// closes every store it had opened.
func NewGigaStorageManager(ctx context.Context, cfg *config.GigaStorageConfig) (_ *GigaStorageManager, retErr error) {
	if err := cfg.Validate(); err != nil {
		return nil, fmt.Errorf("cannot open storage with invalid configs: %w", err)
	}
	if err := removeStateSyncUploadStaging(cfg.FlatKVConfig.DataDir); err != nil {
		return nil, err
	}
	timer := utils.NewLoggingPhaseTimer(logger)

	timer.SetPhase("block_store")
	blockStore, err := blockstore.New(cfg.BlockDBConfig)
	if err != nil {
		return nil, fmt.Errorf("open block db: %w", err)
	}
	defer closeOnFailure(&retErr, "block store", blockStore.Close)

	blockStoreHead, err := blockStore.GetLatestBlock()
	if err != nil {
		return nil, fmt.Errorf("read block store head: %w", err)
	}
	timer.SetPhase("store_heads")
	if err := logPreviousShutdown(cfg.RunningMarkerPath); err != nil {
		return nil, fmt.Errorf("check how the previous node shut down: %w", err)
	}
	heads, err := readStoreHeads(cfg)
	if err != nil {
		return nil, fmt.Errorf("read the store heads: %w", err)
	}

	if err := assertInvariants(cfg, blockStoreHead, heads); err != nil {
		return nil, fmt.Errorf("assert storage invariants: %w", err)
	}
	target := recoveryTarget(heads)
	timer.SetPhase("archive")
	// An empty archive starts at the block the node executes next: the one after target, or on a fresh chain
	// the giga activation height.
	archiveStore, archiveReader, err := openArchive(ctx, cfg, max(target+1, cfg.AppHashBuilderConfig.GigaActivationHeight))
	if err != nil {
		return nil, fmt.Errorf("open archive: %w", err)
	}
	if archiveStore != nil {
		defer closeOnFailure(&retErr, "archive", archiveStore.Close)
		defer closeOnFailure(&retErr, "archive reader", archiveReader.Close)
		// The archive is never rolled back, so the stores align at or below its head and the node executes the
		// blocks it lacks again. Like the app hash vault's, its head counts even when it is 0.
		target = min(target, archiveStore.LatestBlock())
	}
	timer.SetPhase("align_stores")
	if err := alignStores(ctx, cfg, target); err != nil {
		return nil, fmt.Errorf("align stores: %w", err)
	}

	timer.SetPhase("app_hash_vault")
	hashVault, err := vault.NewStandardHashVault(cfg.AppHashBuilderConfig.HashVaultConfig,
		cfg.AppHashBuilderConfig.ChainID, cfg.AppHashBuilderConfig.GigaActivationHeight)
	if err != nil {
		return nil, fmt.Errorf("open hash vault: %w", err)
	}
	defer closeOnFailure(&retErr, "app hash vault", hashVault.Close)

	timer.SetPhase("data_lake")
	// Before the app hash builder, which writes to it from its setup on, and the garbage collector, which could
	// prune a record the data lake still lacks while it is being written.
	nextBlock, nextAppQC := blockStoreNextRoadBlockNumbers(
		blockStore, types.RoadHeight(cfg.AppHashBuilderConfig.GigaActivationHeight))
	dataLake, err := datalake.NewGigaDataLake(ctx, cfg.DataLakeConfig, nextBlock, nextAppQC, target)
	if err != nil {
		return nil, fmt.Errorf("open data lake: %w", err)
	}
	defer closeOnFailure(&retErr, "data lake", dataLake.Close)
	timer.SetPhase("repair_block_data_lake")
	if err := dataLake.RepairBlocks(ctx, blockStore); err != nil {
		return nil, fmt.Errorf("repair the block data lake: %w", err)
	}
	timer.SetPhase("repair_app_hash_data_lake")
	// Before the app hash builder opens over the hash vault, since the repair needs the vault to itself.
	err = dataLake.RepairAppHashes(ctx, hashVault, cfg.AppHashBuilderConfig.GigaActivationHeight, target)
	if err != nil {
		return nil, fmt.Errorf("repair the app hash data lake: %w", err)
	}

	timer.SetPhase("app_hash_builder")
	appHashBuilder, err := builder.NewStandardAppHashBuilder(ctx, *cfg.AppHashBuilderConfig, hashVault, dataLake)
	if err != nil {
		return nil, fmt.Errorf("open app hash builder: %w", err)
	}
	defer closeOnFailure(&retErr, "app hash builder", appHashBuilder.Close)

	timer.SetPhase("receipt_hasher")
	receiptHasher, err := receipthash.NewReceiptHasher(
		ctx, *cfg.ReceiptHasherConfig, appHashBuilder.ReportReceiptHash)
	if err != nil {
		return nil, fmt.Errorf("open receipt hasher: %w", err)
	}
	defer closeOnFailure(&retErr, "receipt hasher", receiptHasher.Close)

	timer.SetPhase("bud_hasher")
	budHasher, err := bud.NewStandardBUDHasher(ctx, *cfg.BUDHasherConfig, appHashBuilder.ReportBUDHash)
	if err != nil {
		return nil, fmt.Errorf("open BUD hasher: %w", err)
	}
	defer closeOnFailure(&retErr, "BUD hasher", budHasher.Close)

	timer.SetPhase("state_db")
	stateDB, err := openStateDB(ctx, cfg, budHasher, dataLake)
	if err != nil {
		return nil, fmt.Errorf("open the state DB: %w", err)
	}
	defer closeOnFailure(&retErr, "state DB", stateDB.Close)
	height := uint64(stateDB.LiveStateDB().Version()) //nolint:gosec // live state DB versions are never negative
	timer.SetPhase("repair_state_changes_data_lake")
	if err := dataLake.RepairStateChanges(ctx, stateDB.WAL(), height); err != nil {
		return nil, fmt.Errorf("repair the state changes data lake: %w", err)
	}

	timer.SetPhase("receipt_store")
	// An empty receipt store starts at the block the node executes next, the first it will hold.
	receiptDB, err := openReceiptStore(cfg, max(target+1, cfg.AppHashBuilderConfig.GigaActivationHeight))
	if err != nil {
		return nil, fmt.Errorf("open receipt store: %w", err)
	}
	if receiptDB != nil {
		defer closeOnFailure(&retErr, "receipt store", receiptDB.Close)
	}

	timer.SetPhase("app_hash_builder_setup")
	if err := connectLiveStateDBToAppHashBuilder(ctx, stateDB, appHashBuilder, height); err != nil {
		return nil, fmt.Errorf("connect the live state DB to the app hash builder: %w", err)
	}
	if err := appHashBuilder.SetupComplete(ctx, height); err != nil {
		return nil, fmt.Errorf("complete the app hash builder setup at block %d: %w", height, err)
	}

	timer.SetPhase("gc")
	firstLocalBlockHeight := uint64(blockStore.First())
	if stateDB.HistoricalStateDB() != nil {
		firstLocalBlockHeight = max(
			firstLocalBlockHeight,
			tmutils.Clamp[uint64](stateDB.HistoricalStateDB().GetEarliestVersion()))
	}
	if receiptDB != nil {
		firstLocalBlockHeight = max(firstLocalBlockHeight, receiptDB.EarliestVersion())
	}
	localViewReferenceCounter := controller.NewViewReferenceCounter(
		cfg.PruningConfig.StaleViewThreshold, firstLocalBlockHeight)
	gc, err := controller.NewStorageGarbageCollector(
		ctx,
		cfg.PruningConfig,
		gigaPrunableStores(stateDB, receiptDB, blockStore, hashVault, dataLake),
		localViewReferenceCounter)
	if err != nil {
		return nil, fmt.Errorf("start storage garbage collector: %w", err)
	}
	defer closeOnFailure(&retErr, "storage garbage collector", gc.Close)
	if err := createRunningMarker(cfg.RunningMarkerPath); err != nil {
		return nil, fmt.Errorf("mark the stores as held open: %w", err)
	}
	timer.Log("Opened storage", "height", height)

	return &GigaStorageManager{
		cfg:                       cfg,
		openHeight:                height,
		blockStore:                blockStore,
		receiptDB:                 receiptDB,
		archive:                   archiveStore,
		archiveReader:             archiveReader,
		dataLake:                  dataLake,
		stateDB:                   stateDB,
		gc:                        gc,
		localViewReferenceCounter: localViewReferenceCounter,
		appHashBuilder:            appHashBuilder,
		appHashVault:              hashVault,
		receiptHasher:             receiptHasher,
		budHasher:                 budHasher,
	}, nil
}

// openStateDB opens every store a StateDB owns, recovers them onto the state WAL's head, and assembles them into a
// StateDB.
func openStateDB(
	ctx context.Context,
	cfg *config.GigaStorageConfig,
	// The hasher each block the state DB commits is submitted to.
	budHasher bud.BUDHasher,
	// Receives the state changes of each block the state DB commits.
	dataLake *datalake.GigaDataLake,
) (_ *giga.StateDB, retErr error) {
	timer := utils.NewLoggingPhaseTimer(logger)
	timer.SetPhase("live_state_db")
	liveStateDB, err := flatkv.OpenLiveStateDB(ctx, cfg.FlatKVConfig)
	if err != nil {
		return nil, fmt.Errorf("open the live state DB: %w", err)
	}
	defer closeOnFailure(&retErr, "live state DB", liveStateDB.Close)
	timer.SetPhase("state_wal")
	wal, err := flatkv.OpenStateWAL(cfg.FlatKVConfig)
	if err != nil {
		return nil, fmt.Errorf("open the state WAL: %w", err)
	}
	defer closeOnFailure(&retErr, "state WAL", wal.Close)

	timer.SetPhase("catch_up")
	if err := flatkv.CatchUpToStateWAL(ctx, liveStateDB, wal); err != nil {
		return nil, fmt.Errorf("catch the live state DB up to the state WAL: %w", err)
	}
	checkpointer := controller.NewCheckpointScheduler(cfg.CheckpointConfig)
	liveStateDB.SetCheckpointScheduler(checkpointer)

	var historicalStateDB gigatypes.HistoricalStateStore
	if cfg.SSConfig.Enable {
		timer.SetPhase("historical_state_db")
		historicalStateDB, err = undolog.Open(cfg.SSConfig.EVMDBDirectory, cfg.SSConfig)
		if err != nil {
			return nil, fmt.Errorf("open the historical state DB: %w", err)
		}
		defer closeOnFailure(&retErr, "historical state DB", historicalStateDB.Close)

		timer.SetPhase("historical_state_db_catch_up")
		if err := catchUpHistoricalStateDB(liveStateDB, historicalStateDB, wal); err != nil {
			return nil, fmt.Errorf("catch the historical state DB up to the live state DB: %w", err)
		}
		if liveStateDB.Version() != 0 {
			// Over an empty live state DB, the first commit hands over the view instead: the live state DB
			// may still be seeded, and seeding waits for a flush that the view would hold back forever.
			if err := historicalStateDB.Resume(liveStateDB.Version(), liveStateDB.OpenView()); err != nil {
				return nil, fmt.Errorf("resume the historical state DB at block %d: %w",
					liveStateDB.Version(), err)
			}
		}
	}

	stateDB := giga.NewStateDB(liveStateDB, historicalStateDB, wal, checkpointer, budHasher, dataLake)
	timer.Log("Opened the state DB")
	return stateDB, nil
}

// Returns the road block numbers of the next block and the next AppQC the block store takes. An empty block store
// takes the chain's initial height for both.
func blockStoreNextRoadBlockNumbers(
	blockStore *blockstore.Store,
	// The chain's initial height.
	initialHeight types.RoadHeight,
) (nextBlock types.RoadHeight, nextAppQC types.RoadHeight) {
	status, hasBlocks := blockStore.Status().Get()
	if !hasBlocks {
		// The block store is empty only at genesis: any other start bootstraps it through state sync, which
		// seeds it before the data lake opens. So the node writes the initial height first.
		return initialHeight, initialHeight
	}
	return status.NextBlock, status.NextAppQC
}

// connectLiveStateDBToAppHashBuilder hands appHashBuilder the state hash of block height, which the live state DB
// stands at, then of every block it commits after. The app hash builder checks the first hash against the app hash
// it already stores for that block, and halts the node on a mismatch before its setup completes.
func connectLiveStateDBToAppHashBuilder(
	ctx context.Context,
	stateDB *giga.StateDB,
	appHashBuilder builder.AppHashBuilder,
	// The block the live state DB stands at.
	height uint64,
) error {
	reportStateHash := func(ctx context.Context, _ int64, hash *lthash.BlockHash) error {
		height := uint64(hash.BlockNumber) //nolint:gosec // block heights are never negative
		stateHash := hash.Global.Checksum()
		componentHashes := hashlog.FlatKVComponentHashes(hash)
		if err := appHashBuilder.ReportStateHash(ctx, height, stateHash, componentHashes); err != nil {
			return fmt.Errorf("report the state hash of block %d: %w", height, err)
		}
		return nil
	}
	// The blocks the live state DB replayed at open are hashed in the background. Registering before their hashes
	// are delivered would hand back an earlier block's hash than the one it stands at.
	if err := stateDB.LiveStateDB().FlushHashes(); err != nil {
		return fmt.Errorf("wait for the live state DB's state hashes: %w", err)
	}
	current, err := stateDB.RegisterHashListener(reportStateHash)
	if err != nil {
		return fmt.Errorf("register the app hash builder for state hashes: %w", err)
	}
	//nolint:gosec // block heights are never negative
	if currentHeight := uint64(current.BlockNumber); currentHeight != height {
		return fmt.Errorf("the live state DB stands at block %d, but its newest state hash is of block %d",
			height, currentHeight)
	}
	// Nothing commits before the storage manager is returned, so no delivery can precede this one.
	if err := reportStateHash(ctx, current.BlockNumber, &current); err != nil {
		return fmt.Errorf("report the state hash of block %d: %w", height, err)
	}
	return nil
}

// closeOnFailure closes a store when the function that opened it goes on to fail.
func closeOnFailure(
	// The opening function's error. A close error is joined into it.
	retErr *error,
	// The store's name, for the close error.
	name string,
	// Closes the store.
	closeStore func() error,
) {
	if *retErr == nil {
		return
	}
	if err := closeStore(); err != nil {
		*retErr = errors.Join(*retErr, fmt.Errorf("close %s: %w", name, err))
	}
}

// gigaPrunableStores returns the stores the garbage collector prunes.
func gigaPrunableStores(
	stateDB *giga.StateDB,
	// Nil when receipts are disabled.
	receiptDB receiptdb.GigaReceiptStore,
	blockStore *blockstore.Store,
	hashVault vault.HashVault,
	dataLake *datalake.GigaDataLake,
) controller.GigaPrunableStores {
	stores := controller.GigaPrunableStores{
		LiveStateStore:       stateDB.LiveStateDB(),
		StateWAL:             stateDB.WAL(),
		HistoricalStateStore: stateDB.HistoricalStateDB(),
		ReceiptStore:         receiptDB,
		BlockStore:           blockStore,
		HashVault:            hashVault,
	}
	// A nil lake pointer must stay out of its interface field, which would otherwise be non-nil.
	if lake := dataLake.BlockDataLake(); lake != nil {
		stores.BlockDataLake = lake
	}
	if lake := dataLake.StateChangesDataLake(); lake != nil {
		stores.StateChangesDataLake = lake
	}
	if lake := dataLake.AppHashDataLake(); lake != nil {
		stores.AppHashDataLake = lake
	}
	return stores
}

// BlockStore returns the block ledger consensus reads and writes.
func (m *GigaStorageManager) BlockStore() *blockstore.Store { return m.blockStore }

// ReceiptDB returns the receipt store, or nil when receipts are disabled.
func (m *GigaStorageManager) ReceiptDB() receiptdb.GigaReceiptStore { return m.receiptDB }

// ChainReader returns the reader of the blocks, transactions, receipts and logs of the blocks this node has
// executed, or nil when receipts are disabled.
//
// Deprecated: new readers use GetReadView() or GetReadViewRange().
func (m *GigaStorageManager) ChainReader() *ChainReader {
	if m.receiptDB == nil {
		return nil
	}
	return NewChainReader(m.blockStore, m.receiptDB, m.archiveReader)
}

// StateReader returns the reader of the EVM state after a committed block.
//
// Deprecated: new readers use GetReadView() or GetReadViewRange().
func (m *GigaStorageManager) StateReader() *StateReader {
	return NewStateReader(m.stateDB, m.archiveReader)
}

// Archive returns the history archive, or nil when no archive is configured.
func (m *GigaStorageManager) Archive() archive.ArchivalStore { return m.archive }

// StateDB returns the Giga state DB over the state WAL, the live state DB and the historical state DB.
func (m *GigaStorageManager) StateDB() *giga.StateDB { return m.stateDB }

// AppHashBuilder returns the app hash builder.
func (m *GigaStorageManager) AppHashBuilder() builder.AppHashBuilder { return m.appHashBuilder }

// ReceiptHasher returns the hasher that reports the receipt hash of each executed block to the app hash builder.
func (m *GigaStorageManager) ReceiptHasher() *receipthash.ReceiptHasher { return m.receiptHasher }

// GetReadView is equivalent to GetReadViewRange(FirstBlockHeightAvailable, LatestBlockHeightAvailable), except
// that a status other than BlockFound is returned as an error.
func (m *GigaStorageManager) GetReadView(
	// Names the caller that opens the view, for reports of views held open too long.
	callerName string,
) (StorageReadView, error) {
	view, status, err := m.GetReadViewRange(callerName, FirstBlockHeightAvailable, LatestBlockHeightAvailable)
	if err != nil {
		return nil, fmt.Errorf("open a read view over every available block: %w", err)
	}
	if status != BlockFound {
		return nil, fmt.Errorf("open a read view over every available block: unexpected status %d", status)
	}
	return view, nil
}

// GetReadViewRange opens a read view over the provided range of blocks. It returns a view only when the status is
// BlockFound. The caller is responsible for closing a non-nil view when it is done using it. Failure to do so may
// lead to a fatal resource leak.
func (m *GigaStorageManager) GetReadViewRange(
	// Names the caller that opens the view, for reports of views held open too long.
	callerName string,
	// The first block of the view, inclusive, or FirstBlockHeightAvailable.
	firstBlockHeight uint64,
	// The last block of the view, inclusive, or LatestBlockHeightAvailable.
	lastBlockHeight uint64,
) (StorageReadView, BlockStatus, error) {
	if m.receiptDB == nil {
		return nil, 0, errors.New("open a read view: the receipt store is disabled")
	}
	if m.stateDB.HistoricalStateDB() == nil {
		return nil, 0, errors.New("open a read view: the historical state DB is disabled")
	}
	if firstBlockHeight != FirstBlockHeightAvailable && lastBlockHeight != LatestBlockHeightAvailable &&
		firstBlockHeight > lastBlockHeight {
		return nil, 0, fmt.Errorf(
			"open a read view: block range [%d, %d] is empty", firstBlockHeight, lastBlockHeight)
	}

	lastAvailableBlockHeight, err := m.lastLocalBlock()
	if err != nil {
		return nil, 0, fmt.Errorf("open a read view: %w", err)
	}

	localReservationSerial, firstLocalBlockHeight := m.localViewReferenceCounter.Reserve(callerName, time.Now())
	// The archive extends the available blocks below the local stores when it holds every block up to them.
	firstAvailableBlockHeight := firstLocalBlockHeight
	if m.archiveReader != nil && m.archiveReader.FirstBlock() < firstLocalBlockHeight &&
		m.archiveReader.LatestBlock()+1 >= firstLocalBlockHeight {
		firstAvailableBlockHeight = m.archiveReader.FirstBlock()
	}

	resolvedFirstBlockHeight := firstBlockHeight
	if firstBlockHeight == FirstBlockHeightAvailable {
		resolvedFirstBlockHeight = firstAvailableBlockHeight
	}
	resolvedLastBlockHeight := lastBlockHeight
	if lastBlockHeight == LatestBlockHeightAvailable {
		resolvedLastBlockHeight = lastAvailableBlockHeight
	}

	// Both bounds must lie in [firstAvailableBlockHeight, lastAvailableBlockHeight]. Block 0 has no data, so a view
	// may start at it whenever block 1 is available.
	var status BlockStatus
	switch {
	case resolvedFirstBlockHeight > lastAvailableBlockHeight || resolvedLastBlockHeight > lastAvailableBlockHeight:
		status = BlockAboveHead
	case max(resolvedFirstBlockHeight, 1) < firstAvailableBlockHeight ||
		resolvedLastBlockHeight < firstAvailableBlockHeight:
		status = BlockPruned
	default:
		status = BlockFound
	}
	if status != BlockFound {
		m.localViewReferenceCounter.Release(localReservationSerial)
		return nil, status, nil
	}

	view := newStorageReadView(
		resolvedFirstBlockHeight,
		resolvedLastBlockHeight,
		localReservationSerial,
		m.localViewReferenceCounter,
		m.stateDB,
		m.receiptDB,
		m.blockStore,
		m.archiveReader)
	return view, BlockFound, nil
}

// lastLocalBlock returns the last block that the block store, the receipt store and the historical state DB all
// hold.
func (m *GigaStorageManager) lastLocalBlock() (uint64, error) {
	blockHead, err := m.blockStore.GetLatestBlock()
	if err != nil {
		return 0, fmt.Errorf("read the block store's latest block: %w", err)
	}
	return min(
		blockHead,
		m.receiptDB.LatestVersion(),
		tmutils.Clamp[uint64](m.stateDB.HistoricalStateDB().GetLatestVersion())), nil
}

// Close brings every store to the same block, closes them, and records a clean shutdown if both succeed. No block
// may be committed during or after the call.
func (m *GigaStorageManager) Close() error {
	var errs error
	if err := m.flushStores(); err != nil {
		errs = fmt.Errorf("bring the stores to the same block: %w", err)
	}

	timer := utils.NewLoggingPhaseTimer(logger)
	timer.SetPhase("state_sync_upload")
	m.stateSyncUpload.stop()
	timer.SetPhase("state_sync_proof_export")
	// Before the block store, which the export reads.
	m.stateSyncProofExport.stop()
	timer.SetPhase("gc")
	if err := m.gc.Close(); err != nil {
		errs = errors.Join(errs, fmt.Errorf("close storage garbage collector: %w", err))
	}
	timer.SetPhase("block_store")
	// blockStore.Close closes the block database it was built over, so closing that here as well
	// would be a double close.
	if err := m.blockStore.Close(); err != nil {
		errs = errors.Join(errs, fmt.Errorf("close block store: %w", err))
	}
	if m.receiptDB != nil {
		timer.SetPhase("receipt_store")
		if err := m.receiptDB.Close(); err != nil {
			errs = errors.Join(errs, fmt.Errorf("close receipt store: %w", err))
		}
	}
	if m.archive != nil {
		timer.SetPhase("archive")
		if err := m.archive.Close(); err != nil {
			errs = errors.Join(errs, fmt.Errorf("close archive: %w", err))
		}
	}
	if m.archiveReader != nil {
		if err := m.archiveReader.Close(); err != nil {
			errs = errors.Join(errs, fmt.Errorf("close archive reader: %w", err))
		}
	}
	timer.SetPhase("state_db")
	if err := m.stateDB.Close(); err != nil {
		errs = errors.Join(errs, fmt.Errorf("close state DB: %w", err))
	}
	timer.SetPhase("receipt_hasher")
	// Before the builder, which it reports into until it stops.
	if err := m.receiptHasher.Close(); err != nil {
		errs = errors.Join(errs, fmt.Errorf("close receipt hasher: %w", err))
	}
	timer.SetPhase("bud_hasher")
	// After the state DB, which submits to it, and before the builder, which it reports into until it stops.
	if err := m.budHasher.Close(); err != nil {
		errs = errors.Join(errs, fmt.Errorf("close BUD hasher: %w", err))
	}
	timer.SetPhase("app_hash_builder")
	// After the state DB, whose hash listeners report into the builder until they stop.
	if err := m.appHashBuilder.Close(); err != nil {
		errs = errors.Join(errs, fmt.Errorf("close app hash builder: %w", err))
	}
	timer.SetPhase("data_lake")
	// After the state DB and the builder, which write to it until they stop, and the garbage collector, which reads
	// it.
	if err := m.dataLake.Close(); err != nil {
		errs = errors.Join(errs, fmt.Errorf("close data lake: %w", err))
	}
	timer.SetPhase("app_hash_vault")
	// After the builder, which stores into it until it stops.
	if err := m.appHashVault.Close(); err != nil {
		errs = errors.Join(errs, fmt.Errorf("close app hash vault: %w", err))
	}
	timer.Log("Closed storage")
	if errs == nil {
		if err := m.removeRunningMarker(); err != nil {
			errs = fmt.Errorf("record a clean shutdown: %w", err)
		}
	}
	return errs
}
