package evmrpc

import (
	"container/heap"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"math/big"
	"runtime/debug"
	"slices"
	"sort"
	"sync"
	"time"

	"github.com/ethereum/go-ethereum/common"
	ethtypes "github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/eth/filters"
	gethlog "github.com/ethereum/go-ethereum/log"
	ethrpc "github.com/ethereum/go-ethereum/rpc"
	"github.com/hashicorp/golang-lru/v2/expirable"
	evmrpcconfig "github.com/sei-protocol/sei-chain/evmrpc/config"
	"github.com/sei-protocol/sei-chain/evmrpc/ethbloom"
	"github.com/sei-protocol/sei-chain/sei-cosmos/client"
	sdk "github.com/sei-protocol/sei-chain/sei-cosmos/types"
	receiptdb "github.com/sei-protocol/sei-chain/sei-db/receipt_db"
	"github.com/sei-protocol/sei-chain/sei-db/receipt_db/logfilter"
	"github.com/sei-protocol/sei-chain/sei-tendermint/rpc/coretypes"
	"github.com/sei-protocol/sei-chain/x/evm/keeper"
	evmtypes "github.com/sei-protocol/sei-chain/x/evm/types"
	"github.com/sei-protocol/seilog"
	"golang.org/x/time/rate"
)

var logger = seilog.NewLogger("evmrpc")

func init() {
	handler := logger.Handler().WithAttrs([]slog.Attr{slog.String("logger", "evmrpc/geth")})
	gethlog.SetDefault(gethlog.NewLogger(handler))
}

const (
	// DB Concurrency Read Limit
	MaxDBReadConcurrency = 16

	// Default request limits (used as fallback values)
	DefaultMaxBlockRange        = 2000
	DefaultMaxLogLimit          = 10000
	DefaultMaxFilters           = 1000
	DefaultMaxBlockFilterHashes = 1000

	RPSLimitThreshold = 100 // block range queries below this threshold bypass rate limiting

	// rangeQueryWindowBlocks bounds how many blocks tryFilterLogsRange asks the
	// litt store to materialize per call, so raw candidates are discarded
	// between windows instead of accumulating over the whole query range.
	rangeQueryWindowBlocks = 8
)

// BlockCacheEntry for sotring block, bloom, and receipts cache
type BlockCacheEntry struct {
	sync.RWMutex
	Block    *coretypes.ResultBlock
	Bloom    ethtypes.Bloom
	Receipts map[common.Hash]*evmtypes.Receipt
}

type BlockCache = *expirable.LRU[int64, *BlockCacheEntry]

// Factory function for creating block cache with 5-minute TTL
func NewBlockCache(maxSize int) BlockCache {
	return expirable.NewLRU[int64, *BlockCacheEntry](maxSize, nil, 5*time.Minute)
}

// Helper functions for cache access (fine-grained locking)
func getCachedReceipt(globalBlockCache BlockCache, blockHeight int64, txHash common.Hash) (*evmtypes.Receipt, bool) {
	if entry, found := globalBlockCache.Get(blockHeight); found {
		entry.RLock()
		defer entry.RUnlock()
		if receipt, hasReceipt := entry.Receipts[txHash]; hasReceipt {
			return receipt, true
		}
	}
	return nil, false
}

func getOrSetCachedReceipt(cacheCreationMutex *sync.Mutex, globalBlockCache BlockCache, ctx sdk.Context, k *keeper.Keeper, block *coretypes.ResultBlock, txHash common.Hash) (*evmtypes.Receipt, bool) {
	receipt, err := getOrSetCachedReceiptErr(cacheCreationMutex, globalBlockCache, ctx, k, block, txHash)
	return receipt, err == nil
}

// getOrSetCachedReceiptErr is like getOrSetCachedReceipt but surfaces the underlying
// keeper error on a cache miss. Callers that need to distinguish "no receipt for this tx"
// from a real store-level failure (e.g. eth_getBlockReceipts, log filtering) should use
// this variant; the boolean-only form is fine when any miss is treated as "skip".
func getOrSetCachedReceiptErr(cacheCreationMutex *sync.Mutex, globalBlockCache BlockCache, ctx sdk.Context, k *keeper.Keeper, block *coretypes.ResultBlock, txHash common.Hash) (*evmtypes.Receipt, error) {
	if goCtx := ctx.Context(); goCtx != nil {
		if err := goCtx.Err(); err != nil {
			return nil, err
		}
	}
	blockHeight := block.Block.Height
	if receipt, found := getCachedReceipt(globalBlockCache, blockHeight, txHash); found {
		if goCtx := ctx.Context(); goCtx != nil {
			if err := goCtx.Err(); err != nil {
				return nil, err
			}
		}
		return receipt, nil
	}
	receipt, err := k.GetReceipt(ctx, txHash)
	if err != nil {
		return nil, err
	}
	if goCtx := ctx.Context(); goCtx != nil {
		if err := goCtx.Err(); err != nil {
			return nil, err
		}
	}
	setCachedReceipt(cacheCreationMutex, globalBlockCache, blockHeight, block, txHash, receipt)
	return receipt, nil
}

// LoadOrStore ensures atomic cache entry creation (like sync.Map.LoadOrStore)
func loadOrStoreCacheEntry(cacheCreationMutex *sync.Mutex, globalBlockCache BlockCache, blockHeight int64, block *coretypes.ResultBlock) *BlockCacheEntry {
	// Fast path: try to get existing entry
	if entry, found := globalBlockCache.Get(blockHeight); found {
		// If we have a block and the entry's block is nil, fill it
		if block != nil {
			fillMissingFields(entry, block, ethtypes.Bloom{})
		}
		return entry
	}

	// Slow path: create new entry with mutex protection
	cacheCreationMutex.Lock()
	defer cacheCreationMutex.Unlock()

	// Double-check after acquiring lock
	if entry, found := globalBlockCache.Get(blockHeight); found {
		// If we have a block and the entry's block is nil, fill it
		if block != nil {
			fillMissingFields(entry, block, ethtypes.Bloom{})
		}
		return entry
	}

	// Create and store new entry
	entry := &BlockCacheEntry{
		Block:    block,
		Receipts: make(map[common.Hash]*evmtypes.Receipt),
	}
	globalBlockCache.Add(blockHeight, entry)
	return entry
}

// fillMissingFields safely fills missing Block and Bloom fields
func fillMissingFields(entry *BlockCacheEntry, block *coretypes.ResultBlock, bloom ethtypes.Bloom) {
	entry.Lock()
	defer entry.Unlock()

	// Fill Block if missing
	if entry.Block == nil && block != nil {
		entry.Block = block
	}

	// Fill Bloom if missing and provided
	if entry.Bloom == (ethtypes.Bloom{}) && bloom != (ethtypes.Bloom{}) {
		entry.Bloom = bloom
	}
}

func setCachedReceipt(cacheCreationMutex *sync.Mutex, globalBlockCache BlockCache, blockHeight int64, block *coretypes.ResultBlock, txHash common.Hash, receipt *evmtypes.Receipt) {
	// Use LoadOrStore to get the entry atomically
	entry := loadOrStoreCacheEntry(cacheCreationMutex, globalBlockCache, blockHeight, block)

	// Now safely update the entry with fine-grained locking
	entry.Lock()
	entry.Receipts[txHash] = receipt
	entry.Unlock()
}

// logCollector interface for different collection strategies
type logCollector interface {
	Append(*ethtypes.Log) error
}

// pooledCollector for reused slice
type pooledCollector struct {
	logs   *[]*ethtypes.Log
	budget *logfilter.LogBudget
}

func (c *pooledCollector) Append(log *ethtypes.Log) error {
	if c.budget != nil {
		if err := c.budget.Reserve(log); err != nil {
			return err
		}
	}
	*c.logs = append(*c.logs, log)
	return nil
}

type FilterType byte

const (
	UnknownSubscription FilterType = iota
	LogsSubscription
	BlocksSubscription
)

type filter struct {
	typ        FilterType
	fc         filters.FilterCriteria
	cancelFunc context.CancelFunc
	lastAccess time.Time

	// BlocksSubscription
	// blockCursor is the cursor blockHashesFrom takes: the first block height the filter's next
	// poll returns, when no blockHeaderNotifier feeds blockHashes.
	blockCursor int64
	blockHashes []common.Hash

	// LogsSubscription
	// logCursor is the cursor pollLogs takes: the first block height the filter's next poll scans.
	logCursor int64
}

// Log slice pool to reduce allocations in batch processing
type LogSlicePool struct {
	pool sync.Pool
}

func NewLogSlicePool() *LogSlicePool {
	return &LogSlicePool{
		pool: sync.Pool{
			New: func() interface{} {
				slice := make([]*ethtypes.Log, 0, 100) // Pre-allocate capacity of 100
				return &slice
			},
		},
	}
}

func (p *LogSlicePool) Get() []*ethtypes.Log {
	slicePtr := p.pool.Get().(*[]*ethtypes.Log)
	*slicePtr = (*slicePtr)[:0] // Reset length but keep capacity
	return *slicePtr
}

func (p *LogSlicePool) Put(slice []*ethtypes.Log) {
	if cap(slice) < 1000 { // Avoid storing overly large slices
		p.pool.Put(&slice)
	}
}

// kWayMergeItem is used in the heap for the k-way merge.
type kWayMergeItem struct {
	log      *ethtypes.Log
	batchIdx int // Which batch this log came from
	itemIdx  int // The index within that batch
}

// logMergeHeap is a min-heap of kWayMergeItem
type logMergeHeap []*kWayMergeItem

func (h logMergeHeap) Len() int { return len(h) }
func (h logMergeHeap) Less(i, j int) bool {
	if h[i].log.BlockNumber != h[j].log.BlockNumber {
		return h[i].log.BlockNumber < h[j].log.BlockNumber
	}
	return h[i].log.Index < h[j].log.Index
}
func (h logMergeHeap) Swap(i, j int)       { h[i], h[j] = h[j], h[i] }
func (h *logMergeHeap) Push(x interface{}) { *h = append(*h, x.(*kWayMergeItem)) }
func (h *logMergeHeap) Pop() interface{} {
	old := *h
	n := len(old)
	x := old[n-1]
	*h = old[0 : n-1]
	return x
}

type FilterAPI struct {
	tmClient            client.LocalClient
	filtersMu           sync.RWMutex
	filters             map[ethrpc.ID]filter
	filterConfig        *FilterConfig
	logFetcher          *LogFetcher
	connectionType      ConnectionType
	namespace           string
	shutdownCtx         context.Context
	shutdownCancel      context.CancelFunc
	globalRPSLimiter    *rate.Limiter
	poolMetrics         *WorkerPoolMetrics // load admission sheds against
	blockHeaderNotifier *BlockHeaderNotifier
}

type FilterConfig struct {
	timeout              time.Duration
	maxLog               int64
	maxLogBytes          int64
	maxBlock             int64
	maxFilters           uint64
	maxBlockFilterHashes uint64
	largeQueryRPS        int
}

type EventItemDataWrapper struct {
	Type  string          `json:"type"`
	Value json.RawMessage `json:"value"`
}

func NewFilterAPI(
	tmClient client.LocalClient,
	k *keeper.Keeper,
	ctxProvider func(int64) sdk.Context,
	txConfigProvider func(int64) client.TxConfig,
	filterConfig *FilterConfig,
	connectionType ConnectionType,
	namespace string,
	dbReadSemaphore chan struct{},
	globalBlockCache BlockCache,
	cacheCreationMutex *sync.Mutex,
	globalLogSlicePool *LogSlicePool,
	watermarks *WatermarkManager,
	blockHeaderNotifier *BlockHeaderNotifier,
) *FilterAPI {
	if filterConfig.maxBlock <= 0 {
		filterConfig.maxBlock = DefaultMaxBlockRange
	}
	if filterConfig.maxLog <= 0 {
		filterConfig.maxLog = DefaultMaxLogLimit
	}
	if filterConfig.maxLogBytes <= 0 {
		filterConfig.maxLogBytes = logfilter.DefaultMaxLogBytes
	}
	if filterConfig.maxFilters == 0 {
		filterConfig.maxFilters = DefaultMaxFilters
	}
	if filterConfig.maxBlockFilterHashes == 0 {
		filterConfig.maxBlockFilterHashes = DefaultMaxBlockFilterHashes
	}

	shutdownCtx, shutdownCancel := context.WithCancel(context.Background())
	logFetcher := &LogFetcher{
		tmClient:                 tmClient,
		k:                        k,
		ctxProvider:              ctxProvider,
		txConfigProvider:         txConfigProvider,
		filterConfig:             filterConfig,
		includeSyntheticReceipts: shouldIncludeSynthetic(namespace),
		dbReadSemaphore:          dbReadSemaphore,
		globalBlockCache:         globalBlockCache,
		cacheCreationMutex:       cacheCreationMutex,
		globalLogSlicePool:       globalLogSlicePool,
		watermarks:               watermarks,
	}
	filters := make(map[ethrpc.ID]filter)
	api := &FilterAPI{
		namespace:           namespace,
		tmClient:            tmClient,
		filtersMu:           sync.RWMutex{},
		filters:             filters,
		filterConfig:        filterConfig,
		logFetcher:          logFetcher,
		connectionType:      connectionType,
		shutdownCtx:         shutdownCtx,
		shutdownCancel:      shutdownCancel,
		globalRPSLimiter:    newLargeQueryLimiter(filterConfig.largeQueryRPS),
		poolMetrics:         GetGlobalMetrics(),
		blockHeaderNotifier: blockHeaderNotifier,
	}
	if blockHeaderNotifier != nil {
		blockHeaderNotifier.subscribe(api.appendBlockHash)
	}

	go api.cleanupLoop(filterConfig.timeout)
	return api
}

// appendBlockHash records the committed Autobahn block hash on each live
// BlocksSubscription and invalidates filters whose backlog is full.
func (a *FilterAPI) appendBlockHash(evt blockHeaderEvent) {
	hash := common.BytesToHash(evt.hash)
	a.filtersMu.Lock()
	defer a.filtersMu.Unlock()
	for id, f := range a.filters {
		if f.typ != BlocksSubscription {
			continue
		}
		if uint64(len(f.blockHashes)) >= a.filterConfig.maxBlockFilterHashes {
			delete(a.filters, id)
			if f.cancelFunc != nil {
				f.cancelFunc()
			}
			continue
		}
		f.blockHashes = append(f.blockHashes, hash)
		a.filters[id] = f
	}
}

// addFilter installs a polling filter when capacity is available.
func (a *FilterAPI) addFilter(f filter) (ethrpc.ID, error) {
	a.filtersMu.Lock()
	defer a.filtersMu.Unlock()

	if uint64(len(a.filters)) >= a.filterConfig.maxFilters {
		return "", fmt.Errorf("too many filters: maximum allowed is %d", a.filterConfig.maxFilters)
	}
	id := ethrpc.NewID()
	a.filters[id] = f
	return id, nil
}

// takeBlockHashes returns and clears hashes accumulated for a
// BlocksSubscription since the last poll.
func (a *FilterAPI) takeBlockHashes(filterID ethrpc.ID) ([]common.Hash, error) {
	a.filtersMu.Lock()
	defer a.filtersMu.Unlock()
	f, exists := a.filters[filterID]
	if !exists {
		return nil, errors.New("filter does not exist")
	}
	hashes := f.blockHashes
	f.blockHashes = nil
	a.filters[filterID] = f
	if hashes == nil {
		hashes = []common.Hash{}
	}
	return hashes, nil
}

func (a *FilterAPI) cleanupLoop(timeout time.Duration) {
	ticker := time.NewTicker(timeout / 2) // Check more frequently than timeout
	defer func() {
		ticker.Stop()
		recoverAndLog()
	}()

	for {
		select {
		case <-a.shutdownCtx.Done():
			return
		case <-ticker.C:
			// Clean up expired filters
			a.cleanupExpiredFilters(timeout)
		}
	}
}

func (a *FilterAPI) cleanupExpiredFilters(timeout time.Duration) {
	now := time.Now()
	toRemove := make([]ethrpc.ID, 0)

	// First pass: identify expired filters (read lock)
	a.filtersMu.RLock()
	for id, filter := range a.filters {
		if now.Sub(filter.lastAccess) > timeout {
			toRemove = append(toRemove, id)
		}
	}
	a.filtersMu.RUnlock()

	// Second pass: remove expired filters (write lock)
	if len(toRemove) > 0 {
		a.filtersMu.Lock()
		for _, id := range toRemove {
			if filter, exists := a.filters[id]; exists {
				delete(a.filters, id)
				if filter.cancelFunc != nil {
					filter.cancelFunc()
				}
			}
		}
		a.filtersMu.Unlock()
	}
}

func (a *FilterAPI) removeFilter(filterID ethrpc.ID) bool {
	a.filtersMu.Lock()
	defer a.filtersMu.Unlock()

	filter, exists := a.filters[filterID]
	if !exists {
		return false
	}
	delete(a.filters, filterID)
	if filter.cancelFunc != nil {
		filter.cancelFunc()
	}
	return true
}

func (a *FilterAPI) updateFilterAccess(filterID ethrpc.ID) {
	a.filtersMu.Lock()
	defer a.filtersMu.Unlock()

	if filter, exists := a.filters[filterID]; exists {
		filter.lastAccess = time.Now()
		a.filters[filterID] = filter
	}
}

// advanceFilterCursor moves a polling filter's cursor forward to cursor, and never back. Callers
// apply it to the cursor a poll returns before they check the poll's error: a poll that fails on
// blocks it cannot serve returns a cursor past them. Concurrent polls of one filter read the same
// cursor and may return the same blocks; keeping the furthest cursor stops a slower poll from
// delivering them yet again.
func (a *FilterAPI) advanceFilterCursor(filterID ethrpc.ID, cursor int64) {
	a.filtersMu.Lock()
	defer a.filtersMu.Unlock()

	f, exists := a.filters[filterID]
	if !exists {
		return
	}
	switch f.typ {
	case BlocksSubscription:
		f.blockCursor = max(f.blockCursor, cursor)
	case LogsSubscription:
		f.logCursor = max(f.logCursor, cursor)
	}
	a.filters[filterID] = f
}

const NewFilterMethod = "newFilter"

func (a *FilterAPI) NewFilter(
	ctx context.Context,
	crit filters.FilterCriteria,
) (id ethrpc.ID, err error) {
	startTime := time.Now()
	defer func() {
		recordMetricsWithError(ctx, fmt.Sprintf("%s_newFilter", a.namespace), a.connectionType, startTime, err, recover())
	}()

	cursor, err := a.logFetcher.pollStart(ctx, crit)
	if err != nil {
		return "", err
	}

	_, cancel := context.WithCancel(a.shutdownCtx)

	curFilterID, err := a.addFilter(filter{
		typ:        LogsSubscription,
		fc:         crit,
		cancelFunc: cancel,
		lastAccess: time.Now(),
		logCursor:  cursor,
	})
	if err != nil {
		cancel()
		return "", err
	}
	return curFilterID, nil
}

func (a *FilterAPI) NewBlockFilter(
	ctx context.Context,
) (id ethrpc.ID, err error) {
	startTime := time.Now()
	defer func() {
		recordMetricsWithError(ctx, fmt.Sprintf("%s_newBlockFilter", a.namespace), a.connectionType, startTime, err, recover())
	}()

	var start int64
	if a.blockHeaderNotifier == nil {
		earliest, _, head, err := a.logFetcher.watermarks.Watermarks(ctx)
		if err != nil {
			return "", err
		}
		// On a state-synced node the block store can begin above the safe latest height.
		start = max(head+1, earliest)
	}

	_, cancel := context.WithCancel(a.shutdownCtx)

	curFilterID, err := a.addFilter(filter{
		typ:         BlocksSubscription,
		cancelFunc:  cancel,
		lastAccess:  time.Now(),
		blockCursor: start,
	})
	if err != nil {
		cancel()
		return "", err
	}
	return curFilterID, nil
}

func (a *FilterAPI) NewPendingTransactionFilter(
	ctx context.Context,
	_ *bool,
) (id ethrpc.ID, err error) {
	startTime := time.Now()
	defer func() {
		recordMetricsWithError(ctx, fmt.Sprintf("%s_newPendingTransactionFilter", a.namespace), a.connectionType, startTime, err, recover())
	}()
	return "", &ErrEVMNotSupported{Msg: "eth_newPendingTransactionFilter is not supported on Sei EVM RPC"}
}

const GetFilterChangesMethod = "getFilterChanges"

func (a *FilterAPI) GetFilterChanges(
	ctx context.Context,
	filterID ethrpc.ID,
) (res interface{}, err error) {
	startTime := time.Now()
	defer func() {
		recordMetricsWithError(ctx, fmt.Sprintf("%s_getFilterChanges", a.namespace), a.connectionType, startTime, err, recover())
	}()

	// Read filter with read lock
	a.filtersMu.RLock()
	filter, ok := a.filters[filterID]
	a.filtersMu.RUnlock()

	if !ok {
		return nil, errors.New("filter does not exist")
	}

	// Update access time
	a.updateFilterAccess(filterID)

	result := []*ethtypes.Log{}
	switch filter.typ {
	case BlocksSubscription:
		if a.blockHeaderNotifier != nil {
			return a.takeBlockHashes(filterID)
		}
		hashes, cursor, err := a.blockHashesFrom(ctx, filter.blockCursor)
		a.advanceFilterCursor(filterID, cursor)
		if err != nil {
			return nil, err
		}
		return hashes, nil
	case LogsSubscription:
		logs, cursor, err := a.logFetcher.pollLogs(ctx, filter.fc, filter.logCursor, a.admitPoll)
		a.advanceFilterCursor(filterID, cursor)
		if err != nil {
			return nil, err
		}
		if logs == nil {
			logs = result
		}
		return logs, nil
	default:
		return nil, errors.New("unknown filter type")
	}
}

const GetFilterLogsMethod = "getFilterLogs"

func (a *FilterAPI) GetFilterLogs(
	ctx context.Context,
	filterID ethrpc.ID,
) (res []*ethtypes.Log, err error) {
	startTime := time.Now()
	defer func() {
		recordMetricsWithError(ctx, fmt.Sprintf("%s_getFilterLogs", a.namespace), a.connectionType, startTime, err, recover())
	}()

	// Read filter with read lock
	a.filtersMu.RLock()
	filter, ok := a.filters[filterID]
	a.filtersMu.RUnlock()

	if !ok || filter.typ != LogsSubscription {
		return nil, errors.New("filter does not exist")
	}

	// Update access time
	a.updateFilterAccess(filterID)

	// Each call re-reads the filter's whole range, so it is admitted like an eth_getLogs query.
	begin, end, err := a.logFetcher.queryBounds(ctx, filter.fc)
	if err != nil {
		return nil, err
	}
	if err := a.admitLogQuery(end - begin + 1); err != nil {
		return nil, err
	}

	// Read-only history query: the eth_getFilterChanges cursor is left untouched.
	logs, _, err := a.logFetcher.logsInRange(ctx, filter.fc, begin, end)
	if err != nil {
		return nil, err
	}
	if logs == nil {
		logs = []*ethtypes.Log{}
	}
	return logs, nil
}

func (a *FilterAPI) GetLogs(ctx context.Context, crit filters.FilterCriteria) (res []*ethtypes.Log, err error) {
	startTime := time.Now()
	defer func() {
		recordMetricsWithError(ctx, fmt.Sprintf("%s_getLogs", a.namespace), a.connectionType, startTime, err, recover())
	}()

	begin, end, err := a.logFetcher.queryBounds(ctx, crit)
	if err != nil {
		return nil, err
	}

	blockRange := end - begin + 1

	// Record metrics for eth_getLogs
	defer func() {
		GetGlobalMetrics().RecordGetLogsRequest(blockRange, time.Since(startTime), startTime, err)
	}()

	if err := a.admitLogQuery(blockRange); err != nil {
		return nil, err
	}

	logs, _, err := a.logFetcher.logsInRange(ctx, crit, begin, end)
	if err != nil {
		return nil, err
	}

	// Ensure we never return nil, always return an array (even if empty)
	if logs == nil {
		logs = []*ethtypes.Log{}
	}

	return logs, nil
}

// admitLogQuery reports whether a client log query over blockRange blocks may run now.
func (a *FilterAPI) admitLogQuery(blockRange int64) error {
	return checkLogQueryAdmission(blockRange, a.filterConfig.maxBlock, a.globalRPSLimiter, a.poolMetrics)
}

// admitPoll returns how many of the blockRange blocks a log filter's poll may scan now.
func (a *FilterAPI) admitPoll(blockRange int64) (allowed int64, err error) {
	return checkPollAdmission(blockRange, a.filterConfig.maxBlock, a.globalRPSLimiter, a.poolMetrics)
}

// checkLogQueryAdmission reports whether a log query over blockRange blocks may run, against the
// range cap, the large-query rate limiter, and the worker-queue and DB-semaphore load in m.
func checkLogQueryAdmission(blockRange, maxBlock int64, limiter *rate.Limiter, m *WorkerPoolMetrics) error {
	// First, so an over-range query cannot spend a token the valid queries need.
	if err := checkBlockRange(blockRange, maxBlock); err != nil {
		return err
	}
	// Before the limiter, so a query refused under load does not spend a token.
	if err := checkLoad(m); err != nil {
		return err
	}
	if blockRange > RPSLimitThreshold && !limiter.Allow() {
		return &errLogQueryRefused{msg: "log query rate limit exceeded for large queries, please try again later"}
	}
	return nil
}

// checkPollAdmission returns how many of blockRange blocks a filter poll may scan: all of them
// with a large-query token, RPSLimitThreshold without one. It refuses the poll only under load, as
// checkLogQueryAdmission does.
func checkPollAdmission(blockRange, maxBlock int64, limiter *rate.Limiter, m *WorkerPoolMetrics) (allowed int64, err error) {
	// A safeguard only: pollWindow already caps a poll at maxBlock.
	if err := checkBlockRange(blockRange, maxBlock); err != nil {
		return 0, err
	}
	if err := checkLoad(m); err != nil {
		return 0, err
	}
	if blockRange > RPSLimitThreshold && !limiter.Allow() {
		// Cut rather than refused, so a filter that has fallen behind keeps moving instead of
		// waiting on tokens.
		blockRange = RPSLimitThreshold
	}
	return blockRange, nil
}

// newLargeQueryLimiter returns the limiter admitting log queries over RPSLimitThreshold blocks at
// rps per second with a burst of rps. A non-positive rps admits every query.
func newLargeQueryLimiter(rps int) *rate.Limiter {
	if rps <= 0 {
		return rate.NewLimiter(rate.Inf, 0)
	}
	return rate.NewLimiter(rate.Limit(rps), rps)
}

// checkLoad refuses any log query while the worker queue or the DB read semaphore in m is 80% used.
// It reads m without reserving capacity, so concurrent queries arriving together can all pass it;
// the worker queue's capacity is the hard bound.
func checkLoad(m *WorkerPoolMetrics) error {
	pending := m.TasksSubmitted.Load() - m.TasksCompleted.Load()
	maxPending := int64(float64(m.QueueCapacity.Load()) * 0.8) // 80% threshold
	if pending > maxPending {
		return &errLogQueryRefused{msg: "server too busy, rejecting new request, please try again later"}
	}

	semInUse := m.DBSemaphoreAcquired.Load()
	semCapacity := m.DBSemaphoreCapacity.Load()
	if semCapacity > 0 && float64(semInUse)/float64(semCapacity) >= 0.8 {
		return &errLogQueryRefused{msg: "server I/O saturated, rejecting new request, please try again later"}
	}
	return nil
}

// errCodeLogQueryRefused is the JSON-RPC error code (-32005, limit exceeded) for a valid log query
// the node declines to run now; it may succeed when retried.
const errCodeLogQueryRefused = -32005

// errLogQueryRefused is a log query shed by admission; the JSON-RPC layer maps it to
// errCodeLogQueryRefused.
type errLogQueryRefused struct {
	msg string
}

func (e *errLogQueryRefused) Error() string {
	return e.msg
}

func (e *errLogQueryRefused) ErrorCode() int {
	return errCodeLogQueryRefused
}

// checkBlockRange rejects a query over more than maxBlock blocks.
func checkBlockRange(blockRange, maxBlock int64) error {
	if blockRange > maxBlock {
		return fmt.Errorf("block range too large (%d), maximum allowed is %d blocks", blockRange, maxBlock)
	}
	return nil
}

// blockHashesFrom returns the hashes of the blocks from cursor on, oldest first, and the cursor the
// next poll starts from, also when it returns an error. A poll covers at most maxBlockFilterHashes
// heights up to the safe latest height, which must not exceed the block store's height. A cursor
// below the earliest available block, found before or during the poll, fails it with an error
// naming the pruned blocks, and the returned cursor is that block. It reads the CometBFT block
// store, so it serves only nodes without a blockHeaderNotifier.
func (a *FilterAPI) blockHashesFrom(ctx context.Context, cursor int64) ([]common.Hash, int64, error) {
	earliest, _, head, err := a.logFetcher.watermarks.Watermarks(ctx)
	if err != nil {
		return nil, cursor, err
	}
	if cursor < earliest {
		return nil, earliest, prunedBlocksError(cursor, earliest)
	}
	// #nosec G115 -- min with math.MaxInt32 fits the cap in an int64 with room for cursor+span-1 below
	span := int64(min(a.filterConfig.maxBlockFilterHashes, math.MaxInt32))
	to := min(head, cursor+span-1)
	if to < cursor {
		return []common.Hash{}, cursor, nil
	}
	hashes, err := a.blockHashesDescending(ctx, cursor, to)
	if errors.Is(err, coretypes.ErrInvalidRequest) {
		return a.prunedDuringPoll(ctx, cursor, err)
	}
	if err != nil {
		return nil, cursor, err
	}
	slices.Reverse(hashes)
	return hashes, to + 1, nil
}

// prunedDuringPoll returns the result of a poll from cursor whose block store read failed with
// err. When pruning passed the cursor during the poll, it fails with an error naming the pruned
// blocks and returns the earliest available block as the next cursor, as a poll that found them
// pruned beforehand does; otherwise it returns err and leaves the cursor where it was.
func (a *FilterAPI) prunedDuringPoll(ctx context.Context, cursor int64, err error) ([]common.Hash, int64, error) {
	earliest, _, _, wmErr := a.logFetcher.watermarks.Watermarks(ctx)
	if wmErr != nil || cursor >= earliest {
		return nil, cursor, err
	}
	return nil, earliest, prunedBlocksError(cursor, earliest)
}

// prunedBlocksError reports that the blocks from cursor up to earliest were pruned before a block
// filter read them.
func prunedBlocksError(cursor, earliest int64) error {
	return fmt.Errorf("blocks %d to %d were pruned before the filter read them", cursor, earliest-1)
}

// blockHashesDescending returns the hashes of the blocks the block store holds from height from to
// height to, newest first. It pages through BlockchainInfo by the heights each page returns.
func (a *FilterAPI) blockHashesDescending(ctx context.Context, from, to int64) ([]common.Hash, error) {
	hashes := make([]common.Hash, 0, min(to-from+1, DefaultMaxBlockFilterHashes))
	for hi := to; hi >= from; {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		res, err := a.tmClient.BlockchainInfo(ctx, from, hi)
		if err != nil {
			return nil, fmt.Errorf("fetching block headers %d to %d: %w", from, hi, err)
		}
		if len(res.BlockMetas) == 0 {
			// The CometBFT block store has no holes between its base and height, so this guards
			// another provider: the page below hi holds no block, and its size is the provider's
			// to choose, so only hi is known to be missing.
			hi--
			continue
		}
		for _, meta := range res.BlockMetas {
			hashes = append(hashes, common.BytesToHash(meta.BlockID.Hash))
		}
		lowest := res.BlockMetas[len(res.BlockMetas)-1].Header.Height
		if lowest > hi || lowest < from {
			return nil, fmt.Errorf("block headers %d to %d returned block %d", from, hi, lowest)
		}
		hi = lowest - 1
	}
	return hashes, nil
}

func (a *FilterAPI) UninstallFilter(
	ctx context.Context,
	filterID ethrpc.ID,
) (res bool) {
	startTime := time.Now()
	defer func() {
		recordMetrics(ctx, fmt.Sprintf("%s_uninstallFilter", a.namespace), a.connectionType, startTime)
	}()
	return a.removeFilter(filterID)
}

// shutdown method for graceful shutdown
func (a *FilterAPI) shutdown() {
	a.shutdownCancel()

	// Cancel all remaining filters
	a.filtersMu.Lock()
	for _, filter := range a.filters {
		if filter.cancelFunc != nil {
			filter.cancelFunc()
		}
	}
	a.filters = make(map[ethrpc.ID]filter)
	a.filtersMu.Unlock()
}

type LogFetcher struct {
	tmClient                 client.LocalClient
	k                        *keeper.Keeper
	txConfigProvider         func(int64) client.TxConfig
	ctxProvider              func(int64) sdk.Context
	filterConfig             *FilterConfig
	includeSyntheticReceipts bool
	dbReadSemaphore          chan struct{}
	globalBlockCache         BlockCache
	cacheCreationMutex       *sync.Mutex
	globalLogSlicePool       *LogSlicePool
	watermarks               *WatermarkManager
}

// ComputeBlockBounds returns the block range crit requests, with tags such as latest
// resolved to the height latest and "earliest" or 0x0 to earliest. It returns an error
// rather than a truncated range when the range is inverted or reaches outside [earliest, latest].
func ComputeBlockBounds(latest, earliest int64, crit filters.FilterCriteria) (int64, int64, error) {
	begin := latest
	end := latest

	if crit.FromBlock != nil {
		begin = getHeightFromBigIntBlockNumber(latest, earliest, crit.FromBlock)
	}
	if crit.ToBlock != nil {
		end = getHeightFromBigIntBlockNumber(latest, earliest, crit.ToBlock)
		if crit.FromBlock == nil && begin > end {
			begin = end
		}
	}

	if begin > end {
		return 0, 0, fmt.Errorf("requested fromBlock %d is greater than toBlock %d", begin, end)
	}
	if begin < earliest {
		return 0, 0, fmt.Errorf("requested fromBlock %d is before earliest available block %d", begin, earliest)
	}
	if end > latest {
		return 0, 0, fmt.Errorf("requested toBlock %d is after latest available block %d", end, latest)
	}
	if begin > latest {
		return 0, 0, fmt.Errorf("requested fromBlock %d is after latest available block %d", begin, latest)
	}
	if end < earliest {
		return 0, 0, fmt.Errorf("requested toBlock %d is before earliest available block %d", end, earliest)
	}

	return begin, end, nil
}

func (f *LogFetcher) newLogBudget(limit int64) *logfilter.LogBudget {
	maxLogBytes := f.filterConfig.maxLogBytes
	if maxLogBytes <= 0 {
		maxLogBytes = logfilter.DefaultMaxLogBytes
	}
	// 0 leaves the scan ceiling off: only the EVM-only RPC enforces one.
	return logfilter.NewLogBudget(limit, maxLogBytes, 0)
}

// storeCandidateBudget caps estimated heap bytes while the litt store
// materializes tag-index matches. Count is not capped here because raw store
// matches can include logs dropped during eth normalization (synthetic /
// non-EVM-visible receipts); the authoritative count+byte cap runs there.
func (f *LogFetcher) storeCandidateBudget() *logfilter.LogBudget {
	maxLogBytes := f.filterConfig.maxLogBytes
	if maxLogBytes <= 0 {
		maxLogBytes = logfilter.DefaultMaxLogBytes
	}
	return logfilter.NewLogBudgetBytesOnly(maxLogBytes)
}

// withBounds returns crit fixed to the numeric range [begin, end]. A blockHash crit is returned
// unchanged.
func withBounds(crit filters.FilterCriteria, begin, end int64) filters.FilterCriteria {
	if crit.BlockHash != nil {
		return crit
	}
	crit.FromBlock = big.NewInt(begin)
	crit.ToBlock = big.NewInt(end)
	return crit
}

// queryBounds resolves crit's block range against the current head and earliest available block
// (see ComputeBlockBounds).
func (f *LogFetcher) queryBounds(ctx context.Context, crit filters.FilterCriteria) (begin, end int64, err error) {
	blockEarliest, _, latest, err := f.watermarks.Watermarks(ctx)
	if err != nil {
		return 0, 0, err
	}
	return ComputeBlockBounds(latest, f.watermarks.receiptEarliest(blockEarliest), crit)
}

func (f *LogFetcher) GetLogsByFilters(ctx context.Context, crit filters.FilterCriteria) (res []*ethtypes.Log, end int64, err error) {
	// Before the bounds, so a node without a receipt store says so rather than failing on heights.
	if err := requireReceiptStore(f.k); err != nil {
		return nil, 0, err
	}
	begin, end, err := f.queryBounds(ctx, crit)
	if err != nil {
		return nil, 0, err
	}
	return f.logsInRange(ctx, crit, begin, end)
}

// logsInRange returns the logs crit matches in [begin, end], a range the caller resolved with
// queryBounds, and the last block read.
func (f *LogFetcher) logsInRange(ctx context.Context, crit filters.FilterCriteria, begin, end int64) (res []*ethtypes.Log, last int64, err error) {
	if err := requireReceiptStore(f.k); err != nil {
		return nil, 0, err
	}
	// Fixed to the resolved range, so the block-by-block fallback reads it even if the head moves.
	crit = withBounds(crit, begin, end)
	if err := checkBlockRange(end-begin+1, f.filterConfig.maxBlock); err != nil {
		return nil, 0, err
	}

	// maxLog caps the number of matching logs a single query may return, for
	// both bounded and open-ended queries. Exceeding it is an error (not
	// silent truncation), so peak memory stays bounded to the cap. NewFilterAPI
	// coerces a non-positive value to DefaultMaxLogLimit, so limit is always > 0
	// here; downstream helpers still treat limit <= 0 as uncapped.
	limit := f.filterConfig.maxLog

	// blockHash queries must use the hash-aware block fetch path below.
	// Range-query receipt stores only constrain by numeric block range and
	// do not enforce crit.BlockHash.
	if crit.BlockHash == nil {
		// Try efficient range query first
		// #nosec G115 -- begin and end are validated to be positive block heights above
		if logs, rangeErr := f.tryFilterLogsRange(ctx, uint64(begin), uint64(end), crit, limit); rangeErr == nil {
			return logs, end, nil
		} else if !errors.Is(rangeErr, receiptdb.ErrRangeQueryNotSupported) {
			// A real error (including logfilter.ErrTooManyLogs) short-circuits;
			// only "unsupported" falls through to the block-by-block path.
			return nil, 0, rangeErr
		}
	}
	// Fall back to block-by-block querying for backends that don't support range queries

	bloomIndexes := EncodeFilters(crit.Addresses, crit.Topics)
	blocks, end, err := f.fetchBlocksByCrit(ctx, crit, bloomIndexes)
	if err != nil {
		return nil, 0, err
	}

	runner := GetGlobalWorkerPool()
	var resultsMutex sync.Mutex
	sortedBatches := make([][]*ethtypes.Log, 0)
	var wg sync.WaitGroup
	var processError error
	var processErrorOnce sync.Once
	var submitError error
	budget := f.newLogBudget(limit)

	processBatch := func(batch []*coretypes.ResultBlock) {
		defer wg.Done()
		// Each worker gets a clean slice from the pool
		localLogs := f.globalLogSlicePool.Get()

		for _, block := range batch {
			if budget.Tripped() {
				break
			}
			if err := f.GetLogsForBlockPooled(ctx, block, crit, &localLogs, budget); err != nil {
				if ctxErr := ctx.Err(); ctxErr != nil {
					processErrorOnce.Do(func() { processError = ctxErr })
				}
				break
			}
		}

		// Sort the local batch
		sort.Slice(localLogs, func(i, j int) bool {
			if localLogs[i].BlockNumber != localLogs[j].BlockNumber {
				return localLogs[i].BlockNumber < localLogs[j].BlockNumber
			}
			return localLogs[i].Index < localLogs[j].Index
		})

		// Append the sorted (and now owned) slice to the shared list
		resultsMutex.Lock()
		sortedBatches = append(sortedBatches, localLogs)
		resultsMutex.Unlock()
	}

	// Batch process with fail-fast
	blockBatch := make([]*coretypes.ResultBlock, 0, evmrpcconfig.WorkerBatchSize)
	for block := range blocks {
		if budget.Tripped() || ctx.Err() != nil {
			break
		}
		blockBatch = append(blockBatch, block)

		if len(blockBatch) >= evmrpcconfig.WorkerBatchSize {
			batch := blockBatch
			wg.Add(1)

			if err := runner.SubmitWithMetrics(func() { processBatch(batch) }); err != nil {
				wg.Done()
				submitError = fmt.Errorf("system overloaded, please reduce request frequency: %w", err)
				break
			}
			blockBatch = make([]*coretypes.ResultBlock, 0, evmrpcconfig.WorkerBatchSize)
		}
	}

	if submitError != nil {
		return nil, 0, submitError
	}

	// Process remaining blocks, unless the cap is already exceeded
	if len(blockBatch) > 0 && !budget.Tripped() && ctx.Err() == nil {
		wg.Add(1)
		if err := runner.SubmitWithMetrics(func() { processBatch(blockBatch) }); err != nil {
			wg.Done()
			return nil, 0, fmt.Errorf("system overloaded, please reduce request frequency: %w", err)
		}
	}

	wg.Wait()

	// Now that all workers are done, we put the slices back into the pool.
	// This must be done after the merge is complete.
	defer func() {
		for _, batch := range sortedBatches {
			f.globalLogSlicePool.Put(batch)
		}
	}()
	if processError != nil {
		return nil, 0, processError
	}

	// Drain any blocks still buffered in the channel after an early abort so
	// they can be GC'd promptly. fetchBlocksByCrit fully buffers the channel and
	// closes it before returning, so producers are never blocked here.
	for range blocks {
	}

	if err := ctx.Err(); err != nil {
		return nil, 0, err
	}
	if budget.Tripped() {
		return nil, 0, budget.Err()
	}

	res = f.mergeSortedLogs(sortedBatches, limit)

	// Ensure we never return nil, always return an array (even if empty)
	if res == nil {
		res = []*ethtypes.Log{}
	}

	return res, end, err
}

// pollStart returns the cursor a new log filter starts polling from: crit's fromBlock when it
// is a number, and otherwise the block after the current head. A blockHash crit starts at 0. It
// rejects a numeric fromBlock above 0 that is below the earliest available block, and a numeric
// toBlock below the start.
func (f *LogFetcher) pollStart(ctx context.Context, crit filters.FilterCriteria) (int64, error) {
	if crit.BlockHash != nil {
		return 0, nil
	}
	head, err := f.latestHeight(ctx)
	if err != nil {
		return 0, err
	}
	start := head + 1
	if isEarliestBound(crit.FromBlock) {
		start = 0
	} else if crit.FromBlock != nil && crit.FromBlock.Sign() >= 0 {
		start = crit.FromBlock.Int64()
		if err := f.ensureStartRetained(ctx, start); err != nil {
			return 0, err
		}
	}
	if crit.ToBlock != nil && crit.ToBlock.Sign() >= 0 && crit.ToBlock.Int64() < start {
		return 0, fmt.Errorf("requested toBlock %d is before the filter's start block %d", crit.ToBlock.Int64(), start)
	}
	return start, nil
}

// ensureStartRetained rejects a filter start above 0 that is below the earliest available block.
func (f *LogFetcher) ensureStartRetained(ctx context.Context, start int64) error {
	if start == 0 {
		return nil
	}
	earliest, err := f.earliestHeight(ctx)
	if err != nil {
		return err
	}
	if start < earliest {
		return fmt.Errorf("requested fromBlock %d is before earliest available block %d", start, earliest)
	}
	return nil
}

// pollLogs returns the logs crit matches from cursor on, and the cursor the next poll starts
// from, also when it returns an error. A poll scans from cursor up to the head, or to crit's
// toBlock when it is a number below the head, and scans fewer blocks when that range exceeds the
// block or log caps. A cursor of 0 scans from the earliest available block. A cursor above 0 that
// is below that block fails the poll with an error naming the pruned blocks, and the returned
// cursor is the earliest block. A block whose logs alone exceed the log caps fails the poll that
// reaches it, and the returned cursor is past it. A blockHash crit's block is returned by the
// poll at cursor 0. A non-nil admit is asked once per poll, before any block is read, how many of
// the blocks due it may scan, between 1 and that number; the poll scans that many, and when admit
// refuses, the poll fails without moving the cursor.
func (f *LogFetcher) pollLogs(ctx context.Context, crit filters.FilterCriteria, cursor int64, admit func(blockRange int64) (allowed int64, err error)) ([]*ethtypes.Log, int64, error) {
	if logsExhausted(crit, cursor) {
		return []*ethtypes.Log{}, cursor, nil
	}
	if crit.BlockHash != nil {
		if admit != nil {
			if _, err := admit(1); err != nil {
				return nil, cursor, err
			}
		}
		logs, _, err := f.GetLogsByFilters(ctx, crit)
		if exceedsLogCaps(err) {
			// Every later poll would fail on the block again, so the filter ends with the error.
			return nil, cursor + 1, err
		}
		if err != nil {
			return nil, cursor, err
		}
		return logs, cursor + 1, nil
	}
	head, err := f.latestHeight(ctx)
	if err != nil {
		return nil, cursor, err
	}
	// A failed poll returns cursor rather than start, so a filter from block 0 keeps following the
	// earliest block instead of being pinned to the one this poll saw.
	start := cursor
	if earliest, err := f.earliestHeight(ctx); err == nil && cursor < earliest {
		// Pruned blocks cannot be served on any later poll either, so the filter moves on to the
		// earliest block. A filter from block 0 asked for whatever the node has, so only a filter
		// that lost blocks it was due is told.
		if cursor > 0 {
			return nil, earliest, prunedLogsError(crit, cursor, earliest)
		}
		start = earliest
	}
	from, to, ok := pollWindow(crit.ToBlock, start, head, f.filterConfig.maxBlock)
	if !ok {
		return []*ethtypes.Log{}, start, nil
	}
	if admit != nil {
		allowed, err := admit(to - from + 1)
		if err != nil {
			return nil, cursor, err
		}
		to = min(to, from+max(allowed, 1)-1)
	}
	logs, end, err := f.getLogsByFiltersWithBackoff(ctx, crit, from, to)
	var oversized *oversizedBlockError
	if errors.As(err, &oversized) {
		// Every later poll would fail on the block again, so the filter moves on without it.
		return nil, oversized.height + 1, err
	}
	if err != nil {
		return nil, cursor, err
	}
	return logs, end + 1, nil
}

// pollWindow returns the block range a log filter's poll scans: from cursor to the head, or to
// toBlock when it is a number below the head, and at most maxBlock blocks when maxBlock is
// positive. ok is false when the range is empty.
func pollWindow(toBlock *big.Int, cursor, head, maxBlock int64) (from, to int64, ok bool) {
	to = head
	if toBlock != nil && toBlock.Sign() >= 0 {
		to = min(to, toBlock.Int64())
	}
	if cursor > to {
		return 0, 0, false
	}
	if maxBlock > 0 && to-cursor >= maxBlock {
		to = cursor + maxBlock - 1
	}
	return cursor, to, true
}

// logsExhausted reports whether no poll from cursor on can match a log for crit: cursor is past
// its numeric toBlock, or its blockHash block has been polled. A toBlock tag such as latest
// follows the head and is never passed.
func logsExhausted(crit filters.FilterCriteria, cursor int64) bool {
	if crit.BlockHash != nil {
		return cursor > 0
	}
	return crit.ToBlock != nil && crit.ToBlock.Sign() >= 0 && cursor > crit.ToBlock.Int64()
}

// prunedLogsError reports the blocks from cursor up to earliest, or up to crit's numeric toBlock
// when it is lower, whose logs were pruned before a filter polled them.
func prunedLogsError(crit filters.FilterCriteria, cursor, earliest int64) error {
	last := earliest - 1
	if crit.ToBlock != nil && crit.ToBlock.Sign() >= 0 {
		last = min(last, crit.ToBlock.Int64())
	}
	return fmt.Errorf("logs of blocks %d to %d were pruned before the filter read them", cursor, last)
}

// exceedsLogCaps reports whether err is a query failing on the log count or byte caps.
func exceedsLogCaps(err error) bool {
	return errors.Is(err, logfilter.ErrTooManyLogs) || errors.Is(err, logfilter.ErrTooManyLogBytes)
}

// oversizedBlockError reports a block whose logs matching a filter alone exceed the log caps.
type oversizedBlockError struct {
	height int64
	err    error
}

func (e *oversizedBlockError) Error() string {
	return fmt.Sprintf("logs of block %d skipped: %v", e.height, e.err)
}

func (e *oversizedBlockError) Unwrap() error { return e.err }

// getLogsByFiltersWithBackoff returns the logs crit matches in the blocks from through to, and
// the last height they cover. When those logs exceed the log caps it halves the range until they
// fit, and fails with an oversizedBlockError when block from alone exceeds them.
func (f *LogFetcher) getLogsByFiltersWithBackoff(ctx context.Context, crit filters.FilterCriteria, from, to int64) ([]*ethtypes.Log, int64, error) {
	window := crit
	window.FromBlock = big.NewInt(from)
	for {
		window.ToBlock = big.NewInt(to)
		logs, end, err := f.GetLogsByFilters(ctx, window)
		if err == nil {
			return logs, end, nil
		}
		if !exceedsLogCaps(err) {
			return nil, 0, err
		}
		if from == to {
			return nil, 0, &oversizedBlockError{height: from, err: err}
		}
		to = from + (to-from)/2
	}
}

// mergeSortedLogs k-way merges the per-batch sorted slices into a single sorted
// slice. When limit > 0 it stops once limit logs have been collected, bounding
// both the result allocation and the work done to O(limit) rather than O(total
// matching logs). A limit of 0 means no cap.
func (f *LogFetcher) mergeSortedLogs(batches [][]*ethtypes.Log, limit int64) []*ethtypes.Log {
	totalSize := 0
	for _, b := range batches {
		totalSize += len(b)
	}
	if totalSize == 0 {
		return []*ethtypes.Log{}
	}

	capSize := totalSize
	if limit > 0 && int64(capSize) > limit {
		capSize = int(limit)
	}

	res := make([]*ethtypes.Log, 0, capSize)
	h := &logMergeHeap{}

	// Initialize the heap with the first element from each non-empty batch
	for i, batch := range batches {
		if len(batch) > 0 {
			heap.Push(h, &kWayMergeItem{
				log:      batch[0],
				batchIdx: i,
				itemIdx:  0,
			})
		}
	}

	// Process the heap until it's empty, or until we've collected `limit` logs.
	for h.Len() > 0 {
		if limit > 0 && int64(len(res)) >= limit {
			break
		}
		item := heap.Pop(h).(*kWayMergeItem)
		res = append(res, item.log)

		// If there are more items in the batch the popped item came from, add the next one to the heap
		nextItemIdx := item.itemIdx + 1
		if nextItemIdx < len(batches[item.batchIdx]) {
			heap.Push(h, &kWayMergeItem{
				log:      batches[item.batchIdx][nextItemIdx],
				batchIdx: item.batchIdx,
				itemIdx:  nextItemIdx,
			})
		}
	}

	return res
}

func (f *LogFetcher) latestHeight(ctx context.Context) (int64, error) {
	return f.watermarks.LatestHeight(ctx)
}

func (f *LogFetcher) earliestHeight(ctx context.Context) (int64, error) {
	return f.watermarks.EarliestReceiptHeight(ctx)
}

// tryFilterLogsRange attempts to use the efficient range query if supported by the backend.
// Returns ErrRangeQueryNotSupported if the backend doesn't support range queries.
//
// The range is walked in rangeQueryWindowBlocks-sized windows: each window's
// raw candidates are requested from the litt store, then
// immediately normalized against the query-wide authoritative budget and
// discarded before the next window is requested.
func (f *LogFetcher) tryFilterLogsRange(ctx context.Context, fromBlock, toBlock uint64, crit filters.FilterCriteria, limit int64) ([]*ethtypes.Log, error) {
	store := f.k.ReceiptStore()
	if store == nil {
		return nil, receiptdb.ErrNotConfigured
	}

	budget := f.newLogBudget(limit)
	var result []*ethtypes.Log

	for windowFrom := fromBlock; windowFrom <= toBlock; windowFrom += rangeQueryWindowBlocks {
		if err := ctx.Err(); err != nil {
			return nil, err
		}

		windowTo := windowFrom + rangeQueryWindowBlocks - 1
		if windowTo > toBlock {
			windowTo = toBlock
		}

		// Use a context at the window's toBlock height for the query
		// #nosec G115 -- windowTo is a block height which fits in int64
		sdkCtx, err := ctxAtHeight(f.ctxProvider, int64(windowTo))
		if err != nil {
			return nil, err
		}
		sdkCtx = sdkCtx.WithContext(ctx)

		reader, ok := store.(receiptdb.LogReader)
		if !ok {
			return nil, receiptdb.ErrRangeQueryNotSupported
		}

		candidates, err := reader.FilterLogs(sdkCtx, windowFrom, windowTo, crit, f.storeCandidateBudget())
		if err != nil {
			return nil, err
		}
		if len(candidates) == 0 {
			continue
		}

		normalized, err := f.normalizeRangeQueryLogs(ctx, candidates, crit, budget)
		if err != nil {
			return nil, err
		}
		result = append(result, normalized...)
	}

	if result == nil {
		result = []*ethtypes.Log{}
	}

	return result, nil
}

// normalizeRangeQueryLogs corrects BlockHash, TxIndex, and LogIndex on logs
// returned from range-query backends.
//
// Range-query backends store logs with:
//   - BlockHash = zero (unknown at receipt flush time)
//   - TxIndex = raw Cosmos block position (includes non-EVM txs)
//   - LogIndex = absolute position across ALL receipts (includes filtered-out txs)
//
// The RPC namespace expects:
//   - BlockHash = actual block hash
//   - TxIndex = position among EVM-visible transactions only
//   - LogIndex = position counting only EVM-visible transaction logs
//
// This function fetches each block once and uses filterTransactions (which
// caches receipts in globalBlockCache) to build the filtered tx mapping, then
// reconstructs logs from cached receipts — avoiding the double receipt fetch
// that a full collectLogs rebuild would require.
func (f *LogFetcher) normalizeRangeQueryLogs(ctx context.Context, candidateLogs []*ethtypes.Log, crit filters.FilterCriteria, budget *logfilter.LogBudget) ([]*ethtypes.Log, error) {
	ctxProvider := withRequestContext(ctx, f.ctxProvider)
	// Collect unique block numbers from range query results
	blockSet := make(map[uint64]struct{})
	blockNumbers := make([]uint64, 0, len(candidateLogs))
	for _, lg := range candidateLogs {
		if _, exists := blockSet[lg.BlockNumber]; exists {
			continue
		}
		blockSet[lg.BlockNumber] = struct{}{}
		blockNumbers = append(blockNumbers, lg.BlockNumber)
	}
	sort.Slice(blockNumbers, func(i, j int) bool {
		return blockNumbers[i] < blockNumbers[j]
	})

	// For each block, rebuild logs using cached receipt data.
	// getTxHashesFromBlock calls filterTransactions which caches all receipts
	// in globalBlockCache via getOrSetCachedReceipt, so subsequent receipt
	// lookups within the same block are cache hits.
	hasFilters := len(crit.Addresses) != 0 || len(crit.Topics) != 0
	var filterIndexes [][]BloomIndexes
	if hasFilters {
		filterIndexes = EncodeFilters(crit.Addresses, crit.Topics)
	}

	rebuilt := make([]*ethtypes.Log, 0, len(candidateLogs))
	collector := &pooledCollector{logs: &rebuilt, budget: budget}
	for _, blockNumber := range blockNumbers {
		if err := ctx.Err(); err != nil {
			return nil, err
		}

		// #nosec G115 -- block numbers fit within int64
		height := int64(blockNumber)
		block, err := blockByNumberRespectingWatermarks(ctx, f.tmClient, f.watermarks, &height, 1)
		if err != nil {
			return nil, fmt.Errorf("failed to fetch block at height %d for range query normalization: %w", height, err)
		}

		// filterTransactions caches receipts in globalBlockCache
		txHashes, err := getTxHashesFromBlock(ctxProvider, f.txConfigProvider, f.k, block, f.includeSyntheticReceipts, f.cacheCreationMutex, f.globalBlockCache)
		if err != nil {
			return nil, err
		}
		if len(txHashes) == 0 {
			continue
		}

		sdkCtx, err := ctxAtHeight(ctxProvider, height)
		if err != nil {
			return nil, err
		}
		blockHash := common.BytesToHash(block.BlockID.Hash)

		var logIndex uint
		for txIdx, txHashEntry := range txHashes {
			if err := ctx.Err(); err != nil {
				return nil, err
			}
			if budget.Tripped() {
				break
			}
			rcpt, found := getOrSetCachedReceipt(f.cacheCreationMutex, f.globalBlockCache, sdkCtx, f.k, block, txHashEntry.hash)
			if !found {
				continue
			}

			if hasFilters && len(rcpt.LogsBloom) > 0 && !MatchFilters(ethtypes.Bloom(rcpt.LogsBloom), filterIndexes) {
				logIndex += uint(len(rcpt.Logs))
				continue
			}

			for _, log := range rcpt.Logs {
				// #nosec G115 -- blockHeight and txIdx are validated non-negative
				ethLog := &ethtypes.Log{
					Address:     common.HexToAddress(log.Address),
					Data:        log.Data,
					BlockNumber: uint64(height),
					TxHash:      txHashEntry.hash,
					TxIndex:     uint(txIdx),
					BlockHash:   blockHash,
					Index:       logIndex,
					Removed:     false,
				}
				ethLog.Topics = make([]common.Hash, len(log.Topics))
				for i, topic := range log.Topics {
					ethLog.Topics[i] = common.HexToHash(topic)
				}
				logIndex++

				if !MatchesCriteria(ethLog, crit) {
					continue
				}
				if err := collector.Append(ethLog); err != nil {
					return nil, err
				}
			}
		}
		if budget.Tripped() {
			break
		}
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if budget.Tripped() {
		return nil, budget.Err()
	}
	return rebuilt, nil
}

// GetLogsForBlockPooled appends a block's matching logs to a pooled result slice.
func (f *LogFetcher) GetLogsForBlockPooled(ctx context.Context, block *coretypes.ResultBlock, crit filters.FilterCriteria, result *[]*ethtypes.Log, budget *logfilter.LogBudget) error {
	collector := &pooledCollector{logs: result, budget: budget}
	return f.collectLogs(ctx, block, crit, collector)
}

// Unified log collection logic - fallback path that fetches receipts individually
func (f *LogFetcher) collectLogs(goCtx context.Context, block *coretypes.ResultBlock, crit filters.FilterCriteria, collector logCollector) error {
	ctxProvider := withRequestContext(goCtx, f.ctxProvider)
	ctx, err := ctxAtHeight(ctxProvider, block.Block.Height)
	if err != nil {
		return err
	}

	txHashes, err := getTxHashesFromBlock(ctxProvider, f.txConfigProvider, f.k, block, f.includeSyntheticReceipts, f.cacheCreationMutex, f.globalBlockCache)
	if err != nil {
		return err
	}
	if len(txHashes) == 0 {
		return nil
	}

	blockHeight := block.Block.Height
	blockHash := common.BytesToHash(block.BlockID.Hash)

	// Pre-encode bloom filter indexes for fast per-receipt filtering
	hasFilters := len(crit.Addresses) != 0 || len(crit.Topics) != 0
	var filterIndexes [][]BloomIndexes
	if hasFilters {
		filterIndexes = EncodeFilters(crit.Addresses, crit.Topics)
	}

	// Fetch receipts individually and filter logs locally
	var logIndex uint
	for txIdx, txHashEntry := range txHashes {
		rcpt, err := getOrSetCachedReceiptErr(f.cacheCreationMutex, f.globalBlockCache, ctx, f.k, block, txHashEntry.hash)
		if err != nil {
			if ctxErr := goCtx.Err(); ctxErr != nil {
				return ctxErr
			}
			if errors.Is(err, receiptdb.ErrNotConfigured) {
				return err
			}
			logger.Error("collectLogs: unable to find receipt for hash", "hash", txHashEntry.hash, "err", err)
			continue
		}

		// Skip receipt if its bloom filter doesn't match the criteria
		if hasFilters && len(rcpt.LogsBloom) > 0 && !MatchFilters(ethtypes.Bloom(rcpt.LogsBloom), filterIndexes) {
			logIndex += uint(len(rcpt.Logs))
			continue
		}

		// Extract logs from receipt
		for _, log := range rcpt.Logs {
			// #nosec G115 -- blockHeight and txIdx are validated non-negative
			ethLog := &ethtypes.Log{
				Address:     common.HexToAddress(log.Address),
				Data:        log.Data,
				BlockNumber: uint64(blockHeight),
				TxHash:      txHashEntry.hash,
				TxIndex:     uint(txIdx),
				BlockHash:   blockHash,
				Index:       logIndex,
				Removed:     false,
			}
			ethLog.Topics = make([]common.Hash, len(log.Topics))
			for i, topic := range log.Topics {
				ethLog.Topics[i] = common.HexToHash(topic)
			}
			logIndex++

			if !MatchesCriteria(ethLog, crit) {
				continue
			}
			if err := collector.Append(ethLog); err != nil {
				return err
			}
		}
	}
	return goCtx.Err()
}

// MatchesCriteria checks if a log matches the filter criteria.
func MatchesCriteria(log *ethtypes.Log, crit filters.FilterCriteria) bool {
	return ethbloom.MatchesCriteria(log, crit)
}

// Optimized fetchBlocksByCrit with batch processing
func (f *LogFetcher) fetchBlocksByCrit(ctx context.Context, crit filters.FilterCriteria, bloomIndexes [][]BloomIndexes) (chan *coretypes.ResultBlock, int64, error) {
	if crit.BlockHash != nil {
		// Check for invalid zero hash
		zeroHash := common.Hash{}
		if *crit.BlockHash == zeroHash {
			// For invalid hash, return empty channel instead of error
			res := make(chan *coretypes.ResultBlock)
			close(res)
			return res, 0, nil
		}

		block, err := blockByHashOrNullForJSONRPC(ctx, f.tmClient, f.watermarks, crit.BlockHash[:], 1)
		if err != nil {
			return nil, 0, err
		}
		if block == nil {
			// For non-existent blocks, return empty channel instead of error
			res := make(chan *coretypes.ResultBlock)
			close(res)
			return res, 0, nil
		}
		if err := f.watermarks.EnsureReceiptHeightAvailable(block.Block.Height); err != nil {
			return nil, 0, err
		}
		res := make(chan *coretypes.ResultBlock, 1)
		res <- block
		close(res)
		return res, 0, nil
	}

	// Block range (including open-ended queries) is enforced by FilterAPI.GetLogs
	// and GetLogsByFilters before this block-by-block fallback runs.
	// Read the watermarks once for the whole range: each read calls Tendermint Status, which is
	// too costly to repeat for every block.
	blockEarliest, _, latest, err := f.watermarks.Watermarks(ctx)
	if err != nil {
		return nil, 0, err
	}
	available := blockWindow{earliest: blockEarliest, latest: latest}
	begin, end, err := ComputeBlockBounds(latest, f.watermarks.receiptEarliest(blockEarliest), crit)
	if err != nil {
		return nil, 0, err
	}

	res := make(chan *coretypes.ResultBlock, end-begin+1)
	errChan := make(chan error, 1)
	runner := GetGlobalWorkerPool()
	var wg sync.WaitGroup

	// Batch processing with fail-fast
	for batchStart := begin; batchStart <= end; batchStart += int64(evmrpcconfig.WorkerBatchSize) {
		batchEnd := batchStart + int64(evmrpcconfig.WorkerBatchSize) - 1
		if batchEnd > end {
			batchEnd = end
		}

		wg.Add(1)
		if err := runner.SubmitWithMetrics(func(start, endHeight int64) func() {
			return func() {
				defer wg.Done()
				f.processBatch(ctx, available, start, endHeight, crit, bloomIndexes, res, errChan)
			}
		}(batchStart, batchEnd)); err != nil {
			wg.Done()
			return nil, 0, fmt.Errorf("system overloaded, please reduce request frequency: %w", err)
		}
	}

	go func() {
		defer recoverAndLog()
		wg.Wait()
		close(res)
		close(errChan)
	}()

	var firstErr error
	for err := range errChan {
		if firstErr == nil {
			firstErr = err
		}
	}

	if firstErr != nil {
		return nil, 0, firstErr
	}
	if err := ctx.Err(); err != nil {
		return nil, 0, err
	}

	return res, end, nil
}

// processBatch sends to res each block in [start, end] that is within available and that crit can
// match, and reports on errChan each block it cannot read. A panic is reported the same way and ends
// the batch.
func (f *LogFetcher) processBatch(ctx context.Context, available blockWindow, start, end int64, crit filters.FilterCriteria, bloomIndexes [][]BloomIndexes, res chan *coretypes.ResultBlock, errChan chan error) {
	var height int64
	defer func() {
		if r := recover(); r != nil {
			reportBatchPanic(errChan, height, r)
		}
	}()

	for height = start; height <= end; height++ {
		// Stop reading once the request is cancelled, e.g. by the RPC timeout.
		if ctx.Err() != nil {
			return
		}
		if height == 0 {
			continue
		}

		// check cache first, without holding the semaphore
		if cachedEntry, found := f.globalBlockCache.Get(height); found {
			if cachedEntry.Block != nil {
				if err := available.ensureContains(cachedEntry.Block.Block.Height); err != nil {
					continue
				}
			}
			res <- cachedEntry.Block
			continue
		}

		// Block cache miss, read the block from the store
		block, ok, err := f.readUncachedBlock(ctx, available, height, crit, bloomIndexes)
		if err != nil {
			reportBatchError(errChan, fmt.Errorf("failed to fetch block at height %d: %w", height, err))
			continue
		}
		if ok {
			res <- block
		}
	}
}

// reportBatchPanic logs and counts a panic raised while processBatch handled height, and reports it
// on errChan.
func reportBatchPanic(errChan chan<- error, height int64, panicValue any) {
	logger.Error("panic while fetching block for logs", "height", height, "panic", panicValue, "stack", string(debug.Stack()))
	// Recovered in processBatch, the panic never reaches the worker pool, which counts task panics.
	GetGlobalMetrics().RecordTaskPanicked()
	reportBatchError(errChan, fmt.Errorf("failed to fetch block at height %d: panic: %v", height, panicValue))
}

// reportBatchError sends err on errChan without blocking, dropping it when errChan is full.
func reportBatchError(errChan chan<- error, err error) {
	select {
	case errChan <- err:
	default: // fetchBlocksByCrit reports only the first failure
	}
}

// readUncachedBlock reads the block at height under a DB-read slot and adds it to the block cache.
// It returns ok=false, with no error, when the block's bloom rules out crit or when a copy another
// worker cached meanwhile is outside available.
func (f *LogFetcher) readUncachedBlock(ctx context.Context, available blockWindow, height int64, crit filters.FilterCriteria, bloomIndexes [][]BloomIndexes) (block *coretypes.ResultBlock, ok bool, err error) {
	release := f.acquireDBReadSlot()
	defer release()

	// Re-check cache after acquiring semaphore, in case another worker cached it.
	if cachedEntry, found := f.globalBlockCache.Get(height); found {
		if cachedEntry.Block != nil {
			if err := available.ensureContains(cachedEntry.Block.Block.Height); err != nil {
				return nil, false, nil
			}
		}
		return cachedEntry.Block, true, nil
	}

	// check bloom filter if cache miss AND we have filters
	var blockBloom ethtypes.Bloom
	if len(crit.Addresses) != 0 || len(crit.Topics) != 0 {
		// Bloom cache miss - read from database.
		blockBloom, err = readStoreAtHeight(ctx, height, f.ctxProvider, func(providerCtx sdk.Context) (ethtypes.Bloom, error) {
			if f.includeSyntheticReceipts {
				return f.k.GetBlockBloom(providerCtx), nil
			}
			return f.k.GetEvmOnlyBlockBloom(providerCtx), nil
		})
		if err != nil {
			return nil, false, err
		}

		// When we cannot retrieve a bloom for the EVM-only view (all zeroes),
		// skip the bloom pre-filter instead of short-circuiting the block.
		if blockBloom != (ethtypes.Bloom{}) && !MatchFilters(blockBloom, bloomIndexes) {
			return nil, false, nil // skip the block if bloom filter does not match
		}
	}

	// fetch block from network
	if err := available.ensureContains(height); err != nil {
		return nil, false, err
	}
	block, err = blockByNumberWithRetry(ctx, f.tmClient, &height, 1)
	if err != nil {
		return nil, false, err
	}

	// Use LoadOrStore to create/get cache entry atomically
	entry := loadOrStoreCacheEntry(f.cacheCreationMutex, f.globalBlockCache, height, block)
	// Fill bloom if we have it and it's missing
	if blockBloom != (ethtypes.Bloom{}) {
		fillMissingFields(entry, block, blockBloom)
	}
	return block, true, nil
}

// acquireDBReadSlot blocks until a DB-read slot is free and returns the function that frees it.
// Callers must defer the returned function so the slot is freed on every exit, panics included:
// GetLogs turns requests away while too many slots are held.
func (f *LogFetcher) acquireDBReadSlot() (release func()) {
	wpMetrics := GetGlobalMetrics()
	semWaitStart := time.Now()
	f.dbReadSemaphore <- struct{}{}
	wpMetrics.RecordDBSemaphoreWait(time.Since(semWaitStart))
	wpMetrics.RecordDBSemaphoreAcquire()
	return func() {
		<-f.dbReadSemaphore
		wpMetrics.RecordDBSemaphoreRelease()
	}
}
