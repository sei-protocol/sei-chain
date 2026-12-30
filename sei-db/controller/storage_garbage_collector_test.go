package controller

import (
	"context"
	"errors"
	"math"
	"reflect"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/sei-protocol/sei-chain/sei-db/config"
	"github.com/sei-protocol/sei-chain/sei-tendermint/libs/utils"
)

// mockSnapshotStore models the live state store, mirroring flatkv's snapshotFloor: the newest snapshot at
// or below head less the window, or its oldest snapshot when every one is above that height, and 0 when it
// holds no snapshot or the window is deeper than its head. Snapshots must be ascending.
type mockSnapshotStore struct {
	head      uint64
	snapshots []uint64
	pruneErr  error

	pruned      atomic.Bool
	prunedBelow atomic.Uint64
}

func (m *mockSnapshotStore) GetRollbackFloor(rollbackWindow uint64) uint64 {
	if len(m.snapshots) == 0 || m.head <= rollbackWindow {
		return 0
	}
	target := m.head - rollbackWindow
	newest := m.snapshots[0]
	for _, snapshot := range m.snapshots {
		if snapshot > target {
			break
		}
		newest = snapshot
	}
	return newest
}

func (m *mockSnapshotStore) SetPruningHeight(blockNumber uint64) error {
	m.pruned.Store(true)
	m.prunedBelow.Store(blockNumber)
	return m.pruneErr
}

// mockHistoryStore models a contiguous store: it answers its own head less the window, and 0 where the
// window is deeper than that head.
type mockHistoryStore struct {
	name     string
	head     uint64
	pruneErr error

	pruned      atomic.Bool
	prunedBelow atomic.Uint64
	pruneCalls  atomic.Uint64
}

func (m *mockHistoryStore) GetRollbackFloor(rollbackWindow uint64) uint64 {
	if m.head <= rollbackWindow {
		return 0
	}
	return m.head - rollbackWindow
}

func (m *mockHistoryStore) SetPruningHeight(blockNumber uint64) error {
	m.pruned.Store(true)
	m.prunedBelow.Store(blockNumber)
	m.pruneCalls.Add(1)
	return m.pruneErr
}

// fleet is a full set of mock Giga stores, every one running and every history store at the same head.
type fleet struct {
	liveState  *mockSnapshotStore
	stateWAL   *mockHistoryStore
	historical *mockHistoryStore
	receipts   *mockHistoryStore
	blocks     *mockHistoryStore
	hashVault  *mockHistoryStore
}

func newFleet(head uint64, snapshots ...uint64) *fleet {
	return &fleet{
		liveState:  &mockSnapshotStore{head: head, snapshots: snapshots},
		stateWAL:   &mockHistoryStore{name: "StateWAL", head: head},
		historical: &mockHistoryStore{name: "HistoricalStateStore", head: head},
		receipts:   &mockHistoryStore{name: "ReceiptDB", head: head},
		blocks:     &mockHistoryStore{name: "BlockDB", head: head},
		hashVault:  &mockHistoryStore{name: "AppHashVault", head: head},
	}
}

func (f *fleet) historyStores() []*mockHistoryStore {
	return []*mockHistoryStore{f.stateWAL, f.historical, f.receipts, f.blocks, f.hashVault}
}

func (f *fleet) stores() GigaPrunableStores {
	return GigaPrunableStores{
		LiveStateStore:       f.liveState,
		StateWAL:             f.stateWAL,
		HistoricalStateStore: f.historical,
		ReceiptStore:         f.receipts,
		BlockStore:           f.blocks,
		HashVault:            f.hashVault,
	}
}

// pruneOnce runs one prune cycle over stores, with no read views open.
func pruneOnce(cfg *config.StorageGarbageCollectorConfig, stores GigaPrunableStores) error {
	return pruneOnceWithViews(cfg, stores, NewViewReferenceCounter(time.Minute, 0))
}

// pruneOnceWithViews runs one prune cycle over stores, with the read views whose local reservations
// localViewReferenceCounter holds.
func pruneOnceWithViews(
	cfg *config.StorageGarbageCollectorConfig,
	stores GigaPrunableStores,
	localViewReferenceCounter *ViewReferenceCounter,
) error {
	collector := &StorageGarbageCollector{
		config:                    cfg,
		stores:                    stores,
		runnableStores:            stores.runnableStores(),
		localViewReferenceCounter: localViewReferenceCounter,
	}
	return collector.prune()
}

func testConfig(t *testing.T, rollbackWindow uint64, lookbackWindow int64) *config.StorageGarbageCollectorConfig {
	t.Helper()
	config := &config.StorageGarbageCollectorConfig{
		RollbackWindow:     rollbackWindow,
		LookbackWindow:     lookbackWindow,
		PruneInterval:      time.Minute,
		StaleViewThreshold: time.Minute,
	}
	require.NoError(t, config.Validate())
	return config
}

// requireHistoryPrunedBelow asserts that store's history was pruned below want, or not pruned at all when
// want is 0.
func requireHistoryPrunedBelow(t *testing.T, store *mockHistoryStore, want uint64) {
	t.Helper()
	if want == 0 {
		require.Falsef(t, store.pruned.Load(), "%s history should not be pruned", store.name)
		return
	}
	require.Truef(t, store.pruned.Load(), "%s history should be pruned", store.name)
	require.Equalf(t, want, store.prunedBelow.Load(), "%s history cut line", store.name)
}

// requireSnapshotsPrunedBelow asserts that the live state store's snapshots were pruned below want, or not
// pruned at all when want is 0.
func requireSnapshotsPrunedBelow(t *testing.T, store *mockSnapshotStore, want uint64) {
	t.Helper()
	if want == 0 {
		require.False(t, store.pruned.Load(), "snapshots should not be pruned")
		return
	}
	require.True(t, store.pruned.Load(), "snapshots should be pruned")
	require.Equal(t, want, store.prunedBelow.Load(), "snapshot cut line")
}

// TestPruneDecisions covers one prune cycle over a fleet where every history store is pruned to the same
// height. A want of 0 means nothing is pruned.
//
// Expectations are hardcoded per case rather than derived from pruneHeight / GetRollbackFloor:
// deriving them from the code under test would let a sign error or off-by-one shift the expectation in
// lockstep with the bug.
func TestPruneDecisions(t *testing.T) {
	cases := []struct {
		name               string
		rollbackWindow     uint64
		lookbackWindow     int64
		head               uint64
		snapshots          []uint64
		adjust             func(*fleet)
		wantSnapshotsBelow uint64
		wantHistoryBelow   uint64
	}{
		{
			// The live state store keeps snapshot 85_000; every history store answers 90_000.
			name:               "the live state store's snapshot binds",
			rollbackWindow:     10_000,
			head:               100_000,
			snapshots:          []uint64{80_000, 85_000, 92_000},
			wantSnapshotsBelow: 85_000,
			wantHistoryBelow:   85_000,
		},
		{
			// The lookback window deepens history without deepening the snapshot depth: restore points
			// are only needed as far back as the rollback promise.
			name:               "lookback window deepens history only",
			rollbackWindow:     10_000,
			lookbackWindow:     5_000,
			head:               100_000,
			snapshots:          []uint64{95_000},
			wantSnapshotsBelow: 90_000,
			wantHistoryBelow:   85_000,
		},
		{
			name:               "lookback window stacks below the lowest floor",
			rollbackWindow:     10_000,
			lookbackWindow:     5_000,
			head:               100_000,
			snapshots:          []uint64{60_000},
			wantSnapshotsBelow: 60_000,
			wantHistoryBelow:   55_000,
		},
		{
			// Each store measures the window against its own head, and the lagging one binds every store.
			name:           "a lagging history store binds every store",
			rollbackWindow: 10_000,
			head:           100_000,
			snapshots:      []uint64{90_000},
			adjust: func(f *fleet) {
				f.receipts.head = 50_000
			},
			wantSnapshotsBelow: 40_000,
			wantHistoryBelow:   40_000,
		},
		{
			name:               "RollbackWindow of 1 still leaves one block of margin",
			rollbackWindow:     1,
			head:               100_000,
			snapshots:          []uint64{80_000, 99_999},
			wantSnapshotsBelow: 99_999,
			wantHistoryBelow:   99_999,
		},
		{
			name:               "both windows 0: nothing is held back but the snapshot",
			head:               100_000,
			snapshots:          []uint64{80_000, 90_000},
			wantSnapshotsBelow: 90_000,
			wantHistoryBelow:   90_000,
		},
		{
			// The shortfall case: the live state store cannot restore as deep as the window asks, so it
			// answers its oldest snapshot, and the history stores answering below it bind.
			name:               "all snapshots above the window: the history stores bind",
			rollbackWindow:     10_000,
			head:               100_000,
			snapshots:          []uint64{95_000, 97_000},
			wantSnapshotsBelow: 90_000,
			wantHistoryBelow:   90_000,
		},
		{
			// A live state store with no snapshot has nothing to restore from, so the state WAL must keep
			// everything, and so must every other store.
			name:           "live state store with no snapshot holds everything",
			rollbackWindow: 10_000,
			head:           100_000,
		},
		{
			name:           "empty block store holds everything",
			rollbackWindow: 10_000,
			head:           100_000,
			snapshots:      []uint64{80_000},
			adjust: func(f *fleet) {
				f.blocks.head = 0
			},
		},
		{
			// A snapshot on disk does not make a store prunable-around while its head is behind the window.
			name:           "stalled live state store with a snapshot holds everything",
			rollbackWindow: 10_000,
			head:           100_000,
			snapshots:      []uint64{50_000},
			adjust: func(f *fleet) {
				f.liveState.head = 0
			},
		},
		{
			name:           "head inside the rollback window: nothing pruned",
			rollbackWindow: 10_000,
			head:           5_000,
			snapshots:      []uint64{1_000, 2_000},
		},
		{
			// The rollback promise is satisfiable, so snapshots below 10_000 go, but the lookback window
			// reaches below genesis from there and history is left alone.
			name:               "lookback window reaches below genesis: snapshots only",
			rollbackWindow:     1_000,
			lookbackWindow:     90_000,
			head:               50_000,
			snapshots:          []uint64{10_000},
			wantSnapshotsBelow: 10_000,
		},
		{
			name:               "infinite lookback: snapshots only",
			rollbackWindow:     1_000,
			lookbackWindow:     -1,
			head:               100_000,
			snapshots:          []uint64{10_000},
			wantSnapshotsBelow: 10_000,
		},
		{
			name:           "infinite lookback on a young chain: nothing pruned",
			rollbackWindow: 1_000,
			lookbackWindow: -1,
			head:           100,
			snapshots:      []uint64{50},
		},
		{
			name:           "no store has a latest block",
			rollbackWindow: 10_000,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := newFleet(tc.head, tc.snapshots...)
			if tc.adjust != nil {
				tc.adjust(f)
			}
			require.NoError(t, pruneOnce(testConfig(t, tc.rollbackWindow, tc.lookbackWindow), f.stores()))

			requireSnapshotsPrunedBelow(t, f.liveState, tc.wantSnapshotsBelow)
			for _, store := range f.historyStores() {
				requireHistoryPrunedBelow(t, store, tc.wantHistoryBelow)
			}
		})
	}
}

// A lookback window override moves only its store's history cut line; snapshots are still pruned to the
// shared rollback floor.
func TestPruneGivesEachStoreItsOwnLookbackWindow(t *testing.T) {
	cfg := testConfig(t, 10_000, 5_000)
	cfg.StateWALLookbackWindow = utils.Some[int64](0)
	cfg.ReceiptDBLookbackWindow = utils.Some[int64](50_000)
	cfg.BlockDBLookbackWindow = utils.Some[int64](-1)
	cfg.HistoricalStateLookbackWindow = utils.Some[int64](90_000)
	require.NoError(t, cfg.Validate())

	f := newFleet(100_000, 85_000)
	require.NoError(t, pruneOnce(cfg, f.stores()))

	requireSnapshotsPrunedBelow(t, f.liveState, 85_000)
	requireHistoryPrunedBelow(t, f.stateWAL, 85_000)  // an override of 0 keeps no lookback
	requireHistoryPrunedBelow(t, f.receipts, 35_000)  // an override deeper than LookbackWindow
	requireHistoryPrunedBelow(t, f.blocks, 0)         // an override of -1 keeps all history
	requireHistoryPrunedBelow(t, f.historical, 0)     // an override reaching below genesis keeps all history
	requireHistoryPrunedBelow(t, f.hashVault, 80_000) // no override keeps LookbackWindow
}

// A store the node does not run is neither asked for a floor nor pruned.
func TestPruneSkipsStoresTheNodeDoesNotRun(t *testing.T) {
	f := newFleet(100_000, 90_000)
	f.receipts.head = 0
	f.historical.head = 0
	stores := f.stores()
	stores.ReceiptStore = nil
	stores.HistoricalStateStore = nil

	require.NoError(t, pruneOnce(testConfig(t, 10_000, 0), stores))

	requireSnapshotsPrunedBelow(t, f.liveState, 90_000)
	requireHistoryPrunedBelow(t, f.stateWAL, 90_000)
	requireHistoryPrunedBelow(t, f.blocks, 90_000)
	requireHistoryPrunedBelow(t, f.hashVault, 90_000)
	requireHistoryPrunedBelow(t, f.receipts, 0)
	requireHistoryPrunedBelow(t, f.historical, 0)
}

// Any store may be one the node does not run, including the live state store.
func TestPruneSkipsAnyStoreTheNodeDoesNotRun(t *testing.T) {
	f := newFleet(100_000, 50_000)
	f.blocks.head = 0
	stores := f.stores()
	stores.LiveStateStore = nil
	stores.BlockStore = nil

	require.NoError(t, pruneOnce(testConfig(t, 10_000, 0), stores))

	requireSnapshotsPrunedBelow(t, f.liveState, 0)
	requireHistoryPrunedBelow(t, f.blocks, 0)
	requireHistoryPrunedBelow(t, f.stateWAL, 90_000)
	requireHistoryPrunedBelow(t, f.receipts, 90_000)
}

// A node running no prunable store has nothing to prune.
// A data lake trailing the other stores holds every store back to the blocks it has made durable, and is
// itself never pruned.
func TestADataLakeHoldsBackPruningAndIsNeverPruned(t *testing.T) {
	f := newFleet(100_000, 95_000)
	stateChanges := &mockHistoryStore{name: "StateChangesDataLake", head: 70_000}
	appHashes := &mockHistoryStore{name: "AppHashDataLake", head: 100_000}
	stores := f.stores()
	stores.StateChangesDataLake = stateChanges
	stores.AppHashDataLake = appHashes

	require.NoError(t, pruneOnce(testConfig(t, 10_000, 0), stores))

	requireSnapshotsPrunedBelow(t, f.liveState, 60_000)
	for _, store := range f.historyStores() {
		requireHistoryPrunedBelow(t, store, 60_000)
	}
	requireHistoryPrunedBelow(t, stateChanges, 0)
	requireHistoryPrunedBelow(t, appHashes, 0)
}

func TestPruneWithNoStores(t *testing.T) {
	require.NoError(t, pruneOnce(testConfig(t, 10_000, 0), GigaPrunableStores{}))
}

// An open read view holds back the stores read views use, and only those.
func TestOpenReadViewHoldsBackOnlyTheStoresReadViewsUse(t *testing.T) {
	cfg := testConfig(t, 10_000, 5_000)
	cfg.ReceiptDBLookbackWindow = utils.Some[int64](20_000)
	require.NoError(t, cfg.Validate())
	localViewReferenceCounter := NewViewReferenceCounter(time.Minute, 75_000)
	_, reserved := localViewReferenceCounter.Reserve("view", time.Now())
	require.Equal(t, uint64(75_000), reserved)

	f := newFleet(100_000, 90_000)
	require.NoError(t, pruneOnceWithViews(cfg, f.stores(), localViewReferenceCounter))

	requireSnapshotsPrunedBelow(t, f.liveState, 90_000)
	requireHistoryPrunedBelow(t, f.stateWAL, 85_000)
	requireHistoryPrunedBelow(t, f.hashVault, 85_000)
	requireHistoryPrunedBelow(t, f.historical, 75_000) // held back by the view
	requireHistoryPrunedBelow(t, f.blocks, 75_000)     // held back by the view
	requireHistoryPrunedBelow(t, f.receipts, 70_000)   // its own lookback window is below the view
}

// A store that fails to accept its height does not stop the rest, and every failure is reported.
func TestPruneErrorContinuesRemainingStores(t *testing.T) {
	snapshotErr := errors.New("boom1")
	receiptErr := errors.New("boom2")
	f := newFleet(100_000, 80_000)
	f.liveState.pruneErr = snapshotErr
	f.receipts.pruneErr = receiptErr

	err := pruneOnce(testConfig(t, 10_000, 0), f.stores())
	require.ErrorIs(t, err, snapshotErr)
	require.ErrorIs(t, err, receiptErr)
	require.ErrorContains(t, err, "LiveStateStore pruning height to 80000")
	require.ErrorContains(t, err, "ReceiptDB pruning height to 80000")
	for _, store := range f.historyStores() {
		requireHistoryPrunedBelow(t, store, 80_000)
	}
}

func TestPruneHeight(t *testing.T) {
	cases := []struct {
		name           string
		rollbackFloor  uint64
		lookbackWindow int64
		want           uint64
	}{
		{name: "no lookback prunes at the floor", rollbackFloor: 90_000, want: 90_000},
		{name: "lookback deepens the prune height", rollbackFloor: 90_000, lookbackWindow: 5_000, want: 85_000},
		{name: "one block of lookback", rollbackFloor: 90_000, lookbackWindow: 1, want: 89_999},
		{name: "lookback one below the floor", rollbackFloor: 5_001, lookbackWindow: 5_000, want: 1},
		{name: "lookback exactly at the floor", rollbackFloor: 5_000, lookbackWindow: 5_000, want: 0},
		{name: "lookback past genesis", rollbackFloor: 100, lookbackWindow: 100_000, want: 0},
		{name: "a floor of 0 stays 0", rollbackFloor: 0, lookbackWindow: 10, want: 0},
		{name: "no floor and no lookback", want: 0},
		{name: "max floor", rollbackFloor: math.MaxUint64, lookbackWindow: 1, want: math.MaxUint64 - 1},
		{name: "infinite lookback holds history at 0", rollbackFloor: math.MaxUint64, lookbackWindow: -1, want: 0},
		{name: "infinite lookback with no floor", rollbackFloor: 0, lookbackWindow: -1, want: 0},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			require.Equal(t, tc.want, pruneHeight(tc.rollbackFloor, tc.lookbackWindow))
		})
	}
}

// A store left out of runnableStores would not hold back the rollback floor, so every field must reach it.
func TestRunnableStoresIncludesEveryStore(t *testing.T) {
	var stores GigaPrunableStores
	fields := reflect.ValueOf(&stores).Elem()
	for i := range fields.NumField() {
		fields.Field(i).Set(reflect.ValueOf(&mockHistoryStore{name: fields.Type().Field(i).Name}))
	}
	require.Len(t, stores.runnableStores(), fields.NumField())
}

// An override takes the values LookbackWindow takes: a block count, or -1 for infinite retention.
func TestValidateLookbackWindowOverrides(t *testing.T) {
	for store, set := range map[string]func(*config.StorageGarbageCollectorConfig, int64){
		"BlockDB": func(c *config.StorageGarbageCollectorConfig, w int64) {
			c.BlockDBLookbackWindow = utils.Some(w)
		},
		"ReceiptDB": func(c *config.StorageGarbageCollectorConfig, w int64) {
			c.ReceiptDBLookbackWindow = utils.Some(w)
		},
		"StateWAL": func(c *config.StorageGarbageCollectorConfig, w int64) {
			c.StateWALLookbackWindow = utils.Some(w)
		},
		"HistoricalStateStore": func(c *config.StorageGarbageCollectorConfig, w int64) {
			c.HistoricalStateLookbackWindow = utils.Some(w)
		},
		"AppHashVault": func(c *config.StorageGarbageCollectorConfig, w int64) {
			c.AppHashVaultLookbackWindow = utils.Some(w)
		},
	} {
		for _, window := range []int64{-1, 0, 50_000} {
			cfg := testConfig(t, 1_000, 0)
			set(cfg, window)
			require.NoErrorf(t, cfg.Validate(), "%s lookback window %d", store, window)
		}
		cfg := testConfig(t, 1_000, 0)
		set(cfg, -2)
		require.ErrorContainsf(t, cfg.Validate(), store+" lookback window", "%s lookback window -2", store)
	}
}

func TestDefaultStorageGarbageCollectorConfig(t *testing.T) {
	cfg := config.DefaultStorageGarbageCollectorConfig()
	require.Equal(t, uint64(1_000), cfg.RollbackWindow)
	require.Equal(t, int64(12*60*60*100), cfg.LookbackWindow)
	require.Equal(t, 5*time.Minute, cfg.PruneInterval)
	require.NoError(t, cfg.Validate())
}

// The windows are independent, so every combination of non-negative counts validates, as does the
// -1 infinite-retention sentinel on the lookback window. The interval and a lookback below -1 are
// the only rejections.
func TestValidate(t *testing.T) {
	require.ErrorContains(t, (*config.StorageGarbageCollectorConfig)(nil).Validate(), "config is required")

	for _, windows := range [][2]int64{{0, 0}, {1, 0}, {0, 1}, {1_000, 50_000}, {50_000, 1_000}, {1_000, -1}} {
		require.NoError(t, (&config.StorageGarbageCollectorConfig{
			RollbackWindow:     uint64(windows[0]),
			LookbackWindow:     windows[1],
			PruneInterval:      time.Minute,
			StaleViewThreshold: time.Minute,
		}).Validate(), "windows %v", windows)
	}

	require.ErrorContains(t, (&config.StorageGarbageCollectorConfig{
		RollbackWindow:     1,
		LookbackWindow:     -2,
		PruneInterval:      time.Minute,
		StaleViewThreshold: time.Minute,
	}).Validate(), "lookback window")

	require.ErrorContains(t, (&config.StorageGarbageCollectorConfig{
		RollbackWindow: 1,
		PruneInterval:  0,
	}).Validate(), "prune interval")
	require.ErrorContains(t, (&config.StorageGarbageCollectorConfig{
		RollbackWindow: 1,
		PruneInterval:  -time.Second,
	}).Validate(), "prune interval")
}

func TestNewStorageGarbageCollectorInvalidConfig(t *testing.T) {
	sm, err := NewStorageGarbageCollector(
		context.Background(),
		&config.StorageGarbageCollectorConfig{PruneInterval: 0},
		newFleet(100, 100).stores(),
		NewViewReferenceCounter(time.Minute, 0),
	)
	require.Error(t, err)
	require.Nil(t, sm)
}

func TestNewStorageGarbageCollectorNilConfig(t *testing.T) {
	sm, err := NewStorageGarbageCollector(
		context.Background(), nil, newFleet(100, 100).stores(), NewViewReferenceCounter(time.Minute, 0))
	require.ErrorContains(t, err, "config is required")
	require.Nil(t, sm)
}

// A nil ctx must be rejected here rather than panicking later on run()'s goroutine, where the
// panic is unrecoverable and takes the process down.
func TestNewStorageGarbageCollectorNilContext(t *testing.T) {
	//nolint:staticcheck // SA1012: passing a nil ctx is the case under test.
	sm, err := NewStorageGarbageCollector(
		nil, config.DefaultStorageGarbageCollectorConfig(), newFleet(100, 100).stores(),
		NewViewReferenceCounter(time.Minute, 0))
	require.ErrorContains(t, err, "context is required")
	require.Nil(t, sm)
}

func TestNewStorageGarbageCollectorConstructAndClose(t *testing.T) {
	sm, err := NewStorageGarbageCollector(
		context.Background(), config.DefaultStorageGarbageCollectorConfig(), newFleet(100, 100).stores(),
		NewViewReferenceCounter(time.Minute, 0))
	require.NoError(t, err)
	require.NotNil(t, sm)

	require.NoError(t, sm.Close())
}

func TestNewStorageGarbageCollectorNilViewReferenceCounter(t *testing.T) {
	sm, err := NewStorageGarbageCollector(
		context.Background(), config.DefaultStorageGarbageCollectorConfig(), newFleet(100, 100).stores(), nil)
	require.ErrorContains(t, err, "view reference counter is required")
	require.Nil(t, sm)
}

func TestCloseAfterContextCancelled(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	sm, err := NewStorageGarbageCollector(
		ctx, config.DefaultStorageGarbageCollectorConfig(), newFleet(100, 100).stores(),
		NewViewReferenceCounter(time.Minute, 0))
	require.NoError(t, err)

	cancel()
	require.NoError(t, sm.Close())
}

// startCollector runs a real collector on a short PruneInterval so the ticker branch in run() is exercised.
func startCollector(t *testing.T, interval time.Duration, stores GigaPrunableStores) {
	t.Helper()

	config := &config.StorageGarbageCollectorConfig{
		RollbackWindow:     10_000,
		PruneInterval:      interval,
		StaleViewThreshold: time.Minute,
	}
	require.NoError(t, config.Validate())

	sm, err := NewStorageGarbageCollector(
		context.Background(), config, stores, NewViewReferenceCounter(time.Minute, 0))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, sm.Close()) })
}

// TestRunTickerDrivesPruneCycles covers run()'s ticker branch: a cycle fires on its own and prunes to the expected
// height.
func TestRunTickerDrivesPruneCycles(t *testing.T) {
	f := newFleet(100_000, 80_000)

	startCollector(t, 10*time.Millisecond, f.stores())

	require.Eventually(t, func() bool {
		return f.liveState.pruned.Load() && f.stateWAL.pruned.Load()
	}, 2*time.Second, 5*time.Millisecond, "ticker should drive a prune cycle")
	require.Equal(t, uint64(80_000), f.liveState.prunedBelow.Load())
	require.Equal(t, uint64(80_000), f.stateWAL.prunedBelow.Load())
}

// TestRunSurvivesPruneError covers run()'s logger.Error branch: a prune failure is logged and the loop keeps
// ticking rather than exiting after the first error.
func TestRunSurvivesPruneError(t *testing.T) {
	f := newFleet(100_000, 80_000)
	f.stateWAL.pruneErr = errors.New("boom")

	startCollector(t, 10*time.Millisecond, f.stores())

	require.Eventually(t, func() bool {
		return f.stateWAL.pruneCalls.Load() > 1
	}, 2*time.Second, 5*time.Millisecond, "a failed prune must not kill the run loop")
}
