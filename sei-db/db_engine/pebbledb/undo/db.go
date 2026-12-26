// Package undo is a Pebble state store that keeps recent history as an undo log.
//
// When block h changes a key, the store records the value the key held before h under
//
//	bucket(h) | len(key) | key | h        with bucket(h) = h / bucketSize
//
// A key's value after block T is its first record above T, or its value in the live state store when
// there is none. History is dropped one bucket at a time.
package undo

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"time"

	controllertypes "github.com/sei-protocol/sei-chain/sei-db/controller/types"

	"github.com/cockroachdb/pebble/v2"
	"github.com/cockroachdb/pebble/v2/bloom"
	"github.com/cockroachdb/pebble/v2/sstable"
	"github.com/cockroachdb/pebble/v2/vfs"
	"github.com/sei-protocol/seilog"

	tmutils "github.com/sei-protocol/sei-chain/sei-tendermint/libs/utils"
	"go.opentelemetry.io/otel/metric"
	"golang.org/x/sync/errgroup"

	seidbmetrics "github.com/sei-protocol/sei-chain/sei-db/common/metrics"
	"github.com/sei-protocol/sei-chain/sei-db/common/utils"
	"github.com/sei-protocol/sei-chain/sei-db/config"
	pebbledbmetrics "github.com/sei-protocol/sei-chain/sei-db/db_engine/pebbledb"
	"github.com/sei-protocol/sei-chain/sei-db/state_db/giga/types/mutation"
)

var logger = seilog.NewLogger("db", "db-engine", "pebbledb", "undo")

var _ controllertypes.PrunableStore = (*Database)(nil)

const (
	// cacheSize bounds the block cache, which holds the filter, index and data blocks a read probes.
	// Pebble reserves every memtable's size out of this cache, so it has to exceed the memtables by
	// a wide margin or nothing is cached at all.
	cacheSize = 2 << 30

	// minConcurrentCompactions and maxConcurrentCompactions bound how many compactions run at once,
	// tuned with the memtable and level sizes below for hundreds of thousands of records a second.
	minConcurrentCompactions = 6
	maxConcurrentCompactions = 20

	// writeParallelism is how many batches a block's records are split across, and minBatchRecords
	// the fewest records a batch takes, so a small block stays one batch.
	writeParallelism = 8
	minBatchRecords  = 1024

	// deleteBatchBytes bounds a batch of the deletes a rollback stages.
	deleteBatchBytes = 16 << 20

	// metricsRefreshInterval is how often Pebble's internal stats and the queue depth are resampled.
	metricsRefreshInterval = 10 * time.Second

	valueAbsent  = 0
	valuePresent = 1
	// how many blocks a bucket covers. changing this is breaking.
	// the retention window divided by this value should be a single digit or two digits
	defaultBucketSize = 10000
)

var (
	latestVersionKey   = metadataKey("latest")
	earliestVersionKey = metadataKey("earliest")
	bucketSizeKey      = metadataKey("bucket_size")
)

// LiveStateView is a read-only view of the live state store at one committed block. It must not change as the
// store advances.
type LiveStateView interface {
	GetRaw(key []byte) (value []byte, found bool)
	Close()
}

// Database is an undo-log state store. Blocks arrive in height order, each with its mutations and a view
// of current state after it.
type Database struct {
	storage    *pebble.DB
	bucketSize uint64

	// latestHeight is the height of the current head: every record at or below it is written.
	latestHeight tmutils.AtomicSend[uint64]

	// head is the current-state view reads fall back to, with the height it describes.
	head atomic.Pointer[head]

	// mu guards the earliest served height against the open views, so a prune never excises a
	// bucket an open view reads. earliestHeight only rises while views can open; a rollback, which
	// runs with the store open nowhere else, may lower it.
	mu             sync.Mutex
	earliestHeight atomic.Uint64
	openViews      map[uint64]int

	// lifecycleMu excludes Resume and Close from queue submissions, pruning, opening views and
	// reads, and guards closed.
	lifecycleMu sync.RWMutex
	closed      bool

	// historyMu serializes every change to the served history: a resume, a prune pass and a
	// rollback, each of which moves earliestHeight. It guards prunedBucket, the lowest bucket not
	// yet excised.
	historyMu    sync.Mutex
	prunedBucket uint64

	pending    chan pendingBlock
	writerDone chan struct{}

	// pruneBelow is the highest block SetPruningHeight has asked for, which the pruner drops history below.
	pruneBelow atomic.Uint64
	// pruneRequested holds a signal while pruneBelow has risen since the pruner last read it.
	pruneRequested chan struct{}
	// stopPruner stops the pruner, which closes prunerDone on its way out.
	stopPruner     chan struct{}
	prunerDone     chan struct{}
	stopPrunerOnce sync.Once
	queue          *seidbmetrics.QueueMeter
	stopMetrics    func()
}

// pendingBlock is one entry of the write queue: a block, or, with done set, a barrier.
type pendingBlock struct {
	version   int64
	mutations []mutation.Mutation
	current   LiveStateView
	done      chan struct{}
}

// OpenDB opens the undo-log database in dataDir, creating it when there is none. A dataDir holding no
// database is removed first.
func OpenDB(dataDir string, cfg config.StateStoreConfig) (*Database, error) {
	if err := removeIfUninitialized(dataDir); err != nil {
		return nil, err
	}
	cache := pebble.NewCache(cacheSize)
	defer cache.Unref()
	storage, err := pebble.Open(dataDir, newPebbleOptions(cache))
	if err != nil {
		return nil, fmt.Errorf("undo: open pebble: %w", err)
	}
	db, err := newDatabase(storage, dataDir, cfg)
	if err != nil {
		return nil, errors.Join(err, storage.Close())
	}
	return db, nil
}

func newPebbleOptions(cache *pebble.Cache) *pebble.Options {
	opts := &pebble.Options{
		Cache:    cache,
		Comparer: Comparer,
		// Excise needs virtual SSTables. Pinned, as in the MVCC store, so a Pebble upgrade cannot
		// silently move the on-disk format. The fixed-position Split also requires this format:
		// synthetic prefixes, introduced in FormatSyntheticPrefixSuffix, are not supported.
		FormatMajorVersion:          pebble.FormatVirtualSSTables,
		L0CompactionThreshold:       6,
		L0StopWritesThreshold:       1000,
		LBaseMaxBytes:               512 << 20,
		MemTableSize:                256 << 20,
		MemTableStopWritesThreshold: 4,
		CompactionConcurrencyRange: func() (int, int) {
			return minConcurrentCompactions, maxConcurrentCompactions
		},
	}
	for i := range opts.Levels {
		l := &opts.Levels[i]
		l.BlockSize = 32 << 10
		l.IndexBlockSize = 256 << 10
		// Every level keeps its filter, the bottom one included: a read probes one bucket after
		// another, most of which never saw the key, and the filter is what rejects them.
		l.FilterPolicy = bloom.FilterPolicy(10)
		l.FilterType = pebble.TableFilter
		if i == 0 {
			// Flushes compress everything written, on one goroutine, and compaction rewrites L0
			// within minutes, so L0 takes the cheapest compression the pinned format supports.
			l.Compression = func() *sstable.CompressionProfile { return sstable.SnappyCompression }
			l.EnsureL0Defaults()
		} else {
			l.Compression = func() *sstable.CompressionProfile { return sstable.ZstdCompression }
			l.EnsureL1PlusDefaults(&opts.Levels[i-1])
		}
	}
	return opts
}

func newDatabase(storage *pebble.DB, dataDir string, cfg config.StateStoreConfig) (*Database, error) {
	bucketSize, err := loadBucketSize(storage)
	if err != nil {
		return nil, err
	}
	latest, err := readMarker(storage, latestVersionKey)
	if err != nil {
		return nil, err
	}
	earliest, err := readMarker(storage, earliestVersionKey)
	if err != nil {
		return nil, err
	}
	db := &Database{
		storage:        storage,
		bucketSize:     bucketSize,
		openViews:      map[uint64]int{},
		pending:        make(chan pendingBlock, max(cfg.AsyncWriteBuffer, 1)),
		writerDone:     make(chan struct{}),
		pruneRequested: make(chan struct{}, 1),
		stopPruner:     make(chan struct{}),
		prunerDone:     make(chan struct{}),
		queue:          seidbmetrics.NewQueueMeter(meter, "pebble_undo_pending_changes"),
		latestHeight:   tmutils.NewAtomicSend(latest),
	}
	db.earliestHeight.Store(earliest)
	go db.writeInBackground()
	go db.pruneInBackground()

	name := dataDir
	if abs, err := filepath.Abs(dataDir); err == nil {
		name = abs
	}
	stopPebbleStats := pebbledbmetrics.NewPebbleMetrics(storage, name, metricsRefreshInterval)
	samplingCtx, stopSampling := context.WithCancel(context.Background())
	db.queue.SampleDepth(samplingCtx, int(metricsRefreshInterval.Seconds()), func() int { return len(db.pending) })
	db.stopMetrics = func() {
		stopPebbleStats()
		stopSampling()
	}
	return db, nil
}

// loadBucketSize returns the persisted bucket size, recording the default for a new database.
func loadBucketSize(storage *pebble.DB) (uint64, error) {
	stored, err := readMarker(storage, bucketSizeKey)
	if err != nil {
		return 0, err
	}
	if stored > 0 {
		if defaultBucketSize != stored {
			logger.Warn("undo log keeps the bucket size it was created with",
				"bucketSize", stored, "defaultBucketSize", defaultBucketSize)
		}
		return stored, nil
	}
	if err := writeMarker(storage, bucketSizeKey, defaultBucketSize, pebble.Sync); err != nil {
		return 0, fmt.Errorf("undo: record bucket size: %w", err)
	}
	return defaultBucketSize, nil
}

// readMarker returns the value stored under key, 0 when there is none. Markers fit in an int64, the
// type heights leave the store as.
func readMarker(storage *pebble.DB, key []byte) (uint64, error) {
	bz, closer, err := storage.Get(key)
	if errors.Is(err, pebble.ErrNotFound) {
		return 0, nil
	}
	if err != nil {
		return 0, fmt.Errorf("undo: read marker %q: %w", key, err)
	}
	defer func() { _ = closer.Close() }()
	return decodeMarker(key, bz)
}

// decodeMarker returns the value bz, read from under key, holds.
func decodeMarker(key []byte, bz []byte) (uint64, error) {
	if len(bz) != 8 {
		return 0, fmt.Errorf("undo: marker %q has %d bytes", key, len(bz))
	}
	u := binary.LittleEndian.Uint64(bz)
	if u > math.MaxInt64 {
		return 0, fmt.Errorf("undo: marker %q overflows int64: %d", key, u)
	}
	return u, nil
}

func writeMarker(storage *pebble.DB, key []byte, value uint64, opts *pebble.WriteOptions) error {
	var bz [8]byte
	binary.LittleEndian.PutUint64(bz[:], value)
	return storage.Set(key, bz[:], opts)
}

// heightOf returns version as a height, refusing a negative one.
func heightOf(version int64) (uint64, error) {
	if version < 0 {
		return 0, fmt.Errorf("undo: negative block height %d", version)
	}
	return uint64(version), nil
}

// Resume binds current state as of version and enables block writes. It must succeed once before
// ApplyBlock is called. version must be at or above the log's latest block, and a log still behind it
// stops serving history below it.
func (db *Database) Resume(version int64, current LiveStateView) error {
	db.lifecycleMu.Lock()
	defer db.lifecycleMu.Unlock()
	if db.closed {
		current.Close()
		return errors.New("undo: resume on a closed store")
	}
	if db.head.Load() != nil {
		current.Close()
		return errors.New("undo: store already resumed")
	}
	height, err := db.resume(version)
	if err != nil {
		current.Close()
		return err
	}
	db.publishHead(height, current)
	return nil
}

// Resumed reports whether a Resume has succeeded and the store is not closed.
func (db *Database) Resumed() bool {
	return db.head.Load() != nil
}

func (db *Database) resume(version int64) (uint64, error) {
	height, err := heightOf(version)
	if err != nil {
		return 0, err
	}
	db.historyMu.Lock()
	defer db.historyMu.Unlock()
	latest := db.latestHeight.Load()
	if latest > height {
		return 0, fmt.Errorf("undo: log at %d is ahead of current state at %d", latest, height)
	}
	if latest == height {
		return height, nil
	}
	if latest > 0 {
		logger.Warn("undo log is behind current state; history below the current height is dropped",
			"undoLatest", latest, "current", height)
	}
	if err := db.raiseEarliest(height); err != nil {
		return 0, err
	}
	if err := writeMarker(db.storage, latestVersionKey, height, pebble.Sync); err != nil {
		return 0, fmt.Errorf("undo: record resumed height %d: %w", height, err)
	}
	return height, nil
}

// ApplyBlock queues block version's mutations for recording and takes ownership of current, the state
// after the block. mutations must not be modified afterwards. It panics before a successful Resume or
// after Close.
func (db *Database) ApplyBlock(version int64, mutations []mutation.Mutation, current LiveStateView) {
	if err := db.enqueue(pendingBlock{version: version, mutations: mutations, current: current}); err != nil {
		current.Close()
		panic(err)
	}
}

// ReplayBlock writes block version's mutations before Resume. version must follow the latest block. It errors
// once the store has resumed or closed.
func (db *Database) ReplayBlock(version int64, mutations []mutation.Mutation) error {
	db.lifecycleMu.Lock()
	defer db.lifecycleMu.Unlock()
	if db.closed {
		return errors.New("undo: replay on a closed store")
	}
	if db.head.Load() != nil {
		return errors.New("undo: replay after Resume")
	}
	height, err := db.writeBlock(version, mutations)
	if err != nil {
		return err
	}
	db.latestHeight.Store(height)
	return nil
}

// WaitForPendingWrites blocks until every block queued so far is applied, including during Close.
func (db *Database) WaitForPendingWrites() {
	done := make(chan struct{})
	if err := db.enqueue(pendingBlock{done: done}); err != nil {
		<-db.writerDone
		return
	}
	<-done
}

// enqueue submits a block or a write barrier to an open store.
func (db *Database) enqueue(block pendingBlock) error {
	db.lifecycleMu.RLock()
	defer db.lifecycleMu.RUnlock()
	if db.closed {
		return errors.New("undo: write queue is closed")
	}
	if block.done == nil && db.head.Load() == nil {
		return errors.New("undo: store is not resumed")
	}
	seidbmetrics.Send(db.queue, db.pending, block)
	return nil
}

func (db *Database) writeInBackground() {
	defer close(db.writerDone)
	for block := range db.pending {
		if block.done != nil {
			close(block.done)
			continue
		}
		if err := db.applyBlock(block.version, block.mutations, block.current); err != nil {
			// A block that cannot be written leaves a gap every later read below it would answer wrongly.
			panic(err)
		}
	}
}

// applyBlock writes block version and makes current the view reads fall back to.
func (db *Database) applyBlock(version int64, mutations []mutation.Mutation, current LiveStateView) error {
	height, err := db.writeBlock(version, mutations)
	if err != nil {
		current.Close()
		return err
	}
	db.publishHead(height, current)
	return nil
}

// writeBlock writes block version's records, then moves the latest-height marker to it, and returns
// the block's height. A crash in between leaves records only above the marker, which the block
// rewrites when it is applied again.
func (db *Database) writeBlock(version int64, mutations []mutation.Mutation) (height uint64, err error) {
	start := time.Now()
	defer func() {
		otelMetrics.applyLatency.Record(context.Background(), time.Since(start).Seconds(), successAttr(err))
		otelMetrics.applyRecords.Record(context.Background(), int64(len(mutations)))
	}()
	if height, err = heightOf(version); err != nil {
		return 0, err
	}
	// Blocks are contiguous: a skipped block leaves no records, and every read below it would
	// silently answer with a later value.
	if latest := db.latestHeight.Load(); height != latest+1 {
		return 0, fmt.Errorf("undo: block %d does not follow the latest applied block %d", height, latest)
	}
	if err := db.writeRecords(mutations, height/db.bucketSize, height); err != nil {
		return 0, err
	}
	if err := writeMarker(db.storage, latestVersionKey, height, pebble.NoSync); err != nil {
		return 0, fmt.Errorf("undo: record latest height %d: %w", height, err)
	}
	return height, nil
}

// writeRecords writes a record at height of each mutation's key holding its previous value, absent when that
// is nil.
func (db *Database) writeRecords(mutations []mutation.Mutation, bucket, height uint64) error {
	w := &recordWriter{
		db:     db,
		bucket: bucket,
		height: height,
		size:   max(minBatchRecords, (len(mutations)+writeParallelism-1)/writeParallelism),
	}
	for i := range mutations {
		w.add(mutations[i].Key, mutations[i].PreviousValue)
	}
	return w.finish()
}

// recordWriter stages one block's records into batches of size records, each committed in the
// background once full. Pebble inserts a batch into the memtable on one goroutine, and concurrent
// batches concurrently, so a large block goes out as batches committed in parallel.
type recordWriter struct {
	db             *Database
	bucket, height uint64
	size           int

	batch  *pebble.Batch
	staged int
	err    error
	g      errgroup.Group
}

// add stages the record of key, holding value, or absent when value is nil. A key no record can hold fails the
// block.
func (w *recordWriter) add(key, value []byte) {
	if w.err != nil {
		return
	}
	if err := checkKey(key); err != nil {
		w.err = err
		return
	}
	if w.batch == nil {
		w.batch = w.db.storage.NewBatch()
	}
	d := w.batch.SetDeferred(recordKeyLen(key), 1+len(value))
	encodeRecordKey(d.Key, w.bucket, key, w.height)
	d.Value[0] = valueAbsent
	if value != nil {
		d.Value[0] = valuePresent
		copy(d.Value[1:], value)
	}
	if err := d.Finish(); err != nil {
		w.err = fmt.Errorf("undo: stage record: %w", err)
		return
	}
	if w.staged++; w.staged == w.size {
		w.commit()
	}
}

// commit commits the staged batch in the background.
func (w *recordWriter) commit() {
	b, height := w.batch, w.height
	w.batch, w.staged = nil, 0
	w.g.Go(func() error {
		defer func() { _ = b.Close() }()
		if err := b.Commit(pebble.NoSync); err != nil {
			return fmt.Errorf("undo: commit block %d: %w", height, err)
		}
		return nil
	})
}

// finish commits what is still staged and waits for every batch.
func (w *recordWriter) finish() error {
	if w.batch != nil {
		if w.err != nil {
			_ = w.batch.Close()
		} else {
			w.commit()
		}
	}
	return errors.Join(w.err, w.g.Wait())
}

// head is a current-state view and the height it describes. The store holds one reference and
// every read in flight holds another; the last one released closes the view.
type head struct {
	height uint64
	view   LiveStateView
	refs   atomic.Int64
}

func (h *head) release() {
	if h.refs.Add(-1) == 0 {
		h.view.Close()
	}
}

// publishHead makes current, as of height, the view reads fall back to.
func (db *Database) publishHead(height uint64, current LiveStateView) {
	next := &head{height: height, view: current}
	next.refs.Store(1)
	if prev := db.head.Swap(next); prev != nil {
		prev.release()
	}
	db.latestHeight.Store(height)
}

// acquireHead pins the current head, or returns nil when none is bound.
func (db *Database) acquireHead() *head {
	for {
		h := db.head.Load()
		if h == nil {
			return nil
		}
		refs := h.refs.Load()
		if refs == 0 {
			// Retired between the load and here; the replacement is already published.
			continue
		}
		if h.refs.CompareAndSwap(refs, refs+1) {
			return h
		}
	}
}

// View reads the store at one height. It pins the buckets it reads, holding back pruning, so it must
// be closed promptly. Its reads fail once the database is closed.
type View struct {
	db        *Database
	height    uint64
	closeOnce sync.Once

	// closed records whether Close has been called.
	closed utils.CloseMarker[View]
}

// OpenView returns a view of the state after block version, and false when the store is closed or
// does not serve version.
func (db *Database) OpenView(version int64) (*View, bool) {
	db.lifecycleMu.RLock()
	defer db.lifecycleMu.RUnlock()
	if db.closed {
		return nil, false
	}
	height, err := heightOf(version)
	if err != nil {
		return nil, false
	}
	if h := db.head.Load(); h == nil || height > h.height || !db.pinHeight(height) {
		return nil, false
	}
	v := &View{db: db, height: height}
	v.closed = utils.MustClose(v, "undo view")
	return v, true
}

// pinHeight registers a view at height, which the prune passes from here on keep readable, and
// reports false when height is already below the earliest served height.
func (db *Database) pinHeight(height uint64) bool {
	db.mu.Lock()
	defer db.mu.Unlock()
	if height < db.earliestHeight.Load() {
		return false
	}
	db.openViews[height]++
	return true
}

func (db *Database) unpinHeight(height uint64) {
	db.mu.Lock()
	defer db.mu.Unlock()
	if db.openViews[height]--; db.openViews[height] == 0 {
		delete(db.openViews, height)
	}
}

// Close releases the view's pin. Idempotent.
func (v *View) Close() {
	v.closeOnce.Do(func() {
		v.closed.Close(v)
		v.db.unpinHeight(v.height)
	})
}

// Get returns key's value at the view's height, nil when it did not exist. A key no record can hold, and a read
// after the database is closed, return an error.
func (v *View) Get(key []byte) (_ []byte, err error) {
	if err := checkKey(key); err != nil {
		return nil, err
	}
	v.db.lifecycleMu.RLock()
	defer v.db.lifecycleMu.RUnlock()
	if v.db.closed {
		return nil, errors.New("undo: read on a closed store")
	}
	start := time.Now()
	probes := 0
	defer func() {
		otelMetrics.getLatency.Record(context.Background(), time.Since(start).Seconds(), successAttr(err))
		otelMetrics.getProbes.Record(context.Background(), int64(probes))
	}()
	// The newest head answers a read at any height below it the same way, since every record up to
	// it is written before it is published.
	h := v.db.acquireHead()
	defer h.release()
	if v.height == h.height {
		return foundValue(h.view.GetRaw(key)), nil
	}

	first := (v.height + 1) / v.db.bucketSize
	last := h.height / v.db.bucketSize
	itr, err := v.db.storage.NewIter(&pebble.IterOptions{
		LowerBound:   bucketBoundary(first),
		UpperBound:   bucketBoundary(last + 1),
		UseL6Filters: true,
	})
	if err != nil {
		return nil, fmt.Errorf("undo: create iterator: %w", err)
	}
	defer func() { err = errors.Join(err, itr.Close()) }()

	var seekKey []byte
	for bucket := first; bucket <= last; bucket++ {
		probes++
		seekKey = appendRecordKey(seekKey[:0], bucket, key, v.height+1)
		if !itr.SeekPrefixGE(seekKey) {
			if err := itr.Error(); err != nil {
				return nil, fmt.Errorf("undo: seek bucket %d: %w", bucket, err)
			}
			continue
		}
		height, err := decodeRecordHeight(itr.Key())
		if err != nil {
			return nil, err
		}
		// A record above the head belongs to a block the head's view does not include yet.
		if height > h.height {
			continue
		}
		return decodeValue(itr.Value())
	}
	return foundValue(h.view.GetRaw(key)), nil
}

// GetLatestVersion returns the latest block whose records are written and readable.
func (db *Database) GetLatestVersion() int64 {
	return int64(db.latestHeight.Load()) //nolint:gosec // heights enter the store as int64
}

// Head observes the latest block whose records are written and readable.
func (db *Database) Head() tmutils.AtomicRecv[uint64] { return db.latestHeight.Subscribe() }

// GetEarliestVersion returns the lowest height a view can open at.
func (db *Database) GetEarliestVersion() int64 {
	return int64(db.earliestHeight.Load()) //nolint:gosec // heights enter the store as int64
}

// raiseEarliest makes height the lowest served height when it is above the current one. The caller
// must hold historyMu.
func (db *Database) raiseEarliest(height uint64) error {
	if height <= db.earliestHeight.Load() {
		return nil
	}
	return db.setEarliestLocked(height)
}

// lowerEarliest makes height the lowest served height when it is below the current one. A rollback
// below the earliest height leaves no record above height, and a read at height needs none. The
// caller must hold historyMu.
func (db *Database) lowerEarliest(height uint64) error {
	if height >= db.earliestHeight.Load() {
		return nil
	}
	return db.setEarliestLocked(height)
}

// setEarliestLocked durably records height as the lowest served height, then publishes it.
// The caller must hold historyMu.
func (db *Database) setEarliestLocked(height uint64) error {
	if err := writeMarker(db.storage, earliestVersionKey, height, pebble.Sync); err != nil {
		return fmt.Errorf("undo: record earliest height %d: %w", height, err)
	}
	db.mu.Lock()
	defer db.mu.Unlock()
	db.earliestHeight.Store(height)
	return nil
}

// firstNeededBucket returns the lowest bucket a view at the earliest height or at an open view's
// height reads: a read at T needs records above T only.
func (db *Database) firstNeededBucket() uint64 {
	db.mu.Lock()
	defer db.mu.Unlock()
	lowest := db.earliestHeight.Load()
	for height := range db.openViews {
		lowest = min(lowest, height)
	}
	return (lowest + 1) / db.bucketSize
}

// SetPruningHeight sets the block below which the background pruner drops history, and returns without
// waiting for it. Repeating the block already set runs the pruner again, and a lower block is a no-op.
// It fails once the store is closed.
func (db *Database) SetPruningHeight(blockNumber uint64) error {
	db.lifecycleMu.RLock()
	defer db.lifecycleMu.RUnlock()
	if db.closed {
		return errors.New("undo: prune on a closed store")
	}
	for {
		current := db.pruneBelow.Load()
		if blockNumber < current {
			return nil
		}
		// A repeat still signals, retrying buckets a failed pass or an open view left behind.
		if blockNumber == current || db.pruneBelow.CompareAndSwap(current, blockNumber) {
			break
		}
	}
	select {
	case db.pruneRequested <- struct{}{}:
	default: // a signal is already pending, and the pruner reads pruneBelow when it takes it
	}
	return nil
}

// pruneInBackground drops history below pruneBelow each time SetPruningHeight raises it, until stopPruner
// is closed.
func (db *Database) pruneInBackground() {
	defer close(db.prunerDone)
	for {
		select {
		case <-db.stopPruner:
			return
		case <-db.pruneRequested:
		}
		blockNumber := db.pruneBelow.Load()
		if err := db.pruneHistoryBelow(blockNumber); err != nil {
			otelMetrics.pruneFailures.Add(context.Background(), 1)
			logger.Error("failed to prune undo history", "below", blockNumber, "err", err)
		}
	}
}

// stopPruning stops the background pruner and waits for a pass in flight to finish. Idempotent.
func (db *Database) stopPruning() {
	db.stopPrunerOnce.Do(func() { close(db.stopPruner) })
	<-db.prunerDone
}

// pruneHistoryBelow drops the history below blockNumber, clamped to the head, keeping blockNumber
// readable. It excises every bucket no read from there on needs, except those an open view still
// reads, which a later call excises. It fails once the store is closed.
func (db *Database) pruneHistoryBelow(blockNumber uint64) error {
	db.lifecycleMu.RLock()
	defer db.lifecycleMu.RUnlock()
	if db.closed {
		return errors.New("undo: prune on a closed store")
	}
	head := db.latestHeight.Load()
	if blockNumber == 0 || head == 0 {
		return nil
	}
	db.historyMu.Lock()
	defer db.historyMu.Unlock()
	if err := db.raiseEarliest(min(blockNumber, head)); err != nil {
		return err
	}
	firstKept := db.firstNeededBucket()
	if firstKept <= db.prunedBucket {
		return nil
	}
	start := time.Now()
	if err := db.storage.Excise(context.Background(), pebble.KeyRange{
		Start: bucketBoundary(db.prunedBucket),
		End:   bucketBoundary(firstKept),
	}); err != nil {
		return fmt.Errorf("undo: excise buckets [%d, %d): %w", db.prunedBucket, firstKept, err)
	}
	otelMetrics.exciseLatency.Record(context.Background(), time.Since(start).Seconds())
	otelMetrics.bucketsExcised.Add(context.Background(), int64(firstKept-db.prunedBucket)) //nolint:gosec // bucket counts are small
	logger.Info("excised undo buckets", "from", db.prunedBucket, "to", firstKept,
		"earliest", db.earliestHeight.Load(), "elapsed", time.Since(start))
	db.prunedBucket = firstKept
	return nil
}

// GetRollbackFloor returns head - rollbackWindow, or 0 when the window reaches below genesis: the
// records above any target can be discarded without a snapshot.
func (db *Database) GetRollbackFloor(rollbackWindow uint64) uint64 {
	head := db.latestHeight.Load()
	if head <= rollbackWindow {
		return 0
	}
	return head - rollbackWindow
}

// GetLatestBlock returns the latest applied block, 0 when none is.
func (db *Database) GetLatestBlock() (uint64, error) {
	return db.latestHeight.Load(), nil
}

// GetLatestBlock returns the latest block the closed undo log in dataDir holds. present is false when the
// log holds no block or dataDir does not exist. A dataDir holding no database is removed first.
func GetLatestBlock(dataDir string) (present bool, head uint64, err error) {
	if err := removeIfUninitialized(dataDir); err != nil {
		return false, 0, err
	}
	if _, statErr := os.Stat(dataDir); errors.Is(statErr, os.ErrNotExist) {
		return false, 0, nil
	}
	cache := pebble.NewCache(cacheSize)
	defer cache.Unref()
	opts := newPebbleOptions(cache)
	opts.ReadOnly = true
	storage, err := pebble.Open(dataDir, opts)
	if err != nil {
		return false, 0, fmt.Errorf("undo: open pebble read-only: %w", err)
	}
	defer func() { err = errors.Join(err, storage.Close()) }()
	bz, closer, err := storage.Get(latestVersionKey)
	if errors.Is(err, pebble.ErrNotFound) {
		return false, 0, nil
	}
	if err != nil {
		return false, 0, fmt.Errorf("undo: read marker %q: %w", latestVersionKey, err)
	}
	defer func() { _ = closer.Close() }()
	head, err = decodeMarker(latestVersionKey, bz)
	if err != nil {
		return false, 0, err
	}
	return true, head, nil
}

// removeIfUninitialized removes dataDir when it exists but holds no undo log. Any other dataDir is left alone.
func removeIfUninitialized(dataDir string) error {
	if _, err := os.Stat(dataDir); errors.Is(err, os.ErrNotExist) {
		return nil
	}
	desc, err := pebble.Peek(dataDir, vfs.Default)
	if err != nil {
		return fmt.Errorf("undo: inspect %s: %w", dataDir, err)
	}
	if desc.Exists {
		return nil
	}
	logger.Warn("removing an undo log directory that holds no database", "dir", dataDir)
	if err := os.RemoveAll(dataDir); err != nil {
		return fmt.Errorf("undo: remove %s: %w", dataDir, err)
	}
	return nil
}

// DiscardStateAbove removes every record above target from the undo log in dataDir and leaves the log
// at target, served from target when its earliest height was above it. A log below target, or none
// at all, is left alone. The database must not be open elsewhere. Rolling back to the same target again
// is a no-op. One that failed or was interrupted completes when run again.
func DiscardStateAbove(dataDir string, cfg config.StateStoreConfig, target uint64) (err error) {
	if _, statErr := os.Stat(dataDir); errors.Is(statErr, os.ErrNotExist) {
		return nil
	}
	db, err := OpenDB(dataDir, cfg)
	if err != nil {
		return fmt.Errorf("undo: open %s: %w", dataDir, err)
	}
	defer func() { err = errors.Join(err, db.Close()) }()
	if err := db.discardAbove(target); err != nil {
		return fmt.Errorf("undo: discard records above %d: %w", target, err)
	}
	return nil
}

// discardAbove removes every record above target, then moves the latest-height marker to target and
// lowers the earliest served height to it. Buckets above target's are excised and target's own
// bucket is scanned.
func (db *Database) discardAbove(target uint64) error {
	db.historyMu.Lock()
	defer db.historyMu.Unlock()
	latest := db.latestHeight.Load()
	if latest < target {
		return nil
	}
	targetBucket := target / db.bucketSize
	if err := db.exciseBucketsAbove(targetBucket); err != nil {
		return err
	}
	if err := db.deleteRecordsAbove(targetBucket, target); err != nil {
		return err
	}
	// The latest marker moves first: a crash before the earliest one follows leaves a log that
	// refuses reads rather than one that serves heights whose records are gone, and running the
	// rollback again completes it.
	if err := writeMarker(db.storage, latestVersionKey, target, pebble.Sync); err != nil {
		return fmt.Errorf("undo: record latest height %d: %w", target, err)
	}
	db.latestHeight.Store(target)
	if err := db.lowerEarliest(target); err != nil {
		return err
	}
	logger.Info("discarded undo records above the target", "target", target, "previousLatest", latest)
	return nil
}

// exciseBucketsAbove removes every bucket above bucket, up to the metadata. It reaches past the
// latest-height marker because a crash between a block's records and its marker leaves records
// above the marker, which can open a bucket the marker never reached.
func (db *Database) exciseBucketsAbove(bucket uint64) error {
	if err := db.storage.Excise(context.Background(), pebble.KeyRange{
		Start: bucketBoundary(bucket + 1),
		End:   bucketBoundary(metadataBucket),
	}); err != nil {
		return fmt.Errorf("undo: excise buckets above %d: %w", bucket, err)
	}
	return nil
}

// deleteRecordsAbove deletes the records of bucket written above height, committing every
// deleteBatchBytes.
func (db *Database) deleteRecordsAbove(bucket uint64, height uint64) error {
	itr, err := db.storage.NewIter(&pebble.IterOptions{
		LowerBound: bucketBoundary(bucket),
		UpperBound: bucketBoundary(bucket + 1),
	})
	if err != nil {
		return fmt.Errorf("undo: create iterator: %w", err)
	}
	defer func() { _ = itr.Close() }()
	b := db.storage.NewBatch()
	defer func() { _ = b.Close() }()
	for itr.First(); itr.Valid(); itr.Next() {
		recordHeight, err := decodeRecordHeight(itr.Key())
		if err != nil {
			return err
		}
		if recordHeight <= height {
			continue
		}
		if err := b.Delete(itr.Key(), nil); err != nil {
			return fmt.Errorf("undo: stage delete: %w", err)
		}
		if b.Len() >= deleteBatchBytes {
			if err := b.Commit(pebble.NoSync); err != nil {
				return fmt.Errorf("undo: commit deletes: %w", err)
			}
			b.Reset()
		}
	}
	if err := itr.Error(); err != nil {
		return fmt.Errorf("undo: scan bucket %d: %w", bucket, err)
	}
	return b.Commit(pebble.Sync)
}

// Close drains the write queue, releases the current-state view and closes Pebble. Views still open
// fail their reads from then on. Idempotent.
func (db *Database) Close() error {
	// Before lifecycleMu, which a prune pass in flight holds shared.
	db.stopPruning()
	db.lifecycleMu.Lock()
	defer db.lifecycleMu.Unlock()
	if db.closed {
		return nil
	}
	db.closed = true
	close(db.pending)
	<-db.writerDone
	db.stopMetrics()
	if h := db.head.Swap(nil); h != nil {
		h.release()
	}
	return db.storage.Close()
}

// decodeValue returns a copy of the value a record holds, nil when the key did not exist.
func decodeValue(v []byte) ([]byte, error) {
	if len(v) == 0 {
		return nil, errors.New("undo: empty record value")
	}
	switch v[0] {
	case valueAbsent:
		return nil, nil
	case valuePresent:
		// Non-nil even when empty: a found empty value is distinct from an absent key.
		return append([]byte{}, v[1:]...), nil
	default:
		return nil, fmt.Errorf("undo: unknown record tag %d", v[0])
	}
}

// foundValue returns value when found, as a non-nil slice even when empty, and nil otherwise.
func foundValue(value []byte, found bool) []byte {
	if !found {
		return nil
	}
	if value == nil {
		return []byte{}
	}
	return value
}

func successAttr(err error) metric.MeasurementOption {
	if err != nil {
		return failure
	}
	return success
}
