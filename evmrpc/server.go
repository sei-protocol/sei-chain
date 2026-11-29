package evmrpc

import (
	"fmt"
	"strings"
	"sync"

	"github.com/ethereum/go-ethereum/rpc"

	"github.com/sei-protocol/sei-chain/app/legacyabci"
	evmrpcconfig "github.com/sei-protocol/sei-chain/evmrpc/config"
	"github.com/sei-protocol/sei-chain/evmrpc/stats"
	"github.com/sei-protocol/sei-chain/ratelimiter"
	"github.com/sei-protocol/sei-chain/sei-cosmos/baseapp"
	"github.com/sei-protocol/sei-chain/sei-cosmos/client"
	sdk "github.com/sei-protocol/sei-chain/sei-cosmos/types"
	"github.com/sei-protocol/sei-chain/sei-db/db_engine/types"
	tmutils "github.com/sei-protocol/sei-chain/sei-tendermint/libs/utils"
	evmCfg "github.com/sei-protocol/sei-chain/x/evm/config"
	"github.com/sei-protocol/sei-chain/x/evm/keeper"
)

type ConnectionType string

var ConnectionTypeWS ConnectionType = "websocket"
var ConnectionTypeHTTP ConnectionType = "http"

const LocalAddress = "0.0.0.0"

type EVMServer interface {
	Start() error
	Stop()
}

// requireReceiptStoreForServing returns ErrNotConfigured when k has no receipt store. EVM RPC
// refuses to start in that state rather than failing method by method.
func requireReceiptStoreForServing(k *keeper.Keeper) error {
	if err := requireReceiptStore(k); err != nil {
		return fmt.Errorf("%w: EVM RPC cannot serve requests without receipt-store.rs-enable = true", err)
	}
	return nil
}

func NewEVMHTTPServer(
	config evmrpcconfig.Config,
	tmClient client.LocalClient,
	k *keeper.Keeper,
	beginBlockKeepers legacyabci.BeginBlockKeepers,
	app *baseapp.BaseApp,
	antehandler sdk.AnteHandler,
	ctxProvider func(int64) sdk.Context,
	logCtxProvider func(int64) sdk.Context,
	txConfigProvider func(int64) client.TxConfig,
	homeDir string,
	stateStore types.StateStore,
	autobahnEnabled bool,
	blockHeaderNotifier *BlockHeaderNotifier,
	traceCtxProviders ...TraceContextProvider,
) (EVMServer, error) {
	if err := requireReceiptStoreForServing(k); err != nil {
		return nil, err
	}

	// Initialize global worker pool with configuration (metrics are embedded in pool)
	InitGlobalWorkerPool(config.WorkerPoolSize, config.WorkerQueueSize)

	// Get pool for logging and DB semaphore setup
	pool := GetGlobalWorkerPool()
	workerCount := pool.WorkerCount()
	queueSize := pool.QueueSize()

	// Set DB semaphore capacity in metrics (aligned with worker count)
	// Only set once to avoid races when multiple test servers start in parallel.
	pool.Metrics.DBSemaphoreCapacity.CompareAndSwap(0, int32(workerCount)) //nolint:gosec // G115: safe, max is 64

	debugEnabled := IsDebugMetricsEnabled()
	logger.Info("Started EVM RPC metrics exporter (interval: 5s)", "workers", workerCount, "queue", queueSize, "db_semaphore", workerCount, "debug_stdout", debugEnabled)
	if !debugEnabled {
		logger.Info("To enable debug metrics output to stdout, set EVM_DEBUG_METRICS=true")
	}

	// Initialize RPC tracker
	stats.InitRPCTracker(ctxProvider(LatestCtxHeight).Context(), config.RPCStatsInterval)

	httpServer := NewHTTPServer(rpc.HTTPTimeouts{
		ReadTimeout:       config.ReadTimeout,
		ReadHeaderTimeout: config.ReadHeaderTimeout,
		WriteTimeout:      config.WriteTimeout,
		IdleTimeout:       config.IdleTimeout,
	})
	// NewHTTPServer sanitizes the timeouts it was handed, so this is the write timeout
	// the listener actually enforces rather than the one config asked for.
	writeTimeout := httpServer.timeouts.WriteTimeout
	methodTimeout := tmutils.Some(writeTimeout)
	deadlineCfg, err := config.DeadlineEnforcerConfig()
	if err != nil {
		return nil, err
	}
	InitGlobalDeadlineEnforcer(ratelimiter.NewDeadlineEnforcer(deadlineCfg))
	httpServer.SetMaxOpenConns(config.MaxOpenConnections)
	if err := httpServer.SetListenAddr(LocalAddress, config.HTTPPort); err != nil {
		return nil, err
	}
	simulateConfig := &SimulateConfig{
		GasCap:                       config.SimulationGasLimit,
		EVMTimeout:                   config.SimulationEVMTimeout,
		MaxConcurrentSimulationCalls: config.MaxConcurrentSimulationCalls,
		MaxEstimateGasCalls:          config.MaxEstimateGasCalls,
		MaxStateOverrideAccounts:     config.MaxStateOverrideAccounts,
		MaxStateOverrideSlots:        config.MaxStateOverrideSlots,
	}
	watermarks := NewWatermarkManager(tmClient, ctxProvider, stateStore, k.ReceiptStore())

	globalBlockCache := NewBlockCache(3000)
	cacheCreationMutex := &sync.Mutex{}
	sendAPI := NewSendAPI(tmClient, txConfigProvider, NewSendConfig(config.Slow, config.EnableSimulation, autobahnEnabled), k, beginBlockKeepers, ctxProvider, homeDir, simulateConfig, app, antehandler, ConnectionTypeHTTP, methodTimeout, globalBlockCache, cacheCreationMutex, watermarks)

	ctx := ctxProvider(LatestCtxHeight)
	traceCtxProvider := defaultTraceContextProvider(ctxProvider)
	if len(traceCtxProviders) > 0 && traceCtxProviders[0] != nil {
		traceCtxProvider = traceCtxProviders[0]
	}
	txAPI := NewTransactionAPI(tmClient, k, ctxProvider, txConfigProvider, homeDir, ConnectionTypeHTTP, methodTimeout, watermarks, globalBlockCache, cacheCreationMutex)
	debugAPI := NewDebugAPI(tmClient, k, beginBlockKeepers, ctxProvider, txConfigProvider, simulateConfig, app, antehandler, ConnectionTypeHTTP, config, globalBlockCache, cacheCreationMutex, watermarks)
	debugAPI.backend.SetTraceContextProvider(traceCtxProvider)
	if config.TraceBakeEnabled {
		StartTraceBakerForDebugAPI(debugAPI, TraceBakerConfig{
			Workers:      config.TraceBakeWorkers,
			QueueSize:    config.TraceBakeQueueSize,
			Tracers:      config.TraceBakeTracers,
			WindowBlocks: config.TraceBakeWindowBlocks,
			TipFn:        func() int64 { return ctxProvider(LatestCtxHeight).BlockHeight() },
		})
	}
	seiLegacyAllowlist := BuildSeiLegacyEnabledSet(config.EnabledLegacySeiApis)

	// DB semaphore aligned with worker count
	dbReadSemaphore := make(chan struct{}, workerCount)
	globalLogSlicePool := NewLogSlicePool()
	apis := []rpc.API{
		{
			Namespace: "echo",
			Service:   NewEchoAPI(),
		},
		{
			Namespace: EthNamespace,
			Service:   NewBlockAPI(tmClient, k, ctxProvider, txConfigProvider, ConnectionTypeHTTP, watermarks, globalBlockCache, cacheCreationMutex),
		},
		{
			Namespace: EthNamespace,
			Service:   txAPI,
		},
		{
			Namespace: EthNamespace,
			Service:   NewStateAPI(tmClient, k, ctxProvider, ConnectionTypeHTTP, watermarks),
		},
		{
			Namespace: EthNamespace,
			Service:   NewInfoAPI(tmClient, k, ctxProvider, txConfigProvider, homeDir, config.MaxBlocksForLog, ConnectionTypeHTTP, txConfigProvider(LatestCtxHeight).TxDecoder(), watermarks),
		},
		{
			Namespace: EthNamespace,
			Service:   sendAPI,
		},
		{
			Namespace: EthNamespace,
			Service:   NewSimulationAPI(ctxProvider, k, beginBlockKeepers, txConfigProvider, tmClient, simulateConfig, app, antehandler, ConnectionTypeHTTP, globalBlockCache, cacheCreationMutex, watermarks),
		},
		{
			Namespace: "net",
			Service:   NewNetAPI(tmClient, k, ctxProvider, ConnectionTypeHTTP),
		},
		{
			Namespace: EthNamespace,
			Service: NewFilterAPI(
				tmClient,
				k,
				logCtxProvider,
				txConfigProvider,
				&FilterConfig{timeout: config.FilterTimeout, maxLog: config.MaxLogNoBlock, maxLogBytes: config.MaxLogBytes, maxBlock: config.MaxBlocksForLog, maxFilters: config.MaxFilters, maxBlockFilterHashes: config.MaxBlockFilterHashes, largeQueryRPS: config.LargeLogQueryRPS},
				ConnectionTypeHTTP,
				EthNamespace,
				dbReadSemaphore,
				globalBlockCache,
				cacheCreationMutex,
				globalLogSlicePool,
				watermarks,
				blockHeaderNotifier,
			),
		},
		{
			Namespace: SeiNamespace,
			Service:   NewAssociationAPI(tmClient, k, ctxProvider, ConnectionTypeHTTP, watermarks),
		},
		{
			Namespace: "txpool",
			Service:   NewTxPoolAPI(tmClient, k, ctxProvider, txConfigProvider, &TxPoolConfig{maxNumTxs: int(config.MaxTxPoolTxs)}, ConnectionTypeHTTP), //nolint:gosec
		},
		{
			Namespace: "web3",
			Service:   &Web3API{},
		},
		{
			Namespace: "debug",
			Service:   debugAPI,
		},
	}
	// debug_benchProgram: measurement-only, opt-in, never on a release line.
	if config.EnableBenchAPI {
		logger.Warn("Enabling debug_benchProgram (measurement-only endpoint; not for validators or shared nodes)")
		apis = append(apis, rpc.API{
			Namespace: "debug",
			Service:   NewBenchAPI(k, ctxProvider, config.MaxConcurrentBenchCalls, app),
		})
	}
	// Test API can only exist on non-live chain IDs.  These APIs instrument certain overrides.
	if config.EnableTestAPI && !evmCfg.IsLiveChainID(ctx) {
		logger.Info("Enabling Test EVM APIs")
		apis = append(apis, rpc.API{
			Namespace: "test",
			Service:   NewTestAPI(),
		})
	} else {
		logger.Info("Disabling Test EVM APIs", "liveChainID", evmCfg.IsLiveChainID(ctx), "enableTestAPI", config.EnableTestAPI)
	}

	httpConfig := HTTPConfig{
		CorsAllowedOrigins: strings.Split(config.CORSOrigins, ","),
		Vhosts:             []string{"*"},
		DenyList:           config.DenyList,
		SeiLegacyAllowlist: seiLegacyAllowlist,
	}
	httpConfig.batchItemLimit = config.BatchRequestLimit
	httpConfig.batchResponseSizeLimit = config.BatchResponseMaxSize
	httpConfig.maxRequestBodyBytes = config.MaxRequestBodyBytes
	httpConfig.maxConcurrentRequestBytes = config.MaxConcurrentRequestBytes
	httpConfig.bodyReadIdleTimeout = config.BodyReadIdleTimeout
	rateLimitRegistry, err := ratelimiter.New(config.RateLimiterConfig())
	if err != nil {
		return nil, fmt.Errorf("evm rate limiter: %w", err)
	}
	var rateLimitGate *ratelimiter.Gate
	if config.RateLimitingEnabled {
		maxBody := config.MaxRequestBodyBytes
		if maxBody <= 0 {
			maxBody = defaultMaxRequestBodyBytes
		}
		rateLimitGate = ratelimiter.NewGate(rateLimitRegistry, "evm", maxBody)
	}
	httpConfig.rateLimitGate = rateLimitGate
	if err := httpServer.EnableRPC(apis, httpConfig); err != nil {
		return nil, err
	}

	return httpServer, nil
}

func NewEVMWebSocketServer(
	config evmrpcconfig.Config,
	tmClient client.LocalClient,
	k *keeper.Keeper,
	beginBlockKeepers legacyabci.BeginBlockKeepers,
	app *baseapp.BaseApp,
	antehandler sdk.AnteHandler,
	ctxProvider func(int64) sdk.Context,
	logCtxProvider func(int64) sdk.Context,
	txConfigProvider func(int64) client.TxConfig,
	homeDir string,
	stateStore types.StateStore,
	autobahnEnabled bool,
	blockHeaderNotifier *BlockHeaderNotifier,
) (EVMServer, error) {
	if err := requireReceiptStoreForServing(k); err != nil {
		return nil, err
	}

	// Initialize global worker pool with configuration (metrics are embedded in pool)
	// This is idempotent - if HTTP server already initialized it, this is a no-op
	InitGlobalWorkerPool(config.WorkerPoolSize, config.WorkerQueueSize)

	// Initialize WebSocket tracker.
	stats.InitWSTracker(ctxProvider(LatestCtxHeight).Context(), config.RPCStatsInterval)

	httpServer := NewHTTPServer(rpc.HTTPTimeouts{
		ReadTimeout:       config.ReadTimeout,
		ReadHeaderTimeout: config.ReadHeaderTimeout,
		WriteTimeout:      config.WriteTimeout,
		IdleTimeout:       config.IdleTimeout,
	})
	writeTimeout := httpServer.timeouts.WriteTimeout
	methodTimeout := tmutils.Some(writeTimeout)
	deadlineCfg, err := config.DeadlineEnforcerConfig()
	if err != nil {
		return nil, err
	}
	InitGlobalDeadlineEnforcer(ratelimiter.NewDeadlineEnforcer(deadlineCfg))
	httpServer.SetMaxOpenConns(config.MaxOpenConnections)
	if err := httpServer.SetListenAddr(LocalAddress, config.WSPort); err != nil {
		return nil, err
	}
	simulateConfig := &SimulateConfig{
		GasCap:                       config.SimulationGasLimit,
		EVMTimeout:                   config.SimulationEVMTimeout,
		MaxConcurrentSimulationCalls: config.MaxConcurrentSimulationCalls,
		MaxEstimateGasCalls:          config.MaxEstimateGasCalls,
		MaxStateOverrideAccounts:     config.MaxStateOverrideAccounts,
		MaxStateOverrideSlots:        config.MaxStateOverrideSlots,
	}
	watermarks := NewWatermarkManager(tmClient, ctxProvider, stateStore, k.ReceiptStore())
	// DB semaphore aligned with worker count
	dbReadSemaphore := make(chan struct{}, GetGlobalWorkerPool().WorkerCount())
	globalBlockCache := NewBlockCache(3000)
	cacheCreationMutex := &sync.Mutex{}
	globalLogSlicePool := NewLogSlicePool()
	apis := []rpc.API{
		{
			Namespace: "echo",
			Service:   NewEchoAPI(),
		},
		{
			Namespace: EthNamespace,
			Service:   NewBlockAPI(tmClient, k, ctxProvider, txConfigProvider, ConnectionTypeWS, watermarks, globalBlockCache, cacheCreationMutex),
		},
		{
			Namespace: EthNamespace,
			Service:   NewTransactionAPI(tmClient, k, ctxProvider, txConfigProvider, homeDir, ConnectionTypeWS, methodTimeout, watermarks, globalBlockCache, cacheCreationMutex),
		},
		{
			Namespace: EthNamespace,
			Service:   NewStateAPI(tmClient, k, ctxProvider, ConnectionTypeWS, watermarks),
		},
		{
			Namespace: EthNamespace,
			Service:   NewInfoAPI(tmClient, k, ctxProvider, txConfigProvider, homeDir, config.MaxBlocksForLog, ConnectionTypeWS, txConfigProvider(LatestCtxHeight).TxDecoder(), watermarks),
		},
		{
			Namespace: EthNamespace,
			Service:   NewSendAPI(tmClient, txConfigProvider, NewSendConfig(config.Slow, config.EnableSimulation, autobahnEnabled), k, beginBlockKeepers, ctxProvider, homeDir, simulateConfig, app, antehandler, ConnectionTypeWS, methodTimeout, globalBlockCache, cacheCreationMutex, watermarks),
		},
		{
			Namespace: EthNamespace,
			Service:   NewSimulationAPI(ctxProvider, k, beginBlockKeepers, txConfigProvider, tmClient, simulateConfig, app, antehandler, ConnectionTypeWS, globalBlockCache, cacheCreationMutex, watermarks),
		},
		{
			Namespace: "net",
			Service:   NewNetAPI(tmClient, k, ctxProvider, ConnectionTypeWS),
		},
		{
			Namespace: EthNamespace,
			Service: NewSubscriptionAPI(tmClient, k, ctxProvider, &LogFetcher{
				tmClient:           tmClient,
				k:                  k,
				ctxProvider:        logCtxProvider,
				txConfigProvider:   txConfigProvider,
				dbReadSemaphore:    dbReadSemaphore,
				globalBlockCache:   globalBlockCache,
				cacheCreationMutex: cacheCreationMutex,
				globalLogSlicePool: globalLogSlicePool,
				watermarks:         watermarks,
			}, &SubscriptionConfig{subscriptionCapacity: 100, newHeadLimit: config.MaxSubscriptionsNewHead, logLimit: config.MaxSubscriptionsLogs}, &FilterConfig{timeout: config.FilterTimeout, maxLog: config.MaxLogNoBlock, maxLogBytes: config.MaxLogBytes, maxBlock: config.MaxBlocksForLog, maxFilters: config.MaxFilters, maxBlockFilterHashes: config.MaxBlockFilterHashes, largeQueryRPS: config.LargeLogQueryRPS}, ConnectionTypeWS, blockHeaderNotifier),
		},
		{
			Namespace: "web3",
			Service:   &Web3API{},
		},
	}

	wsConfig := WsConfig{Origins: strings.Split(config.WSOrigins, ",")}
	wsConfig.readLimit = config.MaxRequestBodyBytes
	wsConfig.maxConcurrentRequestBytes = config.MaxConcurrentRequestBytes
	wsConfig.wsAdmissionTimeout = config.WSAdmissionTimeout
	wsConfig.batchItemLimit = config.BatchRequestLimit
	wsConfig.batchResponseSizeLimit = config.BatchResponseMaxSize
	if err := httpServer.EnableWS(apis, wsConfig); err != nil {
		return nil, err
	}

	return httpServer, nil
}
