package types

import (
	"context"
	"io"
	"time"

	"github.com/sei-protocol/sei-chain/sei-db/proto"
	dbm "github.com/tendermint/tm-db"
)

// WriteOptions controls durability for write operations.
// Sync=true forces an fsync on commit.
type WriteOptions struct {
	Sync bool
}

// IterOptions controls iterator bounds.
// - LowerBound is inclusive.
// - UpperBound is exclusive.
// - Reverse iterates in descending key order when true (default false).
type IterOptions struct {
	LowerBound []byte
	UpperBound []byte
	Reverse    bool
}

// BatchGetResult describes the result of a single key lookup within a BatchGet call.
type BatchGetResult struct {
	// The value for the given key. If nil, the key was not found (but no error occurred).
	Value []byte
	// The error, if any, that occurred during the read.
	Error error
}

// IsFound returns true if the key was found (i.e. Value is not nil).
func (b BatchGetResult) IsFound() bool {
	return b.Value != nil
}

// OpenOptions configures opening a DB.
//
// NOTE: This is intentionally minimal today. Most performance-critical knobs
// (cache size, memtable sizing, compaction settings, etc.) are currently owned by
// the backend implementations. If/when we need per-node tuning, we can extend
// this struct or add engine-specific options.
//
// Comparer is optional; when set it must be compatible with the underlying
// engine (e.g. *pebble.Comparer for PebbleDB).
type OpenOptions struct {
	Comparer any
}

// KeyValueDB is a low-level KV engine contract (business-agnostic).
//
// Get returns a value copy (safe to use after the call returns).
type KeyValueDB interface {

	// Get returns the value for the given key, returning an error if the key is not found.
	//
	// A found zero-length value must be returned as a non-nil empty slice; nil is never a found
	// value. Callers (e.g. the snapshot engine) rely on this distinction to tell empty values
	// from absent keys.
	Get(key []byte) (value []byte, err error)

	// Perform a batch read operation. Given a map of keys to read, performs the reads and updates the
	// map with the results.
	//
	// It is not thread safe to read or mutate the map while this method is running.
	BatchGet(keys map[string]BatchGetResult) error

	// Set sets the value for the given key.
	Set(key, value []byte, opts WriteOptions) error

	// Delete deletes the value for the given key.
	Delete(key []byte, opts WriteOptions) error

	// NewIter returns a positioned forward iterator over the key-value store.
	// Keys and values are read-only; copy before modifying.
	NewIter(opts *IterOptions) (dbm.Iterator, error)

	// NewBatch returns a new batch for atomic writes.
	NewBatch() Batch

	// Flush flushes the database to disk.
	Flush() error

	// Close closes the database.
	io.Closer
}

// Batch is a set of modifications to apply atomically (business-agnostic).
// ReadStats describes one point read of the storage engine, as a TracedReader reports it. It is an
// experiment-only surface (the gas-repricing SLOAD cache-miss pilot) and carries whatever the engine
// can say about where the bytes came from; a field the engine cannot attribute stays zero.
type ReadStats struct {
	// Wall time of the engine read itself, excluding queueing in any pool.
	Duration time.Duration
	// Bytes of sstable blocks the read loaded (index, filter and data blocks); compressed size.
	BlockBytes uint64
	// The subset of BlockBytes that was served from the engine's block cache.
	BlockBytesInCache uint64
	// Time spent fetching blocks that missed the block cache (file reads; the OS page cache is not
	// visible here, so this is "file read", not "physical I/O").
	BlockReadDuration time.Duration
	// Points the internal iterators positioned on (memtables and sstables that answered the seek).
	PointCount uint64
	// Number of seeks the lookup issued at the interface (1 for a point read).
	Seeks int
}

// TracedReader is a KeyValueDB that can answer a point read with ReadStats attached. The read has
// the same result as Get (a not-found key reports errors.ErrNotFound) but may take a different
// internal route (an iterator rather than the engine's Get), so a caller must label the timing of
// such reads as instrumented. Optional: assert for it.
type TracedReader interface {
	TracedGet(key []byte) (value []byte, stats ReadStats, err error)
}

type Batch interface {
	Set(key, value []byte) error
	Delete(key []byte) error

	// SetString sets the value for the given key, which the implementation must not retain: a
	// string key lets the caller pass a map key straight through without converting it to bytes.
	SetString(key string, value []byte) error

	// DeleteString deletes the value for the given key, which the implementation must not retain.
	DeleteString(key string) error

	// Commit applies the batch atomically: after a crash it is either fully present or fully absent.
	// Sequential commits on the same DB become durable in commit order — a crash may lose a suffix of
	// commits, never an earlier commit while retaining a later one.
	Commit(opts WriteOptions) error

	// Len returns the current encoded size of the batch in bytes — NOT the number of buffered
	// operations. Callers (e.g. the snapshot engine's flush batching) size batches by bytes;
	// implementations must preserve this unit.
	Len() int
	Reset()
	io.Closer
}

// Checkpointable is an optional capability for DB engines that support
// efficient point-in-time snapshots via filesystem hardlinks.
//
// Concurrency: Checkpoint is safe to call concurrently with reads and writes
// on the same DB instance. The resulting snapshot reflects a consistent
// point-in-time view; concurrent writes may or may not be included.
//
// Durability: When Checkpoint returns nil, the destination directory is a
// complete, crash-safe copy of the database state. It survives host OS
// crashes because it consists of hardlinks to already-fsynced SST files
// plus a flushed manifest.
type Checkpointable interface {
	Checkpoint(destDir string) error
}

// CheckpointVersionSetter writes the logical latest version into a completed
// checkpoint without changing the live database.
//
// The latest marker has to be stamped because a checkpoint is a copy of a
// database whose marker may already have moved on. The earliest marker is
// inherited from the checkpoint; pruning advances it before deleting history, so
// every checkpoint boundary either sees the old marker with old data or the new
// marker with data that is at least as deep as advertised.
type CheckpointVersionSetter interface {
	SetCheckpointVersion(destDir string, version int64) error
}

// DrainBarrier is an optional capability for engines that apply changesets from
// an async queue. It lets a caller place work at an exact point in the write
// order without waiting for the queue to drain.
type DrainBarrier interface {
	ScheduleAtDrain(fn func())
}

// PendingWriteWaiter is an optional capability for engines that apply changesets
// from an async queue. It blocks until the queue is empty.
type PendingWriteWaiter interface {
	WaitForPendingWrites()
}

// SnapshotWALPruner is an optional capability for engines that keep a changelog
// WAL beside snapshotable state. It lets snapshot retention keep the WAL anchored
// to the oldest retained snapshot instead of to a fixed count of recent entries.
type SnapshotWALPruner interface {
	PruneWALBeforeVersion(version int64) error
}

// SnapshotWALReader is the read side of SnapshotWALPruner. It answers what the
// changelog still covers through the handle the engine already holds, so a
// caller planning a replay does not open a second one over a live WAL
// directory: a second open repairs a corrupt tail rather than reading past it,
// and it races the pruner truncating the same segments.
type SnapshotWALReader interface {
	// WALVersionsAfter reports the oldest version the changelog still holds and
	// the oldest one above version. Either is 0 when the changelog holds no such
	// entry.
	WALVersionsAfter(version int64) (oldest int64, next int64, err error)
}

// Rollbackable is an optional offline capability for stores that can discard
// versions above target and reopen at that target. Callers must quiesce the
// store before invoking it.
type Rollbackable interface {
	Rollback(target int64) error
}

// RollbackValidator is an optional companion to Rollbackable. It checks whether
// a rollback can be performed without changing store state.
type RollbackValidator interface {
	ValidateRollback(target int64) error
}

// The interfaces above are engine capabilities. Deciding when a checkpoint runs,
// and what version it is labeled with, is coordination rather than engine
// behavior: sei-db/controller picks the height every store checkpoints at, and
// sei-db/state_db/ss/snapshot composes these capabilities into the checkpoint an
// SS member store performs.

// ---------------------------------------------------------------------------
// SS DB layer
// ---------------------------------------------------------------------------

// StateStore is the unified interface for versioned key-value storage.
// Implemented by pebbledb/mvcc.Database, rocksdb/mvcc.Database,
// CosmosStateStore, EVMStateStore, and CompositeStateStore.
type StateStore interface {
	Get(storeKey string, version int64, key []byte) ([]byte, error)
	Has(storeKey string, version int64, key []byte) (bool, error)
	Iterator(storeKey string, version int64, start, end []byte) (dbm.Iterator, error)
	ReverseIterator(storeKey string, version int64, start, end []byte) (dbm.Iterator, error)
	RawIterate(storeKey string, fn func([]byte, []byte, int64) bool) (bool, error)
	GetLatestVersion() int64
	SetLatestVersion(version int64) error
	GetEarliestVersion() int64
	SetEarliestVersion(version int64, ignoreVersion bool) error
	ApplyChangesetSync(version int64, changesets []*proto.NamedChangeSet) error
	ApplyChangesetAsync(version int64, changesets []*proto.NamedChangeSet) error
	Prune(version int64) error
	Import(version int64, ch <-chan SnapshotNode) error
	io.Closer
}

// BlockCommitter is the live commit path's entry into a state store: one call per committed block,
// a block that changed nothing included. A store that checkpoints takes its heights from these
// calls, so every committed version has to arrive here.
type BlockCommitter interface {
	CommitBlock(version int64, changesets []*proto.NamedChangeSet) error
}

// ContextIteratorStore is implemented by StateStores whose iterators can observe
// a deadline while skipping MVCC versions. Historical traces attach the RPC
// timeout here so a skip loop does not run for minutes after the caller gave up.
type ContextIteratorStore interface {
	IteratorWithContext(ctx context.Context, storeKey string, version int64, start, end []byte) (dbm.Iterator, error)
	ReverseIteratorWithContext(ctx context.Context, storeKey string, version int64, start, end []byte) (dbm.Iterator, error)
}

// IterateWithContext prefers ContextIteratorStore when the store implements it.
func IterateWithContext(store StateStore, ctx context.Context, storeKey string, version int64, start, end []byte, reverse bool) (dbm.Iterator, error) {
	if c, ok := store.(ContextIteratorStore); ok {
		if reverse {
			return c.ReverseIteratorWithContext(ctx, storeKey, version, start, end)
		}
		return c.IteratorWithContext(ctx, storeKey, version, start, end)
	}
	if reverse {
		return store.ReverseIterator(storeKey, version, start, end)
	}
	return store.Iterator(storeKey, version, start, end)
}

type SnapshotNode struct {
	StoreKey string
	Key      []byte
	Value    []byte
}
