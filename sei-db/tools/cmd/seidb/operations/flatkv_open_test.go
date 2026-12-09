package operations

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/sei-protocol/sei-chain/sei-db/common/keys"
	"github.com/sei-protocol/sei-chain/sei-db/proto"
	"github.com/sei-protocol/sei-chain/sei-db/state_db/giga/types/mutation"
	"github.com/sei-protocol/sei-chain/sei-db/state_db/sc/flatkv"
	flatkvconfig "github.com/sei-protocol/sei-chain/sei-db/state_db/sc/flatkv/config"
	"github.com/sei-protocol/sei-chain/sei-db/state_db/sc/flatkv/ktype"
	"github.com/sei-protocol/sei-chain/sei-db/state_db/sc/flatkv/vtype"
	"github.com/sei-protocol/sei-chain/sei-db/state_db/statewal"
	"github.com/stretchr/testify/require"
)

func TestSelectFlatKVSnapshotLatestFromCurrent(t *testing.T) {
	dbDir := t.TempDir()
	snapshot := flatkvSnapshotNameForTest(42)
	require.NoError(t, os.Mkdir(filepath.Join(dbDir, snapshot), 0o750))
	require.NoError(t, os.Symlink(snapshot, filepath.Join(dbDir, "current")))

	got, err := selectFlatKVSnapshot(dbDir, 0)
	require.NoError(t, err)
	require.Equal(t, snapshot, got)
}

func TestSelectFlatKVSnapshotExplicitHistoricalHeight(t *testing.T) {
	dbDir := t.TempDir()
	for _, v := range []int64{10, 20, 30} {
		require.NoError(t, os.Mkdir(filepath.Join(dbDir, flatkvSnapshotNameForTest(v)), 0o750))
	}

	got, err := selectFlatKVSnapshot(dbDir, 25)
	require.NoError(t, err)
	require.Equal(t, flatkvSnapshotNameForTest(20), got)

	_, err = selectFlatKVSnapshot(dbDir, 5)
	require.Error(t, err)
	require.Contains(t, err.Error(), "no snapshot found")
}

func TestPrepareFlatKVToolingCloneHardlinksSnapshotAndCopiesChangelog(t *testing.T) {
	dbDir := t.TempDir()
	snapshot := flatkvSnapshotNameForTest(7)
	require.NoError(t, os.MkdirAll(filepath.Join(dbDir, snapshot, "account"), 0o750))
	srcSnapshotFile := filepath.Join(dbDir, snapshot, "account", "000001.sst")
	require.NoError(t, os.WriteFile(srcSnapshotFile, []byte("snapshot-data"), 0o600))
	require.NoError(t, os.WriteFile(filepath.Join(dbDir, snapshot, "LOCK"), []byte("lock"), 0o600))
	require.NoError(t, os.Symlink(snapshot, filepath.Join(dbDir, "current")))
	require.NoError(t, os.Mkdir(filepath.Join(dbDir, "changelog"), 0o750))
	srcChangelogFile := filepath.Join(dbDir, "changelog", "000001.log")
	require.NoError(t, os.WriteFile(srcChangelogFile, []byte("wal-data"), 0o600))

	cloneDir, err := prepareFlatKVToolingClone(dbDir, 0)
	require.NoError(t, err)
	defer os.RemoveAll(cloneDir) //nolint:errcheck // test cleanup

	target, err := os.Readlink(filepath.Join(cloneDir, "current"))
	require.NoError(t, err)
	require.Equal(t, snapshot, target)
	require.FileExists(t, filepath.Join(cloneDir, snapshot, "account", "000001.sst"))
	require.NoFileExists(t, filepath.Join(cloneDir, snapshot, "LOCK"))
	dstSnapshotFile := filepath.Join(cloneDir, snapshot, "account", "000001.sst")
	dstChangelogFile := filepath.Join(cloneDir, "changelog", "000001.log")
	require.FileExists(t, dstChangelogFile)

	srcSnapshotInfo, err := os.Stat(srcSnapshotFile)
	require.NoError(t, err)
	dstSnapshotInfo, err := os.Stat(dstSnapshotFile)
	require.NoError(t, err)
	require.True(t, os.SameFile(srcSnapshotInfo, dstSnapshotInfo), "immutable snapshot files should use hardlinks")

	srcChangelogInfo, err := os.Stat(srcChangelogFile)
	require.NoError(t, err)
	dstChangelogInfo, err := os.Stat(dstChangelogFile)
	require.NoError(t, err)
	require.False(t, os.SameFile(srcChangelogInfo, dstChangelogInfo), "live changelog files must be byte-copied")
}

func TestPrepareFlatKVToolingCloneRejectsBadChangelogPath(t *testing.T) {
	dbDir := t.TempDir()
	snapshot := flatkvSnapshotNameForTest(7)
	require.NoError(t, os.MkdirAll(filepath.Join(dbDir, snapshot, "account"), 0o750))
	require.NoError(t, os.WriteFile(filepath.Join(dbDir, snapshot, "account", "000001.sst"), []byte("snapshot-data"), 0o600))
	require.NoError(t, os.Symlink(snapshot, filepath.Join(dbDir, "current")))
	require.NoError(t, os.WriteFile(filepath.Join(dbDir, "changelog"), []byte("not-a-dir"), 0o600))

	_, err := prepareFlatKVToolingClone(dbDir, 0)
	require.Error(t, err)
	require.Contains(t, err.Error(), "changelog path is not a directory")
}

func TestPrepareFlatKVToolingCloneReturnsChangelogStatErrors(t *testing.T) {
	dbDir := t.TempDir()
	snapshot := flatkvSnapshotNameForTest(7)
	require.NoError(t, os.MkdirAll(filepath.Join(dbDir, snapshot, "account"), 0o750))
	require.NoError(t, os.WriteFile(filepath.Join(dbDir, snapshot, "account", "000001.sst"), []byte("snapshot-data"), 0o600))
	require.NoError(t, os.Symlink(snapshot, filepath.Join(dbDir, "current")))
	require.NoError(t, os.Symlink("changelog", filepath.Join(dbDir, "changelog")))

	_, err := prepareFlatKVToolingClone(dbDir, 0)
	require.Error(t, err)
	require.Contains(t, err.Error(), "stat changelog")
}

func TestPrepareFlatKVToolingCloneMissingCurrentAndSnapshot(t *testing.T) {
	dbDir := t.TempDir()
	_, err := prepareFlatKVToolingClone(dbDir, 0)
	require.Error(t, err)
	require.Contains(t, err.Error(), "read current symlink")

	missingSnapshot := flatkvSnapshotNameForTest(9)
	require.NoError(t, os.Symlink(missingSnapshot, filepath.Join(dbDir, "current")))
	_, err = prepareFlatKVToolingClone(dbDir, 0)
	require.Error(t, err)
	require.ErrorIs(t, err, os.ErrNotExist)
	require.Contains(t, err.Error(), "clone aborted after")
}

func TestPrepareFlatKVToolingCloneRetriesENOENT(t *testing.T) {
	var attempts int
	cloneDir, err := prepareFlatKVToolingCloneWith(t.TempDir(), 0, func(string, int64) (string, error) {
		attempts++
		if attempts < maxCloneRetries {
			return "", fmt.Errorf("source vanished: %w", os.ErrNotExist)
		}
		return t.TempDir(), nil
	})
	require.NoError(t, err)
	require.NotEmpty(t, cloneDir)
	require.Equal(t, maxCloneRetries, attempts)

	attempts = 0
	_, err = prepareFlatKVToolingCloneWith(t.TempDir(), 0, func(string, int64) (string, error) {
		attempts++
		return "", errors.New("permission denied")
	})
	require.Error(t, err)
	require.Equal(t, 1, attempts)
}

// TestPrepareFlatKVToolingClonePlacesTempDirInsideDBDir locks in the fix for
// the tmpfs-fallback availability bug. The clone must live under dbDir itself
// so it shares the source snapshots' mounted filesystem even when dbDir is a
// dedicated mount point.
func TestPrepareFlatKVToolingClonePlacesTempDirInsideDBDir(t *testing.T) {
	store, dbDir := newDiskBackedFlatKVStore(t, 1)
	require.NoError(t, store.ApplyChangeSets(store.Version()+1, []*proto.NamedChangeSet{{
		Name: keys.EVMStoreKey,
		Changeset: proto.ChangeSet{Pairs: []*proto.KVPair{
			noncePair(addrN(0xA1), 1),
		}},
	}}))
	_, err := store.Commit(store.Version() + 1)
	require.NoError(t, err)
	require.NoError(t, store.FlushSnapshots())
	require.NoError(t, store.Close())

	cloneDir, err := prepareFlatKVToolingClone(dbDir, 0)
	require.NoError(t, err)
	defer os.RemoveAll(cloneDir) //nolint:errcheck // test cleanup

	rel, err := filepath.Rel(dbDir, cloneDir)
	require.NoError(t, err)
	require.NotEqual(t, ".", rel)
	require.False(t, strings.HasPrefix(rel, ".."), "tooling clone must be created inside dbDir to stay on dbDir's mounted filesystem")
	require.Contains(t, filepath.Base(cloneDir), ".seidb-flatkv-tool-")
}

// TestPrepareFlatKVToolingCloneDetectsWALTruncationRace simulates the audited
// race: a live writer rolls a new snapshot between our snapshot clone and the
// WAL clone, then tryTruncateWAL drops WAL entries past our snapshot version.
// The cloned WAL would skip versions during catchup; the clone path must
// detect the gap and surface it as a retryable errSourceChurning.
func TestPrepareFlatKVToolingCloneDetectsWALTruncationRace(t *testing.T) {
	// Interval 5 lands exactly one snapshot, at v5: the next boundary is v10, which this test never
	// reaches. The selected snapshot is therefore v5 for the whole test.
	store, dbDir := newDiskBackedFlatKVStore(t, 5)

	for i := byte(1); i <= 5; i++ {
		require.NoError(t, store.ApplyChangeSets(store.Version()+1, []*proto.NamedChangeSet{{
			Name: keys.EVMStoreKey,
			Changeset: proto.ChangeSet{Pairs: []*proto.KVPair{
				noncePair(addrN(i), uint64(i)),
			}},
		}}))
		_, err := store.Commit(store.Version() + 1)
		require.NoError(t, err)
	}
	require.NoError(t, store.FlushSnapshots())
	require.NoError(t, store.Close())

	// Simulate tryTruncateWAL having dropped everything up to v6 from the WAL after a newer snapshot
	// rolled — i.e. the WAL now starts at v7 while the selected snapshot is still v5. Rebuild the source
	// changelog as a fresh state WAL that starts at v7 (the state WAL permits any first block number),
	// which is the exact shape a front-truncation past the snapshot leaves behind.
	walDir := filepath.Join(dbDir, "changelog")
	walCfg := statewal.DefaultConfig(walDir, "flatkv")
	require.NoError(t, os.RemoveAll(walDir)) // the store is closed above, so nothing holds the directory
	w, err := statewal.New(walCfg)
	require.NoError(t, err)
	for v := uint64(7); v <= 8; v++ {
		addr := addrN(byte(v))
		//nolint:gosec // small test heights
		account := vtype.NewAccountData().SetNonce(v).SetBlockHeight(int64(v))
		require.NoError(t, w.Write(v, []mutation.Mutation{{
			Key:      ktype.BuildPhysicalEVMKey(ktype.EVMKeyAccount, addr[:]),
			NewValue: account.Serialize(),
		}}))
	}
	require.NoError(t, w.Flush())
	require.NoError(t, w.Close())

	_, err = prepareFlatKVToolingClone(dbDir, 0)
	require.Error(t, err)
	require.ErrorIs(t, err, errSourceChurning,
		"clone must surface a retryable error when the WAL no longer covers snapshotVersion+1")
}

func TestChangelogEntriesUpTo(t *testing.T) {
	dir := t.TempDir()
	for _, name := range []string{"1-1-10.wal", "2-11-20.wal", "3-21-30.wal", "4.wal.u", "LOCK"} {
		require.NoError(t, os.WriteFile(filepath.Join(dir, name), nil, 0o600))
	}
	require.NoError(t, os.Mkdir(filepath.Join(dir, "iterator"), 0o750))
	entries, err := os.ReadDir(dir)
	require.NoError(t, err)

	names := func(snapshotVersion, height int64) []string {
		var out []string
		for _, entry := range changelogEntriesUpTo(entries, snapshotVersion, height) {
			out = append(out, entry.Name())
		}
		return out
	}
	all := []string{"4.wal.u", "1-1-10.wal", "2-11-20.wal", "3-21-30.wal"}
	require.Equal(t, all, names(0, 0))
	require.Equal(t, all, names(0, 25))
	require.Equal(t, all, names(0, 30))
	require.Equal(t, []string{"1-1-10.wal", "2-11-20.wal"}, names(0, 15))
	require.Equal(t, []string{"1-1-10.wal"}, names(0, 10))

	require.Equal(t, []string{"4.wal.u", "2-11-20.wal", "3-21-30.wal"}, names(15, 25))
	require.Equal(t, []string{"2-11-20.wal"}, names(20, 20), "the segment that ends at the snapshot stays")
	require.Equal(t, []string{"4.wal.u", "3-21-30.wal"}, names(21, 0))
}

// TestOpenFlatKVReadOnlyHistoricalHeightWithLiveWALAhead opens a historical height while the live WAL has
// sealed segments above it and an unsealed segment still being written. The clone must hold only the
// segments up to that height and still form a contiguous WAL.
func TestOpenFlatKVReadOnlyHistoricalHeightWithLiveWALAhead(t *testing.T) {
	store, dbDir := newDiskBackedFlatKVStore(t, 5)
	for i := byte(1); i <= 5; i++ {
		require.NoError(t, store.ApplyChangeSets(store.Version()+1, []*proto.NamedChangeSet{{
			Name: keys.EVMStoreKey,
			Changeset: proto.ChangeSet{Pairs: []*proto.KVPair{
				noncePair(addrN(i), uint64(i)),
			}},
		}}))
		_, err := store.Commit(store.Version() + 1)
		require.NoError(t, err)
	}
	require.NoError(t, store.FlushSnapshots())
	require.NoError(t, store.Close())

	// One sealed segment per block up to 8, then a live writer holding block 9 in the unsealed segment.
	walDir := filepath.Join(dbDir, "changelog")
	require.NoError(t, os.RemoveAll(walDir))
	writeBlocks := func(w statewal.StateWAL, from, to uint64) {
		for v := from; v <= to; v++ {
			//nolint:gosec // small test heights
			account := vtype.NewAccountData().SetNonce(v).SetBlockHeight(int64(v))
			addr := addrN(byte(v))
			require.NoError(t, w.Write(v, []mutation.Mutation{{
				Key:      ktype.BuildPhysicalEVMKey(ktype.EVMKeyAccount, addr[:]),
				NewValue: account.Serialize(),
			}}))
		}
		require.NoError(t, w.Flush())
	}
	sealingCfg := statewal.DefaultConfig(walDir, "flatkv")
	sealingCfg.TargetFileSize = 1
	sealing, err := statewal.New(sealingCfg)
	require.NoError(t, err)
	writeBlocks(sealing, 1, 8)
	require.NoError(t, sealing.Close())
	live, err := statewal.New(statewal.DefaultConfig(walDir, "flatkv"))
	require.NoError(t, err)
	defer live.Close() //nolint:errcheck // test cleanup
	writeBlocks(live, 9, 9)
	srcEntries, err := os.ReadDir(walDir)
	require.NoError(t, err)
	var hasUnsealed bool
	for _, entry := range srcEntries {
		hasUnsealed = hasUnsealed || strings.HasSuffix(entry.Name(), ".wal.u")
	}
	require.True(t, hasUnsealed, "the live WAL must have an unsealed segment")

	cloneDir, err := prepareFlatKVToolingClone(dbDir, 6)
	require.NoError(t, err)
	cloneEntries, err := os.ReadDir(filepath.Join(cloneDir, "changelog"))
	require.NoError(t, err)
	require.NotEmpty(t, cloneEntries)
	for _, entry := range cloneEntries {
		require.False(t, strings.HasSuffix(entry.Name(), ".wal.u"), "unsealed segment cloned: %s", entry.Name())
		require.False(t, sealedSegmentStartsAbove(entry.Name(), 6), "segment above height cloned: %s", entry.Name())
		require.False(t, sealedSegmentEndsBelow(entry.Name(), 5), "segment below the snapshot cloned: %s", entry.Name())
	}
	require.NoError(t, os.RemoveAll(cloneDir))

	historical, err := openFlatKVReadOnly(dbDir, 6)
	require.NoError(t, err)
	defer historical.Close() //nolint:errcheck // test cleanup
	require.Equal(t, int64(6), historical.Version())
	addr6, addr7 := addrN(6), addrN(7)
	_, found := historical.Get(keys.EVMStoreKey, keys.BuildEVMKey(keys.EVMKeyNonce, addr6[:]))
	require.True(t, found)
	_, found = historical.Get(keys.EVMStoreKey, keys.BuildEVMKey(keys.EVMKeyNonce, addr7[:]))
	require.False(t, found)
}

func TestOpenFlatKVReadOnlyLatestAndHistoricalHeight(t *testing.T) {
	// Interval 1 snapshots both blocks, which is what opening at height 1 needs: a snapshot sitting on
	// that height rather than one below it.
	store, dbDir := newDiskBackedFlatKVStore(t, 1)
	addrA := addrN(0xA1)
	addrB := addrN(0xB2)

	require.NoError(t, store.ApplyChangeSets(store.Version()+1, []*proto.NamedChangeSet{{
		Name: keys.EVMStoreKey,
		Changeset: proto.ChangeSet{Pairs: []*proto.KVPair{
			noncePair(addrA, 1),
		}},
	}}))
	_, err := store.Commit(store.Version() + 1)
	require.NoError(t, err)
	require.NoError(t, store.FlushSnapshots())

	require.NoError(t, store.ApplyChangeSets(store.Version()+1, []*proto.NamedChangeSet{{
		Name: keys.EVMStoreKey,
		Changeset: proto.ChangeSet{Pairs: []*proto.KVPair{
			noncePair(addrB, 2),
		}},
	}}))
	_, err = store.Commit(store.Version() + 1)
	require.NoError(t, err)
	require.NoError(t, store.FlushSnapshots())
	require.NoError(t, store.Close())

	latest, err := openFlatKVReadOnly(dbDir, 0)
	require.NoError(t, err)
	require.Equal(t, int64(2), latest.Version())
	_, found := latest.Get(keys.EVMStoreKey, keys.BuildEVMKey(keys.EVMKeyNonce, addrB[:]))
	require.True(t, found)
	require.NoError(t, latest.Close())

	historical, err := openFlatKVReadOnly(dbDir, 1)
	require.NoError(t, err)
	require.Equal(t, int64(1), historical.Version())
	_, found = historical.Get(keys.EVMStoreKey, keys.BuildEVMKey(keys.EVMKeyNonce, addrA[:]))
	require.True(t, found)
	_, found = historical.Get(keys.EVMStoreKey, keys.BuildEVMKey(keys.EVMKeyNonce, addrB[:]))
	require.False(t, found)
	require.NoError(t, historical.Close())
}

func TestOpenFlatKVReadOnlyAfterSetInitialVersion(t *testing.T) {
	// No cadence snapshots: SetInitialVersion writes the one this test relies on.
	store, dbDir := newDiskBackedFlatKVStore(t, 0)
	addr := addrN(0xC3)

	require.NoError(t, store.SetInitialVersion(100))
	require.NoError(t, store.ApplyChangeSets(store.Version()+1, []*proto.NamedChangeSet{{
		Name: keys.EVMStoreKey,
		Changeset: proto.ChangeSet{Pairs: []*proto.KVPair{
			noncePair(addr, 7),
		}},
	}}))
	v, err := store.Commit(store.Version() + 1)
	require.NoError(t, err)
	require.Equal(t, int64(100), v)
	require.NoError(t, store.Close())

	latest, err := openFlatKVReadOnly(dbDir, 0)
	require.NoError(t, err)
	require.Equal(t, int64(100), latest.Version())
	_, found := latest.Get(keys.EVMStoreKey, keys.BuildEVMKey(keys.EVMKeyNonce, addr[:]))
	require.True(t, found)
	require.NoError(t, latest.Close())
}

// newDiskBackedFlatKVStore opens a store whose snapshot cadence the caller chooses, so a test can place
// snapshots at the heights it needs by committing to a boundary and waiting with FlushSnapshots. An
// interval of 0 disables them.
//
// Retention is set well above anything these tests commit: they assert against specific snapshot
// heights, and count-based pruning would otherwise delete the one under test.
func newDiskBackedFlatKVStore(t *testing.T, snapshotInterval uint32) (*flatkv.CommitStore, string) {
	t.Helper()

	cfg := flatkvconfig.DefaultTestConfig(t)
	cfg.SnapshotInterval = snapshotInterval
	cfg.SnapshotKeepRecent = 100
	stateWAL, err := flatkv.OpenStateWAL(cfg)
	require.NoError(t, err)
	store, err := flatkv.NewCommitStore(context.Background(), cfg, stateWAL)
	require.NoError(t, err)
	err = store.LoadLatest()
	require.NoError(t, err)
	return store, cfg.DataDir
}

func flatkvSnapshotNameForTest(version int64) string {
	return fmt.Sprintf("%s%020d", flatkvSnapshotPrefix, version)
}
