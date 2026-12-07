package operations

import (
	"bufio"
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"path/filepath"
	"sort"

	"github.com/sei-protocol/sei-chain/sei-db/proto"
	"github.com/sei-protocol/sei-chain/sei-db/state_db/sc/memiavl"
	"github.com/sei-protocol/sei-chain/sei-db/wal"
)

// MemIAVLOverlayWrite is the last changelog write to one key of one memiavl tree.
type MemIAVLOverlayWrite struct {
	Key     []byte
	Value   []byte
	Deleted bool
}

// OpenMemIAVLReplayReadOnly opens dbDir read-only, replayed to height, without repairing its
// changelog.
func OpenMemIAVLReplayReadOnly(dbDir string, height int64) (*memiavl.DB, error) {
	// The repair is a truncation, and a record a running node is midway through writing is
	// indistinguishable from a corrupt one, so repairing here can discard a block that node has
	// committed.
	db, err := memiavl.OpenDB(height, memiavl.Options{
		Dir:               dbDir,
		ReadOnly:          true,
		ZeroCopy:          true,
		NoChangelogRepair: true,
	})
	if err != nil {
		if errors.Is(err, wal.ErrCorrupt) {
			return nil, changelogEndsMidRecordError(dbDir, err)
		}
		return nil, fmt.Errorf("open memiavl read-only replay: %w", err)
	}
	return db, nil
}

// MemIAVLChangelogError explains a failure to read the changelog under dbDir.
func MemIAVLChangelogError(dbDir string, err error) error {
	if errors.Is(err, wal.ErrCorrupt) {
		return changelogEndsMidRecordError(dbDir, err)
	}
	return fmt.Errorf("read memiavl changelog: %w", err)
}

// changelogEndsMidRecordError explains a wal.ErrCorrupt from reading the changelog under dbDir.
func changelogEndsMidRecordError(dbDir string, err error) error {
	return fmt.Errorf("the changelog under %s ends mid-record, which is what a node "+
		"writing a block looks like; %s was left as it was found, so rerun this command, and if "+
		"it keeps failing the changelog is corrupt and the node needs attention: %w",
		dbDir, dbDir, err)
}

// OpenMemIAVLSnapshotKVs opens the kvs file of the memiavl snapshot tree at treeDir. The open file
// keeps its contents readable after the node prunes the snapshot.
func OpenMemIAVLSnapshotKVs(treeDir string) (*os.File, error) {
	kvsPath := filepath.Join(treeDir, "kvs")
	kvs, err := os.Open(filepath.Clean(kvsPath))
	if err != nil {
		return nil, memiavl.SnapshotPrunedError(filepath.Dir(treeDir), fmt.Errorf("open kvs %s: %w", kvsPath, err))
	}
	return kvs, nil
}

// ScanMemIAVLSnapshotKVs streams every leaf of a memiavl snapshot tree from its kvs file, from the
// start, in ascending key order. The file holds exactly the leaf set, one record per leaf,
// little-endian:
//
//	keyLen uint32 | key [keyLen] | valLen uint32 | value [valLen]
func ScanMemIAVLSnapshotKVs(kvs io.ReaderAt, fn func(key, value []byte) error) error {
	// A buffered sequential read keeps kernel readahead. The tree walk goes through the snapshot
	// mmap, which OpenSnapshot tags MADV_RANDOM, and so faults one page at a time.
	r := bufio.NewReaderSize(io.NewSectionReader(kvs, 0, math.MaxInt64), 16*1024*1024)
	var lenbuf [4]byte
	for {
		if _, err := io.ReadFull(r, lenbuf[:]); err != nil {
			if errors.Is(err, io.EOF) {
				return nil
			}
			return fmt.Errorf("read key len: %w", err)
		}
		k := make([]byte, binary.LittleEndian.Uint32(lenbuf[:]))
		if _, err := io.ReadFull(r, k); err != nil {
			return fmt.Errorf("read key: %w", err)
		}
		if _, err := io.ReadFull(r, lenbuf[:]); err != nil {
			return fmt.Errorf("read val len: %w", err)
		}
		v := make([]byte, binary.LittleEndian.Uint32(lenbuf[:]))
		if _, err := io.ReadFull(r, v); err != nil {
			return fmt.Errorf("read val: %w", err)
		}
		if err := fn(k, v); err != nil {
			return err
		}
	}
}

// ReadMemIAVLChangelogOverlay returns the last write to every key of tree in the memiavl changelog
// above the snapshot that OpenDB(height) loads, sorted by key, and the range it read.
func ReadMemIAVLChangelogOverlay(dbDir string, height int64, tree string) ([]MemIAVLOverlayWrite, memiavl.TreeChangelogRange, error) {
	overlays, r, err := ReadMemIAVLChangelogOverlays(dbDir, height, []string{tree})
	return overlays[tree], r, err
}

// ReadMemIAVLChangelogOverlays is ReadMemIAVLChangelogOverlay for every tree in trees, in one read
// of the changelog, keyed by tree. A tree with no writes has no entry.
func ReadMemIAVLChangelogOverlays(dbDir string, height int64, trees []string) (map[string][]MemIAVLOverlayWrite, memiavl.TreeChangelogRange, error) {
	writes := make(map[string]map[string]MemIAVLOverlayWrite, len(trees))
	r, err := memiavl.ReplayTreesChangelog(dbDir, height, trees, func(_ int64, tree string, cs proto.ChangeSet) error {
		treeWrites := writes[tree]
		if treeWrites == nil {
			treeWrites = make(map[string]MemIAVLOverlayWrite)
			writes[tree] = treeWrites
		}
		for _, pair := range cs.Pairs {
			w := MemIAVLOverlayWrite{Key: pair.Key, Value: pair.Value, Deleted: pair.Delete}
			if w.Deleted {
				w.Value = nil
			} else if w.Value == nil {
				// memiavl Tree.Set stores a nil value as an empty one.
				w.Value = []byte{}
			}
			treeWrites[string(pair.Key)] = w
		}
		return nil
	})
	if err != nil {
		return nil, memiavl.TreeChangelogRange{}, MemIAVLChangelogError(dbDir, err)
	}
	overlays := make(map[string][]MemIAVLOverlayWrite, len(writes))
	for tree, treeWrites := range writes {
		overlay := make([]MemIAVLOverlayWrite, 0, len(treeWrites))
		for _, w := range treeWrites {
			overlay = append(overlay, w)
		}
		sort.Slice(overlay, func(i, j int) bool { return bytes.Compare(overlay[i].Key, overlay[j].Key) < 0 })
		overlays[tree] = overlay
	}
	return overlays, r, nil
}

// ScanMemIAVLSnapshotKVsWithOverlay streams the leaves of a memiavl snapshot kvs file with overlay
// applied, in ascending key order. overlay must be sorted by key.
func ScanMemIAVLSnapshotKVsWithOverlay(kvs io.ReaderAt, overlay []MemIAVLOverlayWrite, fn func(key, value []byte) error) error {
	emit := func(w MemIAVLOverlayWrite) error {
		if w.Deleted {
			return nil
		}
		return fn(w.Key, w.Value)
	}
	next := 0
	if err := ScanMemIAVLSnapshotKVs(kvs, func(k, v []byte) error {
		for ; next < len(overlay) && bytes.Compare(overlay[next].Key, k) < 0; next++ {
			if err := emit(overlay[next]); err != nil {
				return err
			}
		}
		if next < len(overlay) && bytes.Equal(overlay[next].Key, k) {
			next++
			return emit(overlay[next-1])
		}
		return fn(k, v)
	}); err != nil {
		return err
	}
	for ; next < len(overlay); next++ {
		if err := emit(overlay[next]); err != nil {
			return err
		}
	}
	return nil
}
