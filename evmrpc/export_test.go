package evmrpc

import (
	"context"
	"errors"
	"log/slog"
	"math/big"
	"sync"
	"testing"
	"time"

	"github.com/ethereum/go-ethereum/common/hexutil"
	ethtypes "github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/eth/filters"
	"github.com/ethereum/go-ethereum/eth/tracers"
	"github.com/ethereum/go-ethereum/rpc"
	cosmoclient "github.com/sei-protocol/sei-chain/sei-cosmos/client"
	sdk "github.com/sei-protocol/sei-chain/sei-cosmos/types"

	"github.com/sei-protocol/sei-chain/sei-db/receipt_db/logfilter"
	"github.com/sei-protocol/sei-chain/sei-tendermint/rpc/coretypes"
	"github.com/sei-protocol/sei-chain/x/evm/keeper"
	evmtypes "github.com/sei-protocol/sei-chain/x/evm/types"
)

// HoldSimulationSlotsForTest occupies simulation request slots until the returned function is called.
func (s *SimulationAPI) HoldSimulationSlotsForTest(ctx context.Context, slots int64) (func(), error) {
	if s.requestLimiter == nil {
		return nil, errors.New("simulation request limiter is disabled")
	}
	if slots <= 0 {
		return nil, errors.New("simulation slot count must be positive")
	}
	if err := s.requestLimiter.Acquire(ctx, slots); err != nil {
		return nil, err
	}

	return func() { s.requestLimiter.Release(slots) }, nil
}

// RangeQueryWindowBlocksForTest exposes rangeQueryWindowBlocks so integration
// tests can assert tryFilterLogsRange's window boundaries without hardcoding
// the constant.
const RangeQueryWindowBlocksForTest = rangeQueryWindowBlocks

// FilterConfigTest exposes filter limits for integration tests in evmrpc_test.
type FilterConfigTest struct {
	MaxLog      int64
	MaxLogBytes int64
	MaxBlock    int64
}

func NewFilterConfigForTest(cfg FilterConfigTest) *FilterConfig {
	filterCfg := &FilterConfig{
		maxLog:      cfg.MaxLog,
		maxLogBytes: cfg.MaxLogBytes,
		maxBlock:    cfg.MaxBlock,
	}
	if filterCfg.maxBlock <= 0 {
		filterCfg.maxBlock = DefaultMaxBlockRange
	}
	if filterCfg.maxLog <= 0 {
		filterCfg.maxLog = DefaultMaxLogLimit
	}
	if filterCfg.maxLogBytes <= 0 {
		filterCfg.maxLogBytes = logfilter.DefaultMaxLogBytes
	}
	return filterCfg
}

// NewBlockFilterAPIForTest returns a FilterAPI without a blockHeaderNotifier that reads blocks
// from tmClient and the earliest and latest heights from heightClient.
func NewBlockFilterAPIForTest(t *testing.T, tmClient, heightClient cosmoclient.LocalClient) *FilterAPI {
	return newTestFilterAPIWithClient(t, nil, &FilterConfig{
		timeout:              time.Hour,
		maxFilters:           DefaultMaxFilters,
		maxBlockFilterHashes: DefaultMaxBlockFilterHashes,
	}, tmClient, heightClient, 1<<40)
}

// LogFetcherTestDeps wires a LogFetcher for range-path integration tests.
type LogFetcherTestDeps struct {
	TmClient                 cosmoclient.LocalClient
	K                        *keeper.Keeper
	TxConfigProvider         func(int64) cosmoclient.TxConfig
	CtxProvider              func(int64) sdk.Context
	FilterConfig             *FilterConfig
	IncludeSyntheticReceipts bool
	DbReadSemaphore          chan struct{}
	GlobalBlockCache         BlockCache
	CacheCreationMutex       *sync.Mutex
	GlobalLogSlicePool       *LogSlicePool
	Watermarks               *WatermarkManager
}

func NewLogFetcherForTest(deps LogFetcherTestDeps) *LogFetcher {
	if deps.DbReadSemaphore == nil {
		deps.DbReadSemaphore = make(chan struct{}, 1)
	}
	if deps.GlobalBlockCache == nil {
		deps.GlobalBlockCache = NewBlockCache(8)
	}
	if deps.CacheCreationMutex == nil {
		deps.CacheCreationMutex = &sync.Mutex{}
	}
	if deps.GlobalLogSlicePool == nil {
		deps.GlobalLogSlicePool = NewLogSlicePool()
	}
	return &LogFetcher{
		tmClient:                 deps.TmClient,
		k:                        deps.K,
		txConfigProvider:         deps.TxConfigProvider,
		ctxProvider:              deps.CtxProvider,
		filterConfig:             deps.FilterConfig,
		includeSyntheticReceipts: deps.IncludeSyntheticReceipts,
		dbReadSemaphore:          deps.DbReadSemaphore,
		globalBlockCache:         deps.GlobalBlockCache,
		cacheCreationMutex:       deps.CacheCreationMutex,
		globalLogSlicePool:       deps.GlobalLogSlicePool,
		watermarks:               deps.Watermarks,
	}
}

// PollLogsForTest exposes the log-filter poll step for integration tests.
func (f *LogFetcher) PollLogsForTest(
	ctx context.Context,
	crit filters.FilterCriteria,
	cursor int64,
) ([]*ethtypes.Log, int64, error) {
	return f.pollLogs(ctx, crit, cursor, nil)
}

// NewLogsSubscriptionAPIForTest returns a SubscriptionAPI that serves eth_subscribe("logs") from
// logFetcher, admitting up to logLimit concurrent logs subscriptions.
func NewLogsSubscriptionAPIForTest(logFetcher *LogFetcher, logLimit uint64) *SubscriptionAPI {
	return &SubscriptionAPI{
		logFetcher:        logFetcher,
		subscriptonConfig: &SubscriptionConfig{logLimit: logLimit},
	}
}

// TryFilterLogsRangeForTest exposes the litt range-query path for integration tests.
func (f *LogFetcher) TryFilterLogsRangeForTest(
	ctx context.Context,
	fromBlock, toBlock uint64,
	crit filters.FilterCriteria,
	limit int64,
) ([]*ethtypes.Log, error) {
	return f.tryFilterLogsRange(ctx, fromBlock, toBlock, crit, limit)
}

// MatchesCriteriaForTest re-exports log criteria matching for fake receipt stores in tests.
func MatchesCriteriaForTest(log *ethtypes.Log, crit filters.FilterCriteria) bool {
	return MatchesCriteria(log, crit)
}

// InitializeBlockForTest exposes initializeBlock, the state the transactions of a block are replayed on.
func (b *Backend) InitializeBlockForTest(ctx context.Context, height int64) (sdk.Context, func(), error) {
	sdkCtx, _, release, err := b.initializeBlock(ctx, height, b.traceCtxProvider)
	return sdkCtx, release, err
}

// BlockToReplayForTest exposes how many EVM and how many replayed transactions a block has.
func (b *Backend) BlockToReplayForTest(ctx context.Context, number rpc.BlockNumber) (evmTxs, replayedTxs int, err error) {
	block, txs, err := b.blockToReplay(ctx, number)
	if err != nil {
		return 0, 0, err
	}
	return len(block.Transactions()), len(txs), nil
}

// TraceBlockForTest traces a block by replaying it on backend's executor.
func TraceBlockForTest(ctx context.Context, backend *Backend, number rpc.BlockNumber) ([]*tracers.TxTraceResult, error) {
	return replayTracer{backend: backend}.TraceBlockByNumber(ctx, number, nil)
}

// CheckedTraceBlockForTest is TraceBlockForTest with the replay check on if checked is set.
func CheckedTraceBlockForTest(ctx context.Context, backend *Backend, number rpc.BlockNumber, checked bool) ([]*tracers.TxTraceResult, error) {
	return replayTracer{backend: backend, checkReplay: checked}.TraceBlockByNumber(ctx, number, nil)
}

// SetReplayCheckLoggerForTest makes the replay check log to logger until the returned function is called.
func SetReplayCheckLoggerForTest(logger *slog.Logger) (restore func()) {
	previous := replayCheckLogger
	replayCheckLogger = logger
	return func() { replayCheckLogger = previous }
}

// GasPriceHelperForTest exposes gasPriceHelper for integration tests in evmrpc_test.
func (i *InfoAPI) GasPriceHelperForTest(ctx context.Context, baseFee *big.Int, totalGasUsedPrevBlock uint64, medianRewardPrevBlock *big.Int) (*hexutil.Big, error) {
	return i.gasPriceHelper(ctx, baseFee, totalGasUsedPrevBlock, medianRewardPrevBlock)
}

// CalculateGasUsedRatioForTest exposes calculateGasUsedRatio for integration tests in evmrpc_test.
func (i *InfoAPI) CalculateGasUsedRatioForTest(ctx context.Context, blockHeight int64) (float64, error) {
	return i.calculateGasUsedRatio(ctx, blockHeight)
}

// EncodeReceiptForTest exposes encodeReceipt, the eth_getTransactionReceipt encoder, so tests can
// compare eth_getBlockReceipts bodies against it.
func EncodeReceiptForTest(ctxProvider func(int64) sdk.Context, txConfigProvider func(int64) cosmoclient.TxConfig, receipt *evmtypes.Receipt, k *keeper.Keeper, block *coretypes.ResultBlock, globalBlockCache BlockCache, cacheCreationMutex *sync.Mutex) (map[string]any, error) {
	return encodeReceipt(ctxProvider, txConfigProvider, receipt, k, block, false, globalBlockCache, cacheCreationMutex)
}

// ReadReceiptTotalsForTest exposes the logsBloom and gasUsed a newHeads header reads from the receipts of
// the block at height, or the error that makes it fall back instead.
func (a *SubscriptionAPI) ReadReceiptTotalsForTest(height int64) (ethtypes.Bloom, uint64, error) {
	totals, err := a.readReceiptTotals(height)
	return totals.logsBloom, totals.gasUsed, err
}
