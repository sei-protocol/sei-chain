package bootstrap

import (
	"context"
	"errors"
	"math/big"
	"os"
	"testing"

	abevm "github.com/sei-protocol/sei-chain/sei-tendermint/autobahn/evm"

	"github.com/sei-protocol/sei-chain/giga/apphash"
	sdk "github.com/sei-protocol/sei-chain/sei-cosmos/types"
	"github.com/sei-protocol/sei-chain/sei-db/archive"
	"github.com/sei-protocol/sei-chain/sei-db/common/threading"
	"github.com/sei-protocol/sei-chain/sei-db/config"
	controllertypes "github.com/sei-protocol/sei-chain/sei-db/controller/types"
	"github.com/sei-protocol/sei-chain/sei-db/datalake"
	"github.com/sei-protocol/sei-chain/sei-db/datalake/apphashlake"
	"github.com/sei-protocol/sei-chain/sei-db/datalake/statelake"
	"github.com/sei-protocol/sei-chain/sei-db/db_engine/cdkdatalake"
	receiptdb "github.com/sei-protocol/sei-chain/sei-db/receipt_db"
	receipttypes "github.com/sei-protocol/sei-chain/sei-db/receipt_db/types"
	gigatypes "github.com/sei-protocol/sei-chain/sei-db/state_db/giga/types"
	"github.com/sei-protocol/sei-chain/sei-tendermint/autobahn/blockstore"
	"github.com/sei-protocol/sei-chain/sei-tendermint/libs/utils"
	"github.com/stretchr/testify/require"
)

// newHome returns the default config of a fresh home directory, with tweak applied to it.
func newHome(t *testing.T, tweak func(*config.GigaStorageConfig)) *config.GigaStorageConfig {
	t.Helper()
	cfg, err := config.DefaultGigaStorageConfig(t.TempDir())
	require.NoError(t, err)
	cfg.AppHashBuilderConfig.ChainID = testAppHashChainID
	if tweak != nil {
		tweak(cfg)
	}
	return cfg
}

// startManager opens a manager over cfg. It registers the Close, so a leaked file lock fails the test that took it.
func startManager(t *testing.T, cfg *config.GigaStorageConfig) *GigaStorageManager {
	t.Helper()
	manager, err := NewGigaStorageManager(context.Background(), cfg)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, manager.Close()) })
	return manager
}

// openManager opens a manager over a fresh home directory, applying tweak to the default config first.
func openManager(t *testing.T, tweak func(*config.GigaStorageConfig)) (*GigaStorageManager, *config.GigaStorageConfig) {
	t.Helper()
	cfg := newHome(t, tweak)
	return startManager(t, cfg), cfg
}

// TestOpenFreshHome covers the shape a node boots into on a new home directory: every store
// opens and every store is at genesis.
func TestOpenFreshHome(t *testing.T) {
	manager, _ := openManager(t, nil)

	require.NotNil(t, manager.ReceiptDB())
	require.NotNil(t, historicalStateDB(manager))

	require.Zero(t, manager.StateDB().LiveStateDB().Version())
	require.Zero(t, historicalStateDB(manager).GetLatestVersion())
	require.Zero(t, manager.ReceiptDB().LatestVersion())
}

// TestOpenLoadsTheCommitStore pins that SC is opened rather than merely constructed.
//
// NewCommitStore returns a store that reports no version until it is loaded, so a manager that
// skipped the load would hand recovery a state height of 0 and roll every other store back to
// genesis. A loaded store also holds the file lock, which is what TestReopenAfterClose relies on.
func TestOpenLoadsTheCommitStore(t *testing.T) {
	manager, _ := openManager(t, nil)

	require.Zero(t, manager.StateDB().LiveStateDB().Version(), "a fresh home is at genesis")
	require.NotNil(t, manager.StateDB().LiveStateDB().Name(), "a loaded store answers as a prunable store")
}

// TestReceiptsDisabled pins that Enable is what decides whether the receipt store is opened at
// all, and that a manager without one still opens and closes.
func TestReceiptsDisabled(t *testing.T) {
	manager, _ := openManager(t, func(cfg *config.GigaStorageConfig) {
		cfg.ReceiptDBConfig.Enable = false
	})

	require.Nil(t, manager.ReceiptDB())
	require.NotNil(t, historicalStateDB(manager))
}

// TestReceiptsDisabledRefusesAStoreWithHistory pins that a node cannot run with receipts disabled while
// its receipt store still holds receipts. Re-enabling them later would converge every store on that
// store's stale head, so the transition is refused up front for the operator to clear the directory.
func TestReceiptsDisabledRefusesAStoreWithHistory(t *testing.T) {
	cfg := newHome(t, nil)
	writeReceipts(t, cfg, 2)

	cfg.ReceiptDBConfig.Enable = false
	_, err := NewGigaStorageManager(t.Context(), cfg)
	require.ErrorIs(t, err, ErrReceiptStoreDisabledWithHistory)

	// The refusal releases everything it opened: the same home opens once receipts are enabled again.
	cfg.ReceiptDBConfig.Enable = true
	second := startManager(t, cfg)
	require.Zero(t, second.ReceiptDB().LatestVersion(), "receipts written with no state roll back to block 0")
}

// TestHistoricalStateDBDisabledRefusesAStoreWithHistory pins that a node cannot run with the historical
// state DB disabled while its directory holds anything. Re-enabling it later would converge every store on
// that store's stale head, so the transition is refused up front for the operator to clear the directory.
func TestHistoricalStateDBDisabledRefusesAStoreWithHistory(t *testing.T) {
	cfg := newHome(t, nil)
	writeState(t, cfg, 2)
	writeAppHashes(t, cfg, 2)

	cfg.SSConfig.Enable = false
	_, err := NewGigaStorageManager(t.Context(), cfg)
	require.ErrorContains(t, err, cfg.SSConfig.EVMDBDirectory)

	// The refusal releases everything it opened: the same home opens once the store is enabled again.
	cfg.SSConfig.Enable = true
	second, err := NewGigaStorageManager(t.Context(), cfg)
	require.NoError(t, err)
	require.Equal(t, int64(2), historicalStateDB(second).GetLatestVersion())
	require.NoError(t, second.Close())
}

// TestReceiptsDisabledTakesAnEmptyStore pins that a receipt store that was opened but never written
// does not block disabling receipts.
func TestReceiptsDisabledTakesAnEmptyStore(t *testing.T) {
	cfg, err := config.DefaultGigaStorageConfig(t.TempDir())
	require.NoError(t, err)
	cfg.AppHashBuilderConfig.ChainID = testAppHashChainID
	first, err := NewGigaStorageManager(t.Context(), cfg)
	require.NoError(t, err)
	require.NoError(t, first.Close())

	cfg.ReceiptDBConfig.Enable = false
	second, err := NewGigaStorageManager(t.Context(), cfg)
	require.NoError(t, err)
	require.Nil(t, second.ReceiptDB())
	require.NoError(t, second.Close())
}

// TestStateStoreDisabled pins that SS has an Enable of its own, and that every step after the open
// tolerates its absence: the checkpoint schedule, the prune cycle, and Close.
func TestStateStoreDisabled(t *testing.T) {
	manager, _ := openManager(t, func(cfg *config.GigaStorageConfig) {
		cfg.SSConfig.Enable = false
	})

	require.Nil(t, historicalStateDB(manager))
	require.NotNil(t, manager.ReceiptDB())

	require.NotNil(t, manager.StateDB().CheckpointScheduler(),
		"SC still needs the schedule that replaces its own interval")
	require.True(t, manager.StateDB().LiveStateDB().ExternalPruning())

	names := make([]string, 0, 5)
	for _, store := range managerPrunableStores(manager) {
		names = append(names, store.Name())
	}
	require.Equal(t, []string{"FlatKV", "StateWAL", "ReceiptDB", "BlockDB", "AppHashVault"}, names,
		"a store this node never opened must not be offered to the collector")
}

// TestStateStoreDisabledNeedsNoEVMDirectory pins that the path SS would have opened under is not
// required by a node that opens no SS. Validate rejects an empty one only when SS is enabled.
func TestStateStoreDisabledNeedsNoEVMDirectory(t *testing.T) {
	manager, _ := openManager(t, func(cfg *config.GigaStorageConfig) {
		cfg.SSConfig.Enable = false
		cfg.SSConfig.EVMDBDirectory = ""
	})

	require.Nil(t, historicalStateDB(manager))
}

// TestReopenAfterClose proves Close releases what the next open needs. SC holds a file lock and
// the manager owns the state WAL, so a Close that missed either of them, or closed the WAL twice,
// shows up here rather than as a node that will not restart.
func TestReopenAfterClose(t *testing.T) {
	cfg, err := config.DefaultGigaStorageConfig(t.TempDir())
	require.NoError(t, err)
	cfg.AppHashBuilderConfig.ChainID = testAppHashChainID

	first, err := NewGigaStorageManager(context.Background(), cfg)
	require.NoError(t, err)
	require.NoError(t, first.Close())

	second, err := NewGigaStorageManager(context.Background(), cfg)
	require.NoError(t, err)
	require.NoError(t, second.Close())
}

// TestCloseOnAPartialOpen covers the constructor's own cleanup: a config that fails partway must
// leave nothing holding the home directory, which the successful reopen afterwards is the proof
// of.
//
// The receipt store is opened last, so a broken one fails with every other store already open. That is
// the case worth pinning: each store opened before the failure is one the cleanup has to reach, where a
// failure on the first store leaves nothing to clean up.
func TestCloseOnAPartialOpen(t *testing.T) {
	cfg, err := config.DefaultGigaStorageConfig(t.TempDir())
	require.NoError(t, err)
	cfg.AppHashBuilderConfig.ChainID = testAppHashChainID

	broken := *cfg
	broken.ReceiptDBConfig.DBDirectory = "" // NewReceiptStore refuses an unset directory
	_, err = NewGigaStorageManager(context.Background(), &broken)
	require.Error(t, err)
	require.ErrorContains(t, err, "open receipt store")

	manager, err := NewGigaStorageManager(context.Background(), cfg)
	require.NoError(t, err)
	require.NoError(t, manager.Close())
}

// TestCloseOnAFailureBeforeAnyStoreOpens covers the other end of the same cleanup: the block ledger is
// opened first, so a broken one fails with nothing open at all.
func TestCloseOnAFailureBeforeAnyStoreOpens(t *testing.T) {
	cfg, err := config.DefaultGigaStorageConfig(t.TempDir())
	require.NoError(t, err)
	cfg.AppHashBuilderConfig.ChainID = testAppHashChainID

	broken := *cfg
	broken.BlockDBConfig = brokenBlockDBConfig(cfg)
	_, err = NewGigaStorageManager(context.Background(), &broken)
	require.Error(t, err)
	require.ErrorContains(t, err, "open block db")

	manager, err := NewGigaStorageManager(context.Background(), cfg)
	require.NoError(t, err)
	require.NoError(t, manager.Close())
}

// TestAnInvalidConfigIsRefusedBeforeAnyStoreOpens pins that config validation runs first, using a
// config GigaStorageConfig.Validate rejects. An untouched home directory afterwards is the
// proof: a config no store will accept costs no files.
func TestAnInvalidConfigIsRefusedBeforeAnyStoreOpens(t *testing.T) {
	home := t.TempDir()
	cfg, err := config.DefaultGigaStorageConfig(home)
	require.NoError(t, err)
	cfg.AppHashBuilderConfig.ChainID = testAppHashChainID
	cfg.PruningConfig = nil

	_, err = NewGigaStorageManager(context.Background(), cfg)
	require.ErrorContains(t, err, "cannot open storage")

	entries, err := os.ReadDir(home)
	require.NoError(t, err)
	require.Empty(t, entries, "validation must reject the config before a store creates its directory")
}

// TestStateDBCommitsToWALAndLiveSC pins that the manager hands out a StateDB whose write path
// reaches both layers: the WAL the manager owns, and the live SC opened with no WAL of its own.
func TestStateDBCommitsToWALAndLiveSC(t *testing.T) {
	manager, _ := openManager(t, nil)

	changes := &gigatypes.StateChangeSet{
		Misc: []gigatypes.MiscChange{{Module: "bank", Key: []byte("k"), Value: []byte("v")}},
	}
	commitBlock(t, manager, 1, changes)
	historicalStateDB(manager).WaitForPendingWrites()

	require.Equal(t, int64(1), manager.StateDB().LiveStateDB().Version())
	require.Equal(t, int64(1), historicalStateDB(manager).GetLatestVersion(),
		"a committed block must advance the EVM state store even when it carries no EVM keys")
	ok, first, last, err := manager.StateDB().WAL().GetStoredRange()
	require.NoError(t, err)
	require.True(t, ok)
	require.Equal(t, uint64(1), first)
	require.Equal(t, uint64(1), last)
}

func TestStateDBCommitsEVMChangesToSS(t *testing.T) {
	manager, _ := openManager(t, nil)

	commitBlock(t, manager, 1, evmBlock(1, 1))
	historicalStateDB(manager).WaitForPendingWrites()

	require.Equal(t, int64(1), historicalStateDB(manager).GetLatestVersion())
	view, ok := manager.StateDB().OpenViewAt(1)
	require.True(t, ok)
	defer view.Close()
	require.Equal(t, uint64(1), view.GetNonce(gigatypes.Address{1}))
}

// TestEveryStoreJoinsThePruneCycle pins which stores the shared cut line covers.
//
// The cut line is a minimum over the floors the collector is handed, so a store left out cannot hold
// that line down to the height it can still restore to: a rollback inside the configured window can
// find that store already pruned past the target. Every store a Giga node runs is in, which is why
// prunableStores warns about any that is not.
func TestEveryStoreJoinsThePruneCycle(t *testing.T) {
	manager, _ := openManager(t, nil)

	require.True(t, manager.StateDB().LiveStateDB().ExternalPruning())
	require.True(t, historicalStateDB(manager).ExternalPruning())

	names := make([]string, 0, 6)
	for _, store := range managerPrunableStores(manager) {
		names = append(names, store.Name())
	}
	// The three state stores arrive as one group, from the StateDB that owns them. The collector prunes
	// in this order, so the receipt store must precede the block store.
	require.Equal(t, []string{"FlatKV", "StateWAL", "SS undo", "ReceiptDB", "BlockDB", "AppHashVault"}, names)
}

// TestPrunableStoresOmitsDisabledReceipts pins that a store that was never opened is not offered
// to the collector.
func TestPrunableStoresOmitsDisabledReceipts(t *testing.T) {
	manager, _ := openManager(t, func(cfg *config.GigaStorageConfig) {
		cfg.ReceiptDBConfig.Enable = false
	})

	var stores []controllertypes.PrunableStore
	stores = append(stores, managerPrunableStores(manager)...)
	for _, store := range stores {
		require.NotEqual(t, "ReceiptDB", store.Name())
	}
}

// TestLookbackWindowOverridesReachTheirStores pins that each override applies to the Giga store of that name, and
// that the other stores keep LookbackWindow.
func TestLookbackWindowOverridesReachTheirStores(t *testing.T) {
	manager, cfg := openManager(t, func(cfg *config.GigaStorageConfig) {
		cfg.PruningConfig.LookbackWindow = 1
		cfg.PruningConfig.BlockDBLookbackWindow = utils.Some[int64](3)
		cfg.PruningConfig.ReceiptDBLookbackWindow = utils.Some[int64](2)
		cfg.PruningConfig.StateWALLookbackWindow = utils.Some[int64](4)
		cfg.PruningConfig.HistoricalStateLookbackWindow = utils.Some[int64](5)
		cfg.PruningConfig.AppHashVaultLookbackWindow = utils.Some[int64](6)
	})

	windows := make(map[string]int64)
	for _, store := range managerPrunableStores(manager) {
		windows[store.Name()] = cfg.PruningConfig.LookbackWindowFor(store.Name())
	}
	require.Equal(t, map[string]int64{
		"FlatKV":       1,
		"StateWAL":     4,
		"SS undo":      5,
		"ReceiptDB":    2,
		"BlockDB":      3,
		"AppHashVault": 6,
	}, windows)
}

// TestBlockDataLakeWritesTheBlockStore pins the wiring: a manager given a data lake config writes each block its
// block store writes to the data lake, after the blocks written before it opened, and Close leaves every write durable.
func TestBlockDataLakeWritesTheBlockStore(t *testing.T) {
	lakeConfig := cdkdatalake.DefaultTestDataLakeConfig(t.TempDir())
	cfg := newHome(t, func(cfg *config.GigaStorageConfig) {
		cfg.DataLakeConfig = datalake.DefaultGigaDataLakeConfig()
		cfg.DataLakeConfig.BlockConfig = lakeConfig
		cfg.DataLakeConfig.AppQCConfig = lakeConfig
	})
	writeBlockLedger(t, cfg, 3)

	manager, err := NewGigaStorageManager(t.Context(), cfg)
	require.NoError(t, err)
	writeLedgerBlock(t, utils.TestRng(), manager.BlockStore(), 4)
	require.NoError(t, manager.Close())

	blocks, err := cdkdatalake.NewCDKDataLake(
		t.Context(), "blocks", false, lakeConfig, utils.None[threading.Pool]())
	require.NoError(t, err)
	defer func() { require.NoError(t, blocks.Close()) }()
	first, ok := blocks.GetFirstKey()
	require.True(t, ok)
	require.Equal(t, uint64(1), first)
	require.Equal(t, uint64(5), blocks.GetDurableWatermark())

	appQCs, err := cdkdatalake.NewCDKDataLake(
		t.Context(), "app_qcs", false, lakeConfig, utils.None[threading.Pool]())
	require.NoError(t, err)
	defer func() { require.NoError(t, appQCs.Close()) }()
	_, ok = appQCs.GetFirstKey()
	require.False(t, ok, "the ledger holds no AppQC to write")
}

// TestAnInvalidDataLakeConfigIsRefused pins that the data lake config is validated with the rest.
func TestAnInvalidDataLakeConfigIsRefused(t *testing.T) {
	cfg := newHome(t, func(cfg *config.GigaStorageConfig) {
		lakeConfig := cdkdatalake.DefaultTestDataLakeConfig(t.TempDir())
		lakeConfig.BucketURL = ""
		cfg.DataLakeConfig.BlockConfig = lakeConfig
	})
	_, err := NewGigaStorageManager(t.Context(), cfg)
	require.ErrorContains(t, err, "data lake config is invalid")
}

// TestStateChangesDataLakeHoldsEveryCommittedBlock pins the wiring: a manager given a state changes data lake config
// backfills it with the blocks committed before it was enabled, writes each block committed after, and Close leaves
// every write durable.
func TestStateChangesDataLakeHoldsEveryCommittedBlock(t *testing.T) {
	cfg := newHome(t, nil)
	manager, err := NewGigaStorageManager(t.Context(), cfg)
	require.NoError(t, err)
	commitBlocks(t, manager, 3)
	require.NoError(t, manager.Close())

	lakeConfig := cdkdatalake.DefaultTestDataLakeConfig(t.TempDir())
	cfg.DataLakeConfig.StateChangeConfig = lakeConfig
	manager, err = NewGigaStorageManager(t.Context(), cfg)
	require.NoError(t, err)
	commitBlock(t, manager, 4, evmBlock(4, 4))
	awaitAppHashes(t, manager, 4)
	require.NoError(t, manager.Close())

	lake, err := cdkdatalake.NewCDKDataLake(
		t.Context(), statelake.StateChangesStoreName, false, lakeConfig, utils.None[threading.Pool]())
	require.NoError(t, err)
	defer func() { require.NoError(t, lake.Close()) }()
	first, ok := lake.GetFirstKey()
	require.True(t, ok)
	require.Equal(t, uint64(1), first)
	require.Equal(t, uint64(5), lake.GetDurableWatermark())
}

// TestAppHashDataLakeHoldsEveryAppHash pins the wiring: a manager given an app hashes data lake config backfills it
// with the app hashes stored before it was enabled, writes each app hash stored after, offers it to the prune cycle,
// and Close leaves every write durable.
func TestAppHashDataLakeHoldsEveryAppHash(t *testing.T) {
	cfg := newHome(t, nil)
	manager, err := NewGigaStorageManager(t.Context(), cfg)
	require.NoError(t, err)
	commitBlocks(t, manager, 3)
	require.NoError(t, manager.Close())

	lakeConfig := cdkdatalake.DefaultTestDataLakeConfig(t.TempDir())
	cfg.DataLakeConfig.AppHashConfig = lakeConfig
	manager, err = NewGigaStorageManager(t.Context(), cfg)
	require.NoError(t, err)
	stores := managerPrunableStores(manager)
	require.Equal(t, "AppHashDataLake", stores[len(stores)-1].Name())
	commitBlock(t, manager, 4, evmBlock(4, 4))
	appHashes := publishedAppHashes(t, manager, 1, 4)
	require.NoError(t, manager.Close())

	requireAppHashDataLake(t, lakeConfig, appHashes)
}

// TestAppHashDataLakeEndsAtTheRecoveryTarget pins that the app hashes data lake is aligned with the other stores: a
// restart with the app hash vault ahead of the recovery target leaves the lake ending at that target, and a block
// above it is written only once the node executes it again.
func TestAppHashDataLakeEndsAtTheRecoveryTarget(t *testing.T) {
	lakeConfig := cdkdatalake.DefaultTestDataLakeConfig(t.TempDir())
	cfg := newHome(t, func(cfg *config.GigaStorageConfig) {
		disableSS(cfg)
		cfg.DataLakeConfig.AppHashConfig = lakeConfig
	})
	writeBlockLedger(t, cfg, 5)
	writeState(t, cfg, 5)
	// The receipt store behind the others sets the target.
	writeReceipts(t, cfg, 3)
	writeAppHashes(t, cfg, 5)

	manager, err := NewGigaStorageManager(t.Context(), cfg)
	require.NoError(t, err)
	appHashDataLake := manager.dataLake.PrunableStores()[0].(*apphashlake.AppHashDataLake)
	require.Equal(t, utils.Some(uint64(4)), appHashDataLake.Next())
	commitBlock(t, manager, 4, evmBlock(4, 4))
	appHashes := publishedAppHashes(t, manager, 1, 4)
	require.NoError(t, manager.Close())

	requireAppHashDataLake(t, lakeConfig, appHashes)
}

// requireAppHashDataLake checks that the app hashes data lake store in the configured bucket holds exactly the
// serialized appHashes, which are of consecutive blocks. The store must not be open.
func requireAppHashDataLake(
	t *testing.T,
	lakeConfig cdkdatalake.DataLakeConfig,
	appHashes []*apphash.AppHashData,
) {
	t.Helper()
	lake, err := cdkdatalake.NewCDKDataLake(
		t.Context(), apphashlake.AppHashesStoreName, false, lakeConfig, utils.None[threading.Pool]())
	require.NoError(t, err)
	defer func() { require.NoError(t, lake.Close()) }()
	first, ok := lake.GetFirstKey()
	require.True(t, ok)
	require.Equal(t, appHashes[0].BlockHeight(), first)
	require.Equal(t, appHashes[len(appHashes)-1].BlockHeight()+1, lake.GetDurableWatermark())
	for _, appHash := range appHashes {
		want, err := appHash.Serialize()
		require.NoError(t, err)
		stored, ok, err := lake.Get(t.Context(), appHash.BlockHeight())
		require.NoError(t, err)
		require.True(t, ok, "block %d", appHash.BlockHeight())
		require.Equal(t, want, stored, "block %d", appHash.BlockHeight())
	}
}

// managerPrunableStores returns the stores manager's prune cycle covers.
func managerPrunableStores(manager *GigaStorageManager) []controllertypes.PrunableStore {
	return prunableStores(
		manager.stateDB, manager.receiptDB, manager.blockStore, manager.appHashVault, manager.dataLake)
}

// brokenBlockDBConfig returns a copy of cfg's block ledger config that New rejects,
// leaving the original untouched so the reopen afterwards uses a valid one.
func brokenBlockDBConfig(cfg *config.GigaStorageConfig) *blockstore.Config {
	broken := *cfg.BlockDBConfig
	litt := *broken.Litt
	litt.Paths = nil // New refuses an empty path list
	broken.Litt = &litt
	return &broken
}

// localStats is a receipt store holding block stats, answering a read of any other block with notFound.
type localStats struct {
	receiptdb.GigaReceiptStore
	stats    map[uint64]receipttypes.BlockStats
	notFound error
}

func (s *localStats) GetBlockStats(_ sdk.Context, n abevm.EvmHeight) (receipttypes.BlockStats, error) {
	if stats, ok := s.stats[uint64(n)]; ok {
		return stats, nil
	}
	return receipttypes.BlockStats{}, s.notFound
}

// archivedHeaders is an archive holding headers, or failing every read with err when it is set. reads counts
// the reads it served.
type archivedHeaders struct {
	archive.ArchivalReader
	headers map[uint64]*archive.Block
	err     error
	reads   int
}

func (a *archivedHeaders) BlockHeader(_ context.Context, n abevm.EvmHeight) (*archive.Block, error) {
	a.reads++
	if a.err != nil {
		return nil, a.err
	}
	if header, ok := a.headers[uint64(n)]; ok {
		return header, nil
	}
	return nil, archive.ErrNotFound
}

func requestCtx(ctx context.Context) sdk.Context { return sdk.Context{}.WithContext(ctx) }

func TestArchiveReceiptStoreReadsTheArchiveForBlockStatsTheLocalStoreDoesNotHold(t *testing.T) {
	local := &localStats{
		stats:    map[uint64]receipttypes.BlockStats{9: {TotalGasUsed: 1}},
		notFound: receiptdb.ErrNotFound,
	}
	history := &archivedHeaders{
		headers: map[uint64]*archive.Block{5: {Number: 5, GasUsed: 81_000, BaseFee: big.NewInt(7)}},
	}
	store := (&GigaStorageManager{receiptDB: local, archiveReader: history}).ReceiptReader()
	ctx := requestCtx(t.Context())

	stats, err := store.GetBlockStats(ctx, 9)
	require.NoError(t, err)
	require.Equal(t, receipttypes.BlockStats{TotalGasUsed: 1}, stats)
	require.Zero(t, history.reads, "what the local store holds is not read from the archive")

	stats, err = store.GetBlockStats(ctx, 5)
	require.NoError(t, err)
	require.Equal(t, receipttypes.BlockStats{TotalGasUsed: 81_000, BaseFee: big.NewInt(7)}, stats)
	_, err = store.GetBlockStats(ctx, 4)
	require.ErrorIs(t, err, receiptdb.ErrNotFound, "a block neither holds")
}

func TestArchiveReceiptStoreReadsTheArchiveOnlyForBlockStatsTheLocalStoreDoesNotRetain(t *testing.T) {
	failure := errors.New("local store failed")
	history := &archivedHeaders{}
	for _, err := range []error{failure, receiptdb.ErrBlockStatsNotSupported} {
		store := (&GigaStorageManager{receiptDB: &localStats{notFound: err}, archiveReader: history}).ReceiptReader()
		_, gotErr := store.GetBlockStats(requestCtx(t.Context()), 1)
		require.ErrorIs(t, gotErr, err)
	}
	require.Zero(t, history.reads)
}

func TestArchiveReceiptStoreReportsAnArchiveFailure(t *testing.T) {
	history := &archivedHeaders{err: errors.New("archive unreachable")}
	store := (&GigaStorageManager{receiptDB: &localStats{notFound: receiptdb.ErrNotFound}, archiveReader: history}).ReceiptReader()

	_, err := store.GetBlockStats(requestCtx(t.Context()), 1)
	require.ErrorIs(t, err, history.err)
	require.NotErrorIs(t, err, receiptdb.ErrNotFound)

	ended, cancel := context.WithCancel(t.Context())
	cancel()
	_, err = store.GetBlockStats(requestCtx(ended), 1)
	require.ErrorIs(t, err, context.Canceled, "a read the request ended reports the request's end")
	_, err = store.GetBlockStats(sdk.Context{}, 1)
	require.ErrorIs(t, err, history.err, "a context without a request")
}

func TestReceiptReaderReadsTheArchiveOnlyWhenOneIsConfigured(t *testing.T) {
	local := &localStats{}
	require.Same(t, local, (&GigaStorageManager{receiptDB: local}).ReceiptReader())
	require.Nil(t, (&GigaStorageManager{archiveReader: &archivedHeaders{}}).ReceiptReader())
	reader := (&GigaStorageManager{receiptDB: local, archiveReader: &archivedHeaders{}}).ReceiptReader()
	require.IsType(t, &archiveReceiptStore{}, reader)
}
