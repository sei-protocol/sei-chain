// Package littidx is the receipt store Giga runs: receipt bodies in LittDB, with a pebble tag
// index for eth_getLogs.
package littidx

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"math"
	"math/big"
	"math/rand"
	"os"
	"path/filepath"
	"sort"
	"sync"
	"sync/atomic"
	"time"

	abevm "github.com/sei-protocol/sei-chain/sei-tendermint/autobahn/evm"

	tmutils "github.com/sei-protocol/sei-chain/sei-tendermint/libs/utils"

	"github.com/sei-protocol/seilog"

	receiptmetrics "github.com/sei-protocol/sei-chain/sei-db/receipt_db/metrics"

	receiptdb "github.com/sei-protocol/sei-chain/sei-db/receipt_db"

	"github.com/ethereum/go-ethereum/common"
	ethtypes "github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/eth/filters"
	errorutils "github.com/sei-protocol/sei-chain/sei-db/common/errors"
	seidbmetrics "github.com/sei-protocol/sei-chain/sei-db/common/metrics"
	"github.com/sei-protocol/sei-chain/sei-db/common/unit"
	dbconfig "github.com/sei-protocol/sei-chain/sei-db/config"
	"github.com/sei-protocol/sei-chain/sei-db/db_engine/litt"
	"github.com/sei-protocol/sei-chain/sei-db/db_engine/litt/disktable/keymap"
	"github.com/sei-protocol/sei-chain/sei-db/db_engine/litt/littbuilder"
	litttypes "github.com/sei-protocol/sei-chain/sei-db/db_engine/litt/types"
	"github.com/sei-protocol/sei-chain/sei-db/db_engine/pebbledb"
	dbtypes "github.com/sei-protocol/sei-chain/sei-db/db_engine/types"
	"github.com/sei-protocol/sei-chain/sei-db/receipt_db/logfilter"
	receipttypes "github.com/sei-protocol/sei-chain/sei-db/receipt_db/types"
	"github.com/sei-protocol/sei-chain/x/evm/types"
	"go.opentelemetry.io/otel"
)

var logger = seilog.NewLogger("db", "receipt-db", "littidx")

// littReceiptStore stores receipt bodies in LittDB and supports eth_getLogs
// via a small pebble tag index (see tag_index.go).
//
// Giga opens this store, and only Giga. It requires every write to be contiguous
// with the head the store opened on — the property Giga establishes by converging
// its stores onto one height at startup — and refuses a write that skips a block
// or lands below the head (see requireNoSkippedBlock and requireNoBlockBelowHead).
//
// Receipt bytes live in LittDB's immutable append-only segments — large values
// never enter LSM compaction, and expired data is reclaimed by dropping whole
// segments. Each block is one LittDB value under its block number, holding the
// block's tx hashes and receipts (see block_value.go). Each tx hash is a
// secondary key aliasing its receipt's byte range, so eth_getTransactionReceipt
// is one LittDB lookup with no separate index. A block's receipts are written in
// one SetBlock() call, and a second write of the same block is refused. A block
// that produced no receipts is written too, so every block the store accepted
// has a key of its own.
//
// The pebble index holds the tag keys (tag_index.go) plus version
// metadata (m:latest / m:earliest).
//
// Durability: litt is flushed every littFlushInterval and index commits do not
// fsync, so after a crash either one may hold blocks the other lost. Startup
// recovery rolls both back to the lower of their heads (see PruneAfter).
//
// Retention: tag keys are pruned by block range, reads enforce the retention
// floor, and receipt bodies are reclaimed once they are both below that floor and
// older than litt's per-table TTL (see gcFilter).
//
// Exactly one driver enforces that retention, selected by cfg.ExternalPruning:
//
//   - unset: the background pruner below keeps the last KeepRecent blocks.
//   - set: the StorageGarbageCollector prunes through the gc.PrunableStore
//     implementation in receipt_gc.go, and startPruning stands down.
//
// Writes are applied in the background, so a receipt is not necessarily readable when SetReceipts
// returns. LatestVersion is the watermark of what has been applied; Close waits for the queue.
type littReceiptStore struct {
	writeMu  sync.Mutex
	values   litt.DB
	receipts litt.Table
	index    dbtypes.KeyValueDB

	latestVersion tmutils.AtomicSend[abevm.EvmHeight]
	// stagedVersion is the head the next write follows: latestVersion, or above it by a block whose
	// index commit is still in flight when writes are queued.
	stagedVersion atomic.Uint64
	// commitDone is closed once the index commit in flight lands. Guarded by writeMu.
	commitDone      chan struct{}
	earliestVersion atomic.Uint64

	keepRecent           int64
	pruneInterval        int64
	externalPruning      bool
	logFilterParallelism int
	// rewardPercentiles is the gas-weighted eth_feeHistory percentile set computed and stored
	// alongside each block's receipts (see ReceiptStoreConfig.RewardPercentiles).
	rewardPercentiles []float64
	stopBackground    chan struct{}
	backgroundWg      sync.WaitGroup
	closeOnce         sync.Once

	// Breaks a write into its stages. Only the writer goroutine records, so one timer serves the store.
	writePhases *seidbmetrics.PhaseTimer

	// Messages waiting for the writer, each a receiptWrite or a receiptWriteBarrier; writeQueue meters time
	// spent waiting on a full queue. A whole write is queued, so the depth is the receipt write's own. Nil means
	// writes apply inline.
	writes chan any

	// Orders admitting a write against shutting the writer down, so none is accepted into a queue
	// that will not be drained. queueWrite holds it shared; Close takes it exclusively.
	admission sync.RWMutex
	closing   bool

	writeQueue   *seidbmetrics.QueueMeter
	writeErr     atomic.Pointer[error]
	stopSampling context.CancelFunc
}

// receiptWrite is one block's receipts, waiting to be applied.
type receiptWrite struct {
	header tmutils.Option[abevm.EvmBlockHeader]
	height abevm.EvmHeight
	// baseFee is the base fee block height ran at, or nil.
	baseFee  *big.Int
	txBytes  uint64
	receipts []receipttypes.ReceiptRecord
}

// receiptWriteBarrier is sent by Flush().
type receiptWriteBarrier struct {
	// Closed once every write queued ahead of the barrier is applied.
	done chan struct{}
}

// writeQueueSampleIntervalSeconds is how often the write queue's depth is read. Sampling on a timer
// rather than at each send keeps the reading unbiased by the send rate.
const writeQueueSampleIntervalSeconds = 1

var _ receiptdb.GigaReceiptStore = (*littReceiptStore)(nil)

var (
	receiptLatestVersionKey   = []byte("m:latest")
	receiptEarliestVersionKey = []byte("m:earliest")
)

const (
	littReceiptTableName = "receipts"
	// littValuesDirName is the store-directory subdirectory holding the littdb
	// receipt bodies.
	littValuesDirName = "littdb"
	// littIndexDirName is the store-directory subdirectory holding the pebble tag
	// index and the store's version metadata.
	littIndexDirName = "log-index"
	// littFlushInterval is roughly one flush per block at Giga throughput (a
	// block is ~7ms), bounding crash loss to about a single block. Flushing this
	// often is only cheap because litt flushes its keymap asynchronously, off the
	// control loop; without that, a per-block flush regresses write throughput
	// badly (≈-48% observed before the async keymap landed).
	littFlushInterval = 5 * time.Millisecond
	// littRetentionTime is litt's per-table TTL: the failsafe minimum age before a
	// receipt body may be reclaimed. It is a flat duration rather than a function of
	// any block count, since how much history this store keeps is decided by the
	// retention floor that gcFilter enforces.
	littRetentionTime = time.Hour
)

// littBlockKey is the primary LittDB key of a block's value: its block number. Its 8-byte length is disjoint
// from the tx-hash and hash-list secondary keys.
func littBlockKey(blockNumber uint64) []byte {
	return encodeBlockNumber(blockNumber)
}

// decodeBlockKey returns the block a primary LittDB key names (see littBlockKey()).
func decodeBlockKey(key []byte) (uint64, error) {
	if len(key) != blockNumLen {
		return 0, fmt.Errorf("unexpected primary receipt key length %d (want %d)", len(key), blockNumLen)
	}
	return decodeBlockNumber(key), nil
}

// gcFilter reports whether litt may reclaim key, making the retention floor a precondition so the
// per-table TTL can only ever reclaim what the floor has already released.
//
// Only primary block keys gate; secondaries alias part of their block's value in its own segment, so the
// block key is what holds that segment back. A floor of 0 means none has been established yet and
// blocks everything.
func (s *littReceiptStore) gcFilter(key []byte, isPrimaryKey bool) (bool, error) {
	if !isPrimaryKey {
		return true, nil
	}
	blockNumber, err := decodeBlockKey(key)
	if err != nil {
		return false, err
	}
	return blockNumber < s.earliestVersion.Load(), nil
}

// NewReceiptStore opens the Giga receipt store in config.DBDirectory.
func NewReceiptStore(config dbconfig.ReceiptStoreConfig) (receiptdb.GigaReceiptStore, error) {
	start := time.Now()
	logger.Info("Opening the receipt store")
	if config.DBDirectory == "" {
		return nil, errors.New("receipt store db directory not configured")
	}
	store, err := newLittReceiptStore(config)
	if err != nil {
		return nil, fmt.Errorf("open the litt receipt store: %w", err)
	}
	logger.Info("Opened the receipt store", "elapsed", time.Since(start),
		"earliest", store.EarliestVersion(), "latest", store.LatestVersion())
	return store, nil
}

func newLittReceiptStore(cfg dbconfig.ReceiptStoreConfig) (receiptdb.GigaReceiptStore, error) {
	if err := os.MkdirAll(cfg.DBDirectory, 0o750); err != nil {
		return nil, fmt.Errorf("failed to create receipt store directory: %w", err)
	}
	littConfig, err := litt.DefaultConfig(filepath.Join(cfg.DBDirectory, littValuesDirName))
	if err != nil {
		return nil, fmt.Errorf("failed to build littdb config: %w", err)
	}
	// Receipt-workload tuning: this is a small-value, many-keys workload (every
	// tx hash is a key), the opposite of litt's few-large-values default. The
	// stock seal triggers fire every few thousand tiny keys / 2MB of key file
	// and stall throughput, so raise the key-count and key-file caps past a
	// retention window and let only the value-file size bind segment seals.
	littConfig.MaxSegmentKeyCount = 100_000_000
	littConfig.TargetSegmentFileSize = 512 * unit.MB
	littConfig.TargetSegmentKeyFileSize = 5 * unit.GB
	littConfig.KeymapType = keymap.PebbleDBKeymapType

	// MetricsServeEndpoint stays false: litt records into the process-wide MeterProvider rather than
	// standing up a registry and port of its own.
	littConfig.MetricsEnabled = cfg.LittMetricsEnabled

	values, err := littbuilder.NewDB(littConfig)
	if err != nil {
		return nil, fmt.Errorf("failed to open littdb: %w", err)
	}
	// getLogs per-query block fan-out; non-positive config falls back to the default.
	logFilterParallelism := cfg.LogFilterParallelism
	if logFilterParallelism <= 0 {
		logFilterParallelism = dbconfig.DefaultReceiptLogFilterParallelism
	}
	rewardPercentiles := cfg.RewardPercentiles
	if len(rewardPercentiles) == 0 {
		rewardPercentiles = receiptmetrics.DefaultRewardPercentiles
	}

	// Built before its table, because the table's GC filter is a method on it.
	s := &littReceiptStore{
		values:               values,
		keepRecent:           int64(cfg.KeepRecent),
		pruneInterval:        int64(cfg.PruneIntervalSeconds),
		externalPruning:      cfg.ExternalPruning,
		logFilterParallelism: logFilterParallelism,
		rewardPercentiles:    rewardPercentiles,
		stopBackground:       make(chan struct{}),
	}

	tableConfig := litt.DefaultTableConfig(littReceiptTableName)
	// single shard: flushing one file is cheaper; sharding mainly helps across multiple disks
	tableConfig.ShardingFactor = 1
	tableConfig.GCFilter = s.gcFilter
	tableConfig.WriteCacheSize = cfg.LittWriteCacheSize
	tableConfig.ReadCacheSize = cfg.LittReadCacheSize
	receipts, err := values.BuildTable(tableConfig)
	if err != nil {
		_ = values.Close()
		return nil, fmt.Errorf("failed to open littdb receipts table: %w", err)
	}
	s.receipts = receipts
	// A TTL is necessary for litt to collect at all, and gcFilter makes it insufficient on its own.
	if err := receipts.SetTTL(littRetentionTime); err != nil {
		_ = values.Close()
		return nil, fmt.Errorf("failed to set littdb ttl: %w", err)
	}

	indexCfg := pebbledb.DefaultConfig()
	indexCfg.DataDir = filepath.Join(cfg.DBDirectory, littIndexDirName)
	index, err := pebbledb.Open(context.Background(), &indexCfg)
	if err != nil {
		_ = values.Close()
		return nil, fmt.Errorf("failed to open receipt log index: %w", err)
	}
	s.index = index

	receiptMeter := otel.Meter("seidb_receipt")
	s.writePhases = seidbmetrics.NewPhaseTimer(receiptMeter, "receipt_store_write")
	if cfg.AsyncWriteBuffer > 0 {
		s.writes = make(chan any, cfg.AsyncWriteBuffer)
		s.writeQueue = seidbmetrics.NewQueueMeter(receiptMeter, "receipt_write")
		s.startWriter()

		samplingCtx, stopSampling := context.WithCancel(context.Background())
		s.stopSampling = stopSampling
		s.writeQueue.SampleDepth(samplingCtx, writeQueueSampleIntervalSeconds,
			func() int { return len(s.writes) })
	}

	s.latestVersion = tmutils.NewAtomicSend(abevm.EvmHeight(s.readMeta(receiptLatestVersionKey)))
	s.stagedVersion.Store(uint64(s.LatestVersion()))
	s.earliestVersion.Store(s.readMeta(receiptEarliestVersionKey))
	s.startPruning()
	s.startFlusher()
	return s, nil
}

func (s *littReceiptStore) readMeta(key []byte) uint64 {
	val, err := s.index.Get(key)
	if err != nil || len(val) != blockNumLen {
		return 0
	}
	height := binary.BigEndian.Uint64(val)
	if height > math.MaxInt64 {
		return 0
	}
	return height
}

func (s *littReceiptStore) LatestVersion() abevm.EvmHeight { return s.latestVersion.Load() }

func (s *littReceiptStore) Head() tmutils.AtomicRecv[abevm.EvmHeight] {
	return s.latestVersion.Subscribe()
}

func (s *littReceiptStore) EarliestVersion() abevm.EvmHeight {
	return abevm.EvmHeight(s.earliestVersion.Load())
}

// GetBlockTxHashes returns the retained block's transaction hashes in execution order, or None if the block is not
// retained.
func (s *littReceiptStore) GetBlockTxHashes(height abevm.EvmHeight) (tmutils.Option[[]common.Hash], error) {
	if !s.retainsBlock(height) {
		return tmutils.None[[]common.Hash](), nil
	}
	blockNumber := uint64(height)
	bz, exists, err := s.receipts.Get(blockTxHashesKey(blockNumber))
	if err != nil {
		return tmutils.None[[]common.Hash](), fmt.Errorf("read tx hashes for block %d: %w", blockNumber, err)
	}
	if !exists {
		return tmutils.None[[]common.Hash](), nil
	}
	hashes, err := deserializeBlockTxHashes(bz)
	if err != nil {
		return tmutils.None[[]common.Hash](), fmt.Errorf("decode tx hashes for block %d: %w", blockNumber, err)
	}
	return tmutils.Some(hashes), nil
}

// GetBlockReceipts returns the retained block's receipts in execution order, or None if the block is not
// retained.
func (s *littReceiptStore) GetBlockReceipts(height abevm.EvmHeight) (tmutils.Option[[]receipttypes.ReceiptRecord], error) {
	blockNumber := height
	if !s.retainsBlock(blockNumber) {
		return tmutils.None[[]receipttypes.ReceiptRecord](), nil
	}
	value, exists, err := s.receipts.Get(littBlockKey(uint64(blockNumber)))
	if err != nil {
		return tmutils.None[[]receipttypes.ReceiptRecord](),
			fmt.Errorf("read receipts for block %d: %w", blockNumber, err)
	}
	if !exists {
		return tmutils.None[[]receipttypes.ReceiptRecord](), nil
	}
	receipts, err := deserializeBlockValue(value)
	if err != nil {
		return tmutils.None[[]receipttypes.ReceiptRecord](),
			fmt.Errorf("decode receipts for block %d: %w", blockNumber, err)
	}
	records := make([]receipttypes.ReceiptRecord, len(receipts))
	for i, receipt := range receipts {
		data, err := decodeReceiptData(receipt.record)
		if err != nil {
			return tmutils.None[[]receipttypes.ReceiptRecord](),
				fmt.Errorf("decode receipt %s: %w", receipt.txHash, err)
		}
		// gogoproto Unmarshal copies all byte and string fields, so it is safe over LittDB's shared buffer.
		var parsed types.Receipt
		if err := parsed.Unmarshal(data.Body); err != nil {
			return tmutils.None[[]receipttypes.ReceiptRecord](),
				fmt.Errorf("unmarshal receipt %s: %w", receipt.txHash, err)
		}
		records[i] = receipttypes.ReceiptRecord{TxHash: receipt.txHash, Receipt: &parsed}
	}
	return tmutils.Some(records), nil
}

// retainsBlock reports whether blockNumber lies within the store's retention floor and head.
func (s *littReceiptStore) retainsBlock(blockNumber abevm.EvmHeight) bool {
	head := s.LatestVersion()
	return head > 0 && blockNumber <= head && !s.belowRetentionFloor(blockNumber)
}

func (s *littReceiptStore) SetLatestVersion(version int64) error {
	if version <= 0 {
		return nil
	}
	height := abevm.EvmHeight(version) //nolint:gosec // Positive above.
	if height <= s.LatestVersion() {
		return nil
	}
	err := s.index.Set(receiptLatestVersionKey, encodeBlockNumber(uint64(height)), dbtypes.WriteOptions{})
	if err != nil {
		return err
	}
	s.latestVersion.Store(height)
	if raw := uint64(height); raw > s.stagedVersion.Load() {
		s.stagedVersion.Store(raw)
	}
	return nil
}

func (s *littReceiptStore) SetEarliestVersion(version int64) error {
	// The retention floor only moves forward; never re-expose pruned blocks.
	if version <= 0 {
		return nil
	}
	height := uint64(version) //nolint:gosec // block heights fit within uint64
	if height <= s.earliestVersion.Load() {
		return nil
	}
	err := s.index.Set(receiptEarliestVersionKey, encodeBlockNumber(height), dbtypes.WriteOptions{})
	if err != nil {
		return err
	}
	s.earliestVersion.Store(height)
	return nil
}

func (s *littReceiptStore) GetReceipt(_ context.Context, txHash common.Hash) (*types.Receipt, error) {
	val, exists, err := s.receipts.Get(txHash[:])
	if err != nil {
		return nil, err
	}
	if !exists {
		return nil, receiptdb.ErrNotFound
	}
	data, err := decodeReceiptData(val)
	if err != nil {
		return nil, err
	}
	var r types.Receipt
	// gogoproto Unmarshal copies all byte/string fields, so it is safe over
	// litt's cache-shared buffer.
	if err := r.Unmarshal(data.Body); err != nil {
		return nil, err
	}
	// Enforce the KeepRecent floor: litt expires values lazily via TTL, so a
	// pruned block may still be physically present.
	if s.belowRetentionFloor(abevm.EvmHeight(r.BlockNumber)) {
		return nil, receiptdb.ErrNotFound
	}
	return &r, nil
}

func (s *littReceiptStore) belowRetentionFloor(blockNumber abevm.EvmHeight) bool {
	return blockNumber < s.EarliestVersion()
}

// GetBlockStats returns the aggregate stats staged alongside blockNumber's receipts, or
// receiptdb.ErrBlockStatsNotSupported when none was recorded.
func (s *littReceiptStore) GetBlockStats(_ context.Context, blockNumber abevm.EvmHeight) (receipttypes.BlockStats, error) {
	if s.belowRetentionFloor(blockNumber) {
		return receipttypes.BlockStats{}, receiptdb.ErrNotFound
	}
	val, err := s.index.Get(blockStatsKey(uint64(blockNumber)))
	if err != nil {
		if errorutils.IsNotFound(err) {
			return receipttypes.BlockStats{}, receiptdb.ErrBlockStatsNotSupported
		}
		return receipttypes.BlockStats{}, err
	}
	stats, err := decodeBlockStats(val)
	if err != nil {
		// A decode failure here reports receiptdb.ErrBlockStatsNotSupported, not the raw error.
		logger.Error("failed to decode block stats, falling back", "block", blockNumber, "err", err)
		return receipttypes.BlockStats{}, receiptdb.ErrBlockStatsNotSupported
	}
	return stats, nil
}

// SetBlock writes a finalized EVM header and its receipts.
func (s *littReceiptStore) SetBlock(ctx context.Context, header abevm.EvmBlockHeader, txBytes uint64, receipts []receipttypes.ReceiptRecord) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := receiptdb.ValidateBlockReceipts(header, receipts); err != nil {
		return err
	}
	return s.enqueueBlock(header.Height, header.BaseFee.ToBig(), txBytes, receipts, tmutils.Some(header))
}

// SetReceiptsForTesting writes synthetic receipt fixtures.
func (s *littReceiptStore) SetReceiptsForTesting(_ context.Context, height int64, baseFee *big.Int, receipts []receipttypes.ReceiptRecord) error {
	if err := checkBlockBaseFee(baseFee); err != nil {
		return err
	}
	if baseFee != nil {
		baseFee = new(big.Int).Set(baseFee)
	}
	if height < 0 {
		return fmt.Errorf("receipt block height must not be negative: %d", height)
	}
	return s.enqueueBlock(abevm.EvmHeight(height), baseFee, 0, receipts, tmutils.None[abevm.EvmBlockHeader]()) //nolint:gosec // Non-negative above.
}

func (s *littReceiptStore) enqueueBlock(height abevm.EvmHeight, baseFee *big.Int, txBytes uint64, receipts []receipttypes.ReceiptRecord, header tmutils.Option[abevm.EvmBlockHeader]) error {
	if s.writes == nil {
		return s.applyReceipts(height, baseFee, txBytes, receipts, header)
	}
	if err := s.writeFailure(); err != nil {
		return err
	}
	return s.queueWrite(receiptWrite{height: height, baseFee: baseFee, txBytes: txBytes, receipts: receipts, header: header})
}

func (s *littReceiptStore) Flush() error {
	if s.writes != nil {
		done := make(chan struct{})
		if err := s.queueWrite(receiptWriteBarrier{done: done}); err != nil {
			return fmt.Errorf("queue a write barrier: %w", err)
		}
		<-done
	}
	// The last write the writer applied may still be committing its index batch.
	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	return s.awaitIndexCommit()
}

// ErrStoreClosed is returned by a write the store can no longer apply, the writer having stopped.
var ErrStoreClosed = errors.New("receipt store is closed")

// queueWrite hands a receiptWrite or receiptWriteBarrier to the writer, waiting for room when the queue is full
// and refusing once the store is closing.
func (s *littReceiptStore) queueWrite(message any) error {
	// Held across the send, not merely to read the flag: Close takes it exclusively before stopping
	// the writer, so a write admitted here always reaches a writer that is still running.
	s.admission.RLock()
	defer s.admission.RUnlock()
	if s.closing {
		return ErrStoreClosed
	}
	seidbmetrics.Send(s.writeQueue, s.writes, message)
	return nil
}

// applyReceipts writes a block's receipt bodies, log index and version marker, and reports what it
// committed. The write itself is writeReceipts; this wrapper is where the count is taken, so a
// failed write is not counted as one.
func (s *littReceiptStore) applyReceipts(height abevm.EvmHeight, baseFee *big.Int, txBytes uint64, receipts []receipttypes.ReceiptRecord, header tmutils.Option[abevm.EvmBlockHeader]) error {
	written, err := s.writeReceipts(height, baseFee, txBytes, receipts, header)
	if err != nil {
		return err
	}
	// The async writer has no request context of its own, so the measurement is unattributed.
	receiptmetrics.RecordReceiptsWritten(context.Background(), written)
	return nil
}

// writeReceipts writes the receipts to litt, then commits their tag keys, block stats and the new
// head to the index in one batch. baseFee, when not nil, is block height's base fee. It returns the
// records it wrote.
func (s *littReceiptStore) writeReceipts(
	height abevm.EvmHeight,
	baseFee *big.Int,
	txBytes uint64,
	receipts []receipttypes.ReceiptRecord,
	header tmutils.Option[abevm.EvmBlockHeader],
) ([]receipttypes.ReceiptRecord, error) {
	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	blockNumbers, receiptsByBlock := groupReceiptRecordsByBlock(receipts)
	if len(blockNumbers) == 0 {
		// A block that produced no receipts is still written, with no receipts in it, so the block reads
		// find it.
		blockNumbers = []abevm.EvmHeight{height}
	}
	maxBlock := blockNumbers[len(blockNumbers)-1]
	if maxBlock > math.MaxInt64 {
		return nil, fmt.Errorf("receipt block height %d exceeds int64", maxBlock)
	}
	if err := s.requireNoSkippedBlock(blockNumbers); err != nil {
		return nil, err
	}
	if err := s.requireNoBlockBelowHead(blockNumbers); err != nil {
		return nil, err
	}

	// Closes the stage in flight, so the gap until the next write is charged to neither.
	defer s.writePhases.Reset()

	batch := s.index.NewBatch()
	committing := false
	defer func() {
		if !committing {
			_ = batch.Close()
		}
	}()

	var written []receipttypes.ReceiptRecord
	for _, blockNumber := range blockNumbers {
		var blockBaseFee *big.Int
		var blockTxBytes uint64
		if blockNumber == height {
			blockBaseFee = baseFee
			blockTxBytes = txBytes
		}
		blockWritten, err := s.writeBlock(batch, blockNumber, blockBaseFee, blockTxBytes, receiptsByBlock[blockNumber])
		if err != nil {
			return nil, err
		}
		written = append(written, blockWritten...)
	}

	if block, ok := header.Get(); ok {
		if err := stageBlockMetadata(batch, block); err != nil {
			return nil, err
		}
	}
	historyStart, err := s.stageHistoryStart(batch, blockNumbers[0])
	if err != nil {
		return nil, err
	}
	newLatest := abevm.EvmHeight(s.stagedVersion.Load())
	if maxBlock > newLatest {
		newLatest = maxBlock
		if err := batch.Set(receiptLatestVersionKey, encodeBlockNumber(uint64(maxBlock))); err != nil {
			return nil, err
		}
	}
	// Index commits land in block order, so the previous one lands before this one starts.
	s.writePhases.SetPhase("commit_index")
	if err := s.awaitIndexCommit(); err != nil {
		return nil, err
	}
	if s.writes == nil {
		if err := batch.Commit(dbtypes.WriteOptions{}); err != nil {
			return nil, err
		}
		s.publishHistoryStart(historyStart)
		s.stagedVersion.Store(uint64(newLatest))
		s.latestVersion.Store(newLatest)
		return written, nil
	}
	s.publishHistoryStart(historyStart)
	s.stagedVersion.Store(uint64(newLatest))
	committing = true
	done := make(chan struct{})
	s.commitDone = done
	go func() {
		defer close(done)
		err := batch.Commit(dbtypes.WriteOptions{})
		_ = batch.Close()
		if err != nil {
			logger.Error("failed to commit receipt log index", "height", maxBlock, "err", err)
			s.writeErr.CompareAndSwap(nil, &err)
			return
		}
		s.latestVersion.Store(newLatest)
	}()
	return written, nil
}

// awaitIndexCommit waits for the index commit in flight, if any, and returns the first write failure.
// The caller holds writeMu.
func (s *littReceiptStore) awaitIndexCommit() error {
	if s.commitDone != nil {
		<-s.commitDone
		s.commitDone = nil
	}
	return s.writeFailure()
}

// stageHistoryStart stages firstBlock as the retention floor when the store records no block and
// no floor yet, and returns the floor it staged. The caller holds writeMu.
func (s *littReceiptStore) stageHistoryStart(batch dbtypes.Batch, firstBlock abevm.EvmHeight) (tmutils.Option[abevm.EvmHeight], error) {
	if s.stagedVersion.Load() > 0 || s.earliestVersion.Load() > 0 {
		return tmutils.None[abevm.EvmHeight](), nil
	}
	// A store first written above the chain's first block, such as one enabled on an existing home
	// or state synced, holds nothing below this write.
	if err := batch.Set(receiptEarliestVersionKey, encodeBlockNumber(uint64(firstBlock))); err != nil {
		return tmutils.None[abevm.EvmHeight](), err
	}
	return tmutils.Some(firstBlock), nil
}

// publishHistoryStart makes a retention floor stageHistoryStart staged visible to readers.
func (s *littReceiptStore) publishHistoryStart(floor tmutils.Option[abevm.EvmHeight]) {
	if f, ok := floor.Get(); ok {
		s.earliestVersion.Store(uint64(f))
	}
}

// writeBlock appends one block's value to LittDB and stages its tag keys and base-fee-aware stats.
func (s *littReceiptStore) writeBlock(
	batch dbtypes.Batch,
	blockNumber abevm.EvmHeight,
	baseFee *big.Int,
	txBytes uint64,
	records []receipttypes.ReceiptRecord,
) ([]receipttypes.ReceiptRecord, error) {
	sortRecordsByTxIndex(records)
	s.writePhases.SetPhase("require_unwritten_block")
	if err := s.requireUnwrittenBlock(blockNumber); err != nil {
		return nil, err
	}

	s.writePhases.SetPhase("encode_values")
	receipts := make([]blockReceipt, 0, len(records))
	for _, record := range records {
		body, err := record.MarshaledReceipt()
		if err != nil {
			return nil, err
		}
		receipts = append(receipts, blockReceipt{
			txHash: record.TxHash,
			record: encodeReceiptData(receiptData{
				Header: TxHeader{
					BlockNumber: uint64(blockNumber),
					Offset:      record.TxOffset,
					Length:      record.TxLength,
				},
				Body: body,
			}),
		})
	}
	value, recordOffsets := serializeBlockValue(receipts)

	// One secondary key aliases the block's hash list, and each tx hash aliases its own receipt record.
	secondaryKeys := make([]*litttypes.SecondaryKey, 0, 1+len(receipts))
	secondaryKeys = append(secondaryKeys, &litttypes.SecondaryKey{
		Key:    blockTxHashesKey(uint64(blockNumber)),
		Offset: 0,
		Length: blockTxHashesLen(len(receipts)),
	})
	for i, receipt := range receipts {
		txHash := make([]byte, common.HashLength)
		copy(txHash, receipt.txHash[:])
		secondaryKeys = append(secondaryKeys, &litttypes.SecondaryKey{
			Key:    txHash,
			Offset: recordOffsets[i],
			Length: uint32(len(receipt.record)), //nolint:gosec // receipt sizes fit within uint32
		})
	}

	s.writePhases.SetPhase("litt_put")
	if err := s.receipts.Put(littBlockKey(uint64(blockNumber)), value, secondaryKeys...); err != nil {
		return nil, fmt.Errorf("write receipt block %d: %w", blockNumber, err)
	}

	s.writePhases.SetPhase("stage_tag_keys")
	if err := s.stageTagKeys(batch, uint64(blockNumber), records); err != nil {
		return nil, err
	}

	s.writePhases.SetPhase("stage_block_stats")
	if err := s.stageBlockStats(batch, blockNumber, baseFee, txBytes, records); err != nil {
		return nil, err
	}
	return records, nil
}

// stageBlockStats stages the block's aggregate stats, with baseFee as its base fee, onto the index
// batch.
func (s *littReceiptStore) stageBlockStats(
	batch dbtypes.Batch,
	blockNumber abevm.EvmHeight,
	baseFee *big.Int,
	txBytes uint64,
	records []receipttypes.ReceiptRecord,
) error {
	stats := receiptmetrics.ComputeBlockStats(records, s.rewardPercentiles)
	stats.BaseFee = baseFee
	stats.TxBytes = txBytes
	return batch.Set(blockStatsKey(uint64(blockNumber)), encodeBlockStats(stats))
}

// requireNoSkippedBlock refuses a write that would leave a block unrecorded between the store's
// head and this write, where the block reads would report it absent despite its lying within the
// store's range. blockNumbers must be sorted ascending.
//
// Contiguity is the caller's to maintain, and Giga's startup convergence is what maintains it, so a
// refusal here reports a broken invariant rather than a store that has fallen behind the chain.
func (s *littReceiptStore) requireNoSkippedBlock(blockNumbers []abevm.EvmHeight) error {
	head := abevm.EvmHeight(s.stagedVersion.Load())
	if head <= 0 {
		// Nothing is recorded yet, so this write establishes where the store's history begins.
		return nil
	}
	next := head + 1
	for _, blockNumber := range blockNumbers {
		if blockNumber > next {
			return fmt.Errorf("receipt write for block %d skips block %d; the store's head is %d",
				blockNumber, next, head)
		}
		if blockNumber >= next {
			next = blockNumber + 1
		}
	}
	return nil
}

// requireNoBlockBelowHead refuses a write for a block below the store's head. Recovery takes the newest
// block in LittDB as the LittDB head, which holds only while blocks are written in ascending order.
// blockNumbers must be sorted ascending.
func (s *littReceiptStore) requireNoBlockBelowHead(blockNumbers []abevm.EvmHeight) error {
	head := abevm.EvmHeight(s.stagedVersion.Load())
	if head <= 0 || blockNumbers[0] >= head {
		return nil
	}
	return fmt.Errorf("receipt write for block %d is below the store's head %d", blockNumbers[0], head)
}

// requireUnwrittenBlock returns an error if LittDB already holds blockNumber. A block's receipts must arrive in
// one SetBlock() call. A block above the store's head comes from a write whose index commit was lost, and
// startup recovery deletes it.
func (s *littReceiptStore) requireUnwrittenBlock(blockNumber abevm.EvmHeight) error {
	exists, err := s.receipts.Exists(littBlockKey(uint64(blockNumber)))
	if err != nil {
		return fmt.Errorf("check whether receipt block %d was written: %w", blockNumber, err)
	}
	if !exists {
		return nil
	}
	head := abevm.EvmHeight(s.stagedVersion.Load())
	if blockNumber > head {
		return fmt.Errorf("receipt block %d is already in LittDB above the store's head %d; "+
			"restart the node so recovery can remove it", blockNumber, head)
	}
	return fmt.Errorf("receipt block %d was already written; a block's receipts must arrive in one "+
		"SetBlock() call", blockNumber)
}

// FilterLogs answers eth_getLogs via the tag index or, when crit names no address
// or topic, from each block's receipts value. Both bounds inclusive; for a single
// block set fromBlock == toBlock.
func (s *littReceiptStore) FilterLogs(
	ctx context.Context,
	fromBlock abevm.EvmHeight,
	toBlock abevm.EvmHeight,
	crit filters.FilterCriteria,
	budget *logfilter.LogBudget,
) ([]*ethtypes.Log, error) {
	if fromBlock > toBlock {
		return nil, fmt.Errorf("fromBlock (%d) > toBlock (%d)", fromBlock, toBlock)
	}
	return s.filterLogsByTags(ctx, uint64(fromBlock), uint64(toBlock), crit, budget)
}

// startWriter applies queued receipt writes in the order they were enqueued, until the store closes.
// It drains what it holds before returning, so a clean shutdown applies them all and an unclean exit
// loses the queue.
func (s *littReceiptStore) startWriter() {
	s.backgroundWg.Add(1)
	go func() {
		defer s.backgroundWg.Done()
		for {
			select {
			case write := <-s.writes:
				s.applyWrite(write)
			case <-s.stopBackground:
				for {
					select {
					case write := <-s.writes:
						s.applyWrite(write)
					default:
						return
					}
				}
			}
		}
	}()
}

// applyWrite handles one queued message, keeping the first write failure for its callers to collect.
// Nothing is applied after a failure: a later block carries its own version marker and would publish
// a head above one whose receipts were never written.
func (s *littReceiptStore) applyWrite(message any) {
	switch m := message.(type) {
	case receiptWriteBarrier:
		close(m.done)
	case receiptWrite:
		if s.writeFailure() != nil {
			return
		}
		if err := s.applyReceipts(m.height, m.baseFee, m.txBytes, m.receipts, m.header); err != nil {
			logger.Error("failed to write receipts", "height", m.height, "err", err)
			s.writeErr.CompareAndSwap(nil, &err)
		}
	default:
		err := fmt.Errorf("unknown receipt writer message %T", message)
		logger.Error("receipt writer failed", "err", err)
		s.writeErr.CompareAndSwap(nil, &err)
	}
}

// writeFailure returns the first failure a queued write hit. It latches, so every later caller sees
// it rather than the first to ask consuming it.
func (s *littReceiptStore) writeFailure() error {
	if err := s.writeErr.Load(); err != nil {
		return *err
	}
	return nil
}

// startFlusher bounds litt durability lag to littFlushInterval from a
// background goroutine so block commit never waits on an fsync.
func (s *littReceiptStore) startFlusher() {
	s.backgroundWg.Add(1)
	go func() {
		defer s.backgroundWg.Done()
		ticker := time.NewTicker(littFlushInterval)
		defer ticker.Stop()
		for {
			select {
			case <-s.stopBackground:
				return
			case <-ticker.C:
				if err := s.receipts.Flush(); err != nil {
					logger.Error("failed to flush littdb receipts", "err", err)
				}
			}
		}
	}()
}

func (s *littReceiptStore) Close() error {
	var err error
	s.closeOnce.Do(func() {
		// Exclusive and before the writer stops, so it takes effect only once the writes already
		// admitted have been handed over.
		s.admission.Lock()
		s.closing = true
		s.admission.Unlock()

		if s.stopSampling != nil {
			s.stopSampling()
		}
		close(s.stopBackground)
		// The writer drains what it holds before returning, so this is where queued writes land.
		s.backgroundWg.Wait()
		s.writeMu.Lock()
		_ = s.awaitIndexCommit()
		s.writeMu.Unlock()
		err = s.writeFailure()
		// litt's Close flushes, so the last sub-interval of writes is durable.
		if valuesErr := s.values.Close(); err == nil {
			err = valuesErr
		}
		if indexErr := s.index.Close(); err == nil {
			err = indexErr
		}
	})
	return err
}

// runsLocalPruner reports whether this store drives its own retention, which requires that the
// collector is not driving it and that both KeepRecent and PruneIntervalSeconds are set.
func (s *littReceiptStore) runsLocalPruner() bool {
	return !s.ExternalPruning() && s.keepRecent > 0 && s.pruneInterval > 0
}

// startPruning starts the local retention pruner, which keeps the last keepRecent blocks. It does
// nothing unless runsLocalPruner reports true.
func (s *littReceiptStore) startPruning() {
	if !s.runsLocalPruner() {
		return
	}
	s.backgroundWg.Add(1)
	go func() {
		defer s.backgroundWg.Done()
		for {
			// Keep exactly keepRecent blocks, [latest-keepRecent+1, latest]; the
			// +1 matches the pebble backend (which retains keepRecent, not +1).
			head := s.LatestVersion()
			keep := abevm.EvmHeight(s.keepRecent) //nolint:gosec // Pruning runs only with a positive retention window.
			if head >= keep {
				pruneBefore := head - keep + 1
				if err := s.pruneBlocksBelow(pruneBefore); err != nil {
					logger.Error("failed to prune littdb receipt store",
						"before-block", pruneBefore, "err", err)
				}
			}
			// Jittered cadence, matching the other receipt pruners.
			sleep := time.Duration(float64(s.pruneInterval)*(1+rand.Float64())) * time.Second
			select {
			case <-s.stopBackground:
				return
			case <-time.After(sleep):
			}
		}
	}()
}

// pruneBlocksBelow deletes the tag entries in [earliest, cutoff) and advances the retention floor.
// Receipt bodies are released to litt's GC rather than deleted here (see gcFilter), and the read-time
// floor keeps them invisible in the meantime.
//
// It is shared by both retention drivers, startPruning and the collector's PruneHistory. A cutoff
// above this store's head is capped at the head rather than honored.
func (s *littReceiptStore) pruneBlocksBelow(cutoff abevm.EvmHeight) error {
	head := s.LatestVersion()
	if head == 0 {
		return nil // nothing ingested, so nothing to drop
	}
	cutoff = min(cutoff, head)
	floor := s.EarliestVersion()
	if floor >= cutoff {
		return nil
	}

	if err := deleteBlockMetadata(s.index, blockMetadataKey(floor), blockMetadataKey(cutoff)); err != nil {
		return err
	}
	if err := s.deleteIndexRange(littTagBlockKey(uint64(floor)), littTagBlockKey(uint64(cutoff))); err != nil {
		return err
	}
	if err := s.deleteIndexRange(blockStatsKey(uint64(floor)), blockStatsKey(uint64(cutoff))); err != nil {
		return err
	}
	err := s.index.Set(receiptEarliestVersionKey, encodeBlockNumber(uint64(cutoff)), dbtypes.WriteOptions{})
	if err != nil {
		return err
	}
	s.earliestVersion.Store(uint64(cutoff))
	return nil
}

// rangeDeleter is implemented by index DBs that can drop a whole key range with
// one range tombstone instead of per-key deletes (pebble implements it).
type rangeDeleter interface {
	DeleteRange(start, end []byte, opts dbtypes.WriteOptions) error
}

// deleteIndexRange removes every index key in [lower, upper) with one O(1) range
// tombstone — essential for the tag index, which writes thousands of keys per
// block, so per-key deletes would scan and delete millions of keys per prune
// pass. The index is always pebble (which supports range delete); the assertion
// guards against a future backend that does not.
func (s *littReceiptStore) deleteIndexRange(lower, upper []byte) error {
	rd, ok := s.index.(rangeDeleter)
	if !ok {
		return fmt.Errorf("receipt index %T does not support range delete", s.index)
	}
	return rd.DeleteRange(lower, upper, dbtypes.WriteOptions{})
}

// groupReceiptRecordsByBlock splits records by block number (dropping entries
// without a receipt) and returns the block numbers in ascending order.
func groupReceiptRecordsByBlock(receipts []receipttypes.ReceiptRecord) ([]abevm.EvmHeight, map[abevm.EvmHeight][]receipttypes.ReceiptRecord) {
	byBlock := make(map[abevm.EvmHeight][]receipttypes.ReceiptRecord)
	var blockNumbers []abevm.EvmHeight
	for _, record := range receipts {
		if record.Receipt == nil {
			continue
		}
		block := abevm.EvmHeight(record.Receipt.BlockNumber)
		if _, ok := byBlock[block]; !ok {
			blockNumbers = append(blockNumbers, block)
		}
		byBlock[block] = append(byBlock[block], record)
	}
	sort.Slice(blockNumbers, func(i, j int) bool { return blockNumbers[i] < blockNumbers[j] })
	return blockNumbers, byBlock
}

// sortRecordsByTxIndex orders a block's records by transaction index (tx hash
// as tiebreaker), the storage order the tag index relies on.
func sortRecordsByTxIndex(records []receipttypes.ReceiptRecord) {
	sort.Slice(records, func(i, j int) bool {
		l, r := records[i].Receipt, records[j].Receipt
		if l.TransactionIndex != r.TransactionIndex {
			return l.TransactionIndex < r.TransactionIndex
		}
		return records[i].TxHash.Cmp(records[j].TxHash) < 0
	})
}
