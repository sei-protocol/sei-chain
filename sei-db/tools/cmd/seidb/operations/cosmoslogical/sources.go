package cosmoslogical

import (
	"encoding/binary"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"sort"

	"github.com/sei-protocol/sei-chain/sei-db/common/keys"
	gigatypes "github.com/sei-protocol/sei-chain/sei-db/state_db/giga/types"
	"github.com/sei-protocol/sei-chain/sei-db/state_db/sc/flatkv/ktype"
	"github.com/sei-protocol/sei-chain/sei-db/state_db/sc/flatkv/vtype"
	"github.com/sei-protocol/sei-chain/sei-db/state_db/sc/memiavl"
	"github.com/sei-protocol/sei-chain/sei-db/state_db/sc/migration"
	"github.com/sei-protocol/sei-chain/sei-db/tools/cmd/seidb/operations"
)

// rowFunc receives one row of one module. key and value are owned by the caller only for the
// duration of the call.
type rowFunc func(module string, key, value []byte) error

// memiavlSource reads the trees of one memiavl height.
type memiavlSource struct {
	openMode    string
	description string
	version     int64
	// trees names every tree present at version, ordered by name.
	trees []string
	// scan streams the rows of module in ascending key order. module must be in trees and one of
	// the modules the source was opened for.
	scan  func(module string, fn func(key, value []byte) error) error
	close func()
}

// openMemiavlSource opens the memiavl root dir at height with openMode, for the trees of modules.
func openMemiavlSource(dbDir string, height int64, openMode string, modules []string) (*memiavlSource, error) {
	switch openMode {
	case openModeSnapshot:
		return openMemiavlSnapshotSource(dbDir, height, modules)
	case openModeChangelog:
		return openMemiavlChangelogSource(dbDir, height, modules)
	case openModeReplay:
		return openMemiavlReplaySource(dbDir, height)
	default:
		return nil, fmt.Errorf("unknown --memiavl-open-mode %q (want %s, %s or %s)",
			openMode, openModeSnapshot, openModeChangelog, openModeReplay)
	}
}

// openMemiavlSnapshotSource reads the snapshot at height, where 0 selects the snapshot the
// current link names. The source keeps reading the snapshot after the node prunes it.
func openMemiavlSnapshotSource(dbDir string, height int64, modules []string) (*memiavlSource, error) {
	snapshotDir, err := resolveSnapshotDir(dbDir, height)
	if err != nil {
		return nil, err
	}
	trees, err := listSnapshotTrees(snapshotDir)
	if err != nil {
		return nil, err
	}
	kvs, err := openSnapshotKVs(snapshotDir, trees, modules)
	if err != nil {
		return nil, err
	}
	version, err := snapshotTreesVersion(snapshotDir, trees)
	if err != nil {
		kvs.close()
		return nil, memiavl.SnapshotPrunedError(snapshotDir, err)
	}
	return &memiavlSource{
		openMode:    openModeSnapshot,
		description: snapshotDir + " (snapshot kvs files, no changelog)",
		version:     version,
		trees:       trees,
		scan: func(module string, fn func(key, value []byte) error) error {
			f, err := kvs.get(module)
			if err != nil {
				return err
			}
			return operations.ScanMemIAVLSnapshotKVs(f, fn)
		},
		close: kvs.close,
	}, nil
}

// openMemiavlChangelogSource reads the newest snapshot at or below height with the changelog above
// it up to height applied: the writes to every selected module, and the upgrades that add, delete,
// or rename the other trees. It holds the changelog writes in memory, keeps reading the snapshot
// after the node prunes it, and refuses a selected module that an upgrade adds, deletes, or
// renames above the snapshot.
func openMemiavlChangelogSource(dbDir string, height int64, modules []string) (*memiavlSource, error) {
	src, err := openMemiavlChangelogSourceOnce(dbDir, height, modules)
	if !errors.Is(err, memiavl.ErrSnapshotPruned) {
		return src, err
	}
	// The node pruned the snapshot between the changelog read and the open of its kvs files.
	progressf("memiavl: %v; selecting the snapshot again\n", err)
	return openMemiavlChangelogSourceOnce(dbDir, height, modules)
}

func openMemiavlChangelogSourceOnce(dbDir string, height int64, modules []string) (*memiavlSource, error) {
	overlays, r, err := operations.ReadMemIAVLChangelogOverlays(dbDir, height, modules)
	if err != nil {
		return nil, err
	}
	snapshotTrees, err := listSnapshotTrees(r.SnapshotDir)
	if err != nil {
		return nil, memiavl.SnapshotPrunedError(r.SnapshotDir, err)
	}
	trees, err := memiavl.UpgradeTreeNames(snapshotTrees, r.Upgrades)
	if err != nil {
		return nil, fmt.Errorf("apply the changelog tree upgrades above %s: %w", r.SnapshotDir, err)
	}
	kvs, err := openSnapshotKVs(r.SnapshotDir, snapshotTrees, modules)
	if err != nil {
		return nil, err
	}
	return &memiavlSource{
		openMode: openModeChangelog,
		description: fmt.Sprintf("%s merged with changelog versions %d to %d",
			r.SnapshotDir, r.StartVersion, r.Version),
		version: r.Version,
		trees:   trees,
		scan: func(module string, fn func(key, value []byte) error) error {
			f, err := kvs.get(module)
			if err != nil {
				return err
			}
			return operations.ScanMemIAVLSnapshotKVsWithOverlay(f, overlays[module], fn)
		},
		close: kvs.close,
	}, nil
}

// openMemiavlReplaySource opens a read-only memiavl DB replayed to height.
func openMemiavlReplaySource(dbDir string, height int64) (*memiavlSource, error) {
	db, err := operations.OpenMemIAVLReplayReadOnly(dbDir, height)
	if err != nil {
		return nil, err
	}
	var trees []string
	for _, t := range db.Trees() {
		trees = append(trees, t.Name)
	}
	return &memiavlSource{
		openMode:    openModeReplay,
		description: dbDir + " (read-only memiavl DB replayed from snapshot and changelog)",
		version:     db.Version(),
		trees:       trees,
		scan: func(module string, fn func(key, value []byte) error) error {
			tree := db.TreeByName(module)
			if tree == nil {
				return fmt.Errorf("memiavl tree %q not found", module)
			}
			iter := tree.Iterator(nil, nil, true)
			defer func() { _ = iter.Close() }()
			for ; iter.Valid(); iter.Next() {
				if err := fn(iter.Key(), iter.Value()); err != nil {
					return err
				}
			}
			return iter.Error()
		},
		close: func() { _ = db.Close() },
	}, nil
}

// snapshotKVs is the open kvs file of each selected tree of one memiavl snapshot, keyed by tree.
type snapshotKVs map[string]*os.File

// openSnapshotKVs opens the kvs file of every module in modules that trees holds.
func openSnapshotKVs(snapshotDir string, trees, modules []string) (snapshotKVs, error) {
	files := make(snapshotKVs, len(modules))
	for _, module := range modules {
		if !slices.Contains(trees, module) {
			continue
		}
		f, err := operations.OpenMemIAVLSnapshotKVs(filepath.Join(snapshotDir, module))
		if err != nil {
			files.close()
			return nil, err
		}
		files[module] = f
	}
	return files, nil
}

func (k snapshotKVs) get(module string) (*os.File, error) {
	f, ok := k[module]
	if !ok {
		return nil, fmt.Errorf("memiavl tree %q was not opened", module)
	}
	return f, nil
}

func (k snapshotKVs) close() {
	for _, f := range k {
		_ = f.Close()
	}
}

// resolveSnapshotDir returns the memiavl snapshot directory at height, where 0 selects the
// snapshot the current link names.
func resolveSnapshotDir(dbDir string, height int64) (string, error) {
	name := fmt.Sprintf("snapshot-%020d", height)
	if height == 0 {
		link, err := os.Readlink(filepath.Join(dbDir, "current"))
		if err != nil {
			return "", fmt.Errorf("read current snapshot link: %w", err)
		}
		name = link
	}
	dir := filepath.Join(dbDir, name)
	if _, err := os.Stat(dir); err != nil {
		return "", fmt.Errorf("memiavl snapshot %s: %w (use --memiavl-open-mode changelog or replay "+
			"for a height without a snapshot)", dir, err)
	}
	return dir, nil
}

// listSnapshotTrees returns the tree directories of a memiavl snapshot, ordered by name.
func listSnapshotTrees(snapshotDir string) ([]string, error) {
	entries, err := os.ReadDir(snapshotDir)
	if err != nil {
		return nil, fmt.Errorf("list memiavl snapshot %s: %w", snapshotDir, err)
	}
	var trees []string
	for _, e := range entries {
		if e.IsDir() {
			trees = append(trees, e.Name())
		}
	}
	sort.Strings(trees)
	return trees, nil
}

// snapshotTreesVersion returns the version that every tree of a snapshot records, and fails
// when two trees disagree.
func snapshotTreesVersion(snapshotDir string, trees []string) (int64, error) {
	version := int64(-1)
	for _, tree := range trees {
		v, err := readTreeVersion(filepath.Join(snapshotDir, tree))
		if err != nil {
			return 0, err
		}
		if version >= 0 && v != version {
			return 0, fmt.Errorf("memiavl snapshot %s: tree %s is at version %d, others at %d",
				snapshotDir, tree, v, version)
		}
		version = v
	}
	if version < 0 {
		return 0, fmt.Errorf("memiavl snapshot %s has no trees", snapshotDir)
	}
	return version, nil
}

// readTreeVersion reads the version field of a tree's metadata file (magic uint32 | format
// uint32 | version uint32, little-endian).
func readTreeVersion(treeDir string) (int64, error) {
	bz, err := os.ReadFile(filepath.Join(filepath.Clean(treeDir), "metadata"))
	if err != nil {
		return 0, fmt.Errorf("read tree metadata: %w", err)
	}
	if len(bz) < 12 {
		return 0, fmt.Errorf("tree metadata %s too short: %d bytes", treeDir, len(bz))
	}
	return int64(binary.LittleEndian.Uint32(bz[8:])), nil
}

// flatKVMigrationState is the migrate_cosmos progress that a FlatKV store records.
type flatKVMigrationState struct {
	boundary migration.MigrationBoundary
	// version is the stored migration version, or -1 when the store has none.
	version int64
}

// readFlatKVMigrationState reads the migration version and the migrate_cosmos boundary of a FlatKV
// store.
func readFlatKVMigrationState(store gigatypes.LiveStateStore) (flatKVMigrationState, error) {
	state := flatKVMigrationState{version: -1}
	if data, ok := store.Get(migration.MigrationStore, []byte(migration.MigrationVersionKey)); ok {
		if len(data) != 8 {
			return state, fmt.Errorf("flatkv migration version length=%d, want 8", len(data))
		}
		state.version = int64(binary.BigEndian.Uint64(data)) //nolint:gosec
	}
	// The version 1 row that the EVM migration left stays in place while migrate_cosmos runs, so
	// the boundary row decides first.
	if data, ok := store.Get(migration.MigrationStore, []byte(migration.MigrationBoundaryKey)); ok {
		b, err := migration.DeserializeMigrationBoundary(data)
		if err != nil {
			return state, fmt.Errorf("decode flatkv migration boundary: %w", err)
		}
		state.boundary = b
		return state, nil
	}
	if state.version >= migration.Version2_FlatKVOnly {
		state.boundary = migration.MigrationBoundaryComplete
	} else {
		state.boundary = migration.MigrationBoundaryNotStarted
	}
	return state, nil
}

// cosmosBoundary returns the migrate_cosmos boundary of the store, and fails while the store is in
// migrate_evm, where the boundary is the EVM migration's.
func (s flatKVMigrationState) cosmosBoundary() (migration.MigrationBoundary, error) {
	if s.boundary.Status() == migration.MigrationInProgress && s.version < migration.Version1_MigrateEVM {
		return migration.MigrationBoundary{}, fmt.Errorf("flatkv is in migrate_evm (boundary %s); the composite "+
			"backend reads a node in migrate_cosmos or later", s.boundary.String())
	}
	return s.boundary, nil
}

// flatKVSource is a FlatKV store opened at one height.
type flatKVSource struct {
	store *operations.OpenedFlatKV
	state flatKVMigrationState
}

func openFlatKVSource(dbDir string, height int64) (*flatKVSource, error) {
	store, err := operations.OpenFlatKVReadOnly(dbDir, height)
	if err != nil {
		return nil, fmt.Errorf("open flatkv read-only: %w", err)
	}
	state, err := readFlatKVMigrationState(store)
	if err != nil {
		_ = store.Close()
		return nil, err
	}
	return &flatKVSource{store: store, state: state}, nil
}

func (s *flatKVSource) close() { _ = s.store.Close() }

// scanCosmosRows passes every FlatKV row of a selected Cosmos module to fn with its logical value,
// and returns how many rows name a module that is neither EVM, the migration store, nor a Cosmos
// module.
func (s *flatKVSource) scanCosmosRows(selected func(string) bool, fn rowFunc) (unknown uint64, err error) {
	known := make(map[string]bool)
	for _, m := range cosmosModules() {
		known[m] = true
	}
	iter, err := s.store.RawGlobalIterator()
	if err != nil {
		return 0, fmt.Errorf("raw global iterator: %w", err)
	}
	defer func() { _ = iter.Close() }()
	var seen uint64
	for ; iter.Valid(); iter.Next() {
		seen++
		if seen%20_000_000 == 0 {
			progressf("  flatkv rows read=%d\n", seen)
		}
		module, key, err := ktype.StripModulePrefix(iter.Key())
		if err != nil {
			unknown++
			continue
		}
		if module == keys.EVMStoreKey || module == migration.MigrationStore {
			continue
		}
		if !known[module] {
			unknown++
			continue
		}
		if !selected(module) {
			continue
		}
		misc, err := vtype.DeserializeMiscData(iter.Value())
		if err != nil {
			return unknown, fmt.Errorf("decode flatkv row %X: %w", iter.Key(), err)
		}
		if err := fn(module, key, misc.GetValue()); err != nil {
			return unknown, err
		}
	}
	if err := iter.Error(); err != nil {
		return unknown, fmt.Errorf("iterate flatkv: %w", err)
	}
	return unknown, nil
}
