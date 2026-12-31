package config_test

import (
	"bytes"
	"testing"
	"text/template"
	"time"

	"github.com/sei-protocol/sei-chain/evmrpc/config"
	"github.com/spf13/viper"
	"github.com/stretchr/testify/require"
)

const maxFiltersForTest = uint64(100)
const maxBlockFilterHashesForTest = uint64(200)

type opts struct {
	httpEnabled                  interface{}
	httpPort                     interface{}
	wsEnabled                    interface{}
	wsPort                       interface{}
	readTimeout                  interface{}
	readHeaderTimeout            interface{}
	writeTimeout                 interface{}
	idleTimeout                  interface{}
	simulationGasLimit           interface{}
	simulationEVMTimeout         interface{}
	corsOrigins                  interface{}
	wsOrigins                    interface{}
	filterTimeout                interface{}
	maxFilters                   interface{}
	maxBlockFilterHashes         interface{}
	checkTxTimeout               interface{}
	maxTxPoolTxs                 interface{}
	slow                         interface{}
	enableSimulation             interface{}
	disableWatermark             interface{}
	denyList                     interface{}
	maxLogNoBlock                interface{}
	maxLogBytes                  interface{}
	maxBlocksForLog              interface{}
	maxEstimateGasCalls          interface{}
	maxSubscriptionsNewHead      interface{}
	maxSubscriptionsLogs         interface{}
	maxConcurrentTraceCalls      interface{}
	maxConcurrentSimulationCalls interface{}
	maxTraceLookbackBlocks       interface{}
	traceTimeout                 interface{}
	enableParallelizedBlockTrace interface{}
	rpcStatsInterval             interface{}
	workerPoolSize               interface{}
	workerQueueSize              interface{}
	ipRateLimitRPS               interface{}
	ipRateLimitBurst             interface{}
	rateLimitingEnabled          interface{}
	trustedProxyCIDRs            interface{}
	batchRequestLimit            interface{}
	batchResponseMaxSize         interface{}
	maxRequestBodyBytes          interface{}
	maxConcurrentRequestBytes    interface{}
	wsAdmissionTimeout           interface{}
	maxOpenConnections           interface{}
	bodyReadIdleTimeout          interface{}
	maxTraceStructLogBytes       interface{}
	traceAllowedTracers          interface{}
	traceAllowJSTracers          interface{}
	traceBakeTracers             interface{}
	maxStateOverrideAccounts     interface{}
	maxStateOverrideSlots        interface{}
	rpcDefaultTimeout            interface{}
	rpcMethodTimeouts            interface{}
	largeLogQueryRPS             interface{}
	traceReplayCheckEnabled      interface{}
}

func (o *opts) Get(k string) interface{} {
	if k == "evm.http_enabled" {
		return o.httpEnabled
	}
	if k == "evm.http_port" {
		return o.httpPort
	}
	if k == "evm.ws_enabled" {
		return o.wsEnabled
	}
	if k == "evm.ws_port" {
		return o.wsPort
	}
	if k == "evm.read_timeout" {
		return o.readTimeout
	}
	if k == "evm.read_header_timeout" {
		return o.readHeaderTimeout
	}
	if k == "evm.write_timeout" {
		return o.writeTimeout
	}
	if k == "evm.idle_timeout" {
		return o.idleTimeout
	}
	if k == "evm.simulation_gas_limit" {
		return o.simulationGasLimit
	}
	if k == "evm.simulation_evm_timeout" {
		return o.simulationEVMTimeout
	}
	if k == "evm.cors_origins" {
		return o.corsOrigins
	}
	if k == "evm.ws_origins" {
		return o.wsOrigins
	}
	if k == "evm.filter_timeout" {
		return o.filterTimeout
	}
	if k == "evm.max_filters" {
		return o.maxFilters
	}
	if k == "evm.max_block_filter_hashes" {
		return o.maxBlockFilterHashes
	}
	if k == "evm.checktx_timeout" {
		return o.checkTxTimeout
	}
	if k == "evm.max_tx_pool_txs" {
		return o.maxTxPoolTxs
	}
	if k == "evm.slow" {
		return o.slow
	}
	if k == "evm.enable_simulation" {
		return o.enableSimulation
	}
	if k == "evm.disable_watermark" {
		return o.disableWatermark
	}
	if k == "evm.deny_list" {
		return o.denyList
	}
	if k == "evm.max_log_no_block" {
		return o.maxLogNoBlock
	}
	if k == "evm.max_log_bytes" {
		return o.maxLogBytes
	}
	if k == "evm.max_blocks_for_log" {
		return o.maxBlocksForLog
	}
	if k == "evm.large_log_query_rps" {
		return o.largeLogQueryRPS
	}
	if k == "evm.max_estimate_gas_calls" {
		return o.maxEstimateGasCalls
	}
	if k == "evm.max_subscriptions_new_head" {
		return o.maxSubscriptionsNewHead
	}
	if k == "evm.max_subscriptions_logs" {
		return o.maxSubscriptionsLogs
	}
	if k == "evm.max_concurrent_trace_calls" {
		return o.maxConcurrentTraceCalls
	}
	if k == "evm.max_concurrent_simulation_calls" {
		return o.maxConcurrentSimulationCalls
	}
	if k == "evm.max_trace_lookback_blocks" {
		return o.maxTraceLookbackBlocks
	}
	if k == "evm.trace_timeout" {
		return o.traceTimeout
	}
	if k == "evm.enable_parallelized_block_trace" {
		return o.enableParallelizedBlockTrace
	}
	if k == "evm.trace_replay_check_enabled" {
		return o.traceReplayCheckEnabled
	}
	if k == "evm.rpc_stats_interval" {
		return o.rpcStatsInterval
	}
	if k == "evm.worker_pool_size" {
		return o.workerPoolSize
	}
	if k == "evm.worker_queue_size" {
		return o.workerQueueSize
	}
	if k == "evm.enabled_legacy_sei_apis" {
		return nil
	}
	if k == "evm.trace_bake_tracers" {
		return o.traceBakeTracers
	}
	if k == "evm.trace_bake_enabled" ||
		k == "evm.trace_bake_workers" ||
		k == "evm.trace_bake_queue_size" ||
		k == "evm.trace_bake_window_blocks" ||
		k == "evm.trace_bake_use_snapshot" ||
		k == "evm.trace_bake_snapshot_window" {
		return nil
	}
	if k == "evm.ip_rate_limit_rps" {
		return o.ipRateLimitRPS
	}
	if k == "evm.ip_rate_limit_burst" {
		return o.ipRateLimitBurst
	}
	if k == "evm.rate_limiting_enabled" {
		return o.rateLimitingEnabled
	}
	if k == "evm.trusted_proxy_cidrs" {
		return o.trustedProxyCIDRs
	}
	if k == "evm.batch_request_limit" {
		return o.batchRequestLimit
	}
	if k == "evm.batch_response_max_size" {
		return o.batchResponseMaxSize
	}
	if k == "evm.max_request_body_bytes" {
		return o.maxRequestBodyBytes
	}
	if k == "evm.max_concurrent_request_bytes" {
		return o.maxConcurrentRequestBytes
	}
	if k == "evm.ws_admission_timeout" {
		return o.wsAdmissionTimeout
	}
	if k == "evm.max_open_connections" {
		return o.maxOpenConnections
	}
	if k == "evm.body_read_idle_timeout" {
		return o.bodyReadIdleTimeout
	}
	if k == "evm.max_trace_struct_log_bytes" {
		return o.maxTraceStructLogBytes
	}
	if k == "evm.trace_allowed_tracers" {
		return o.traceAllowedTracers
	}
	if k == "evm.trace_allow_js_tracers" {
		return o.traceAllowJSTracers
	}
	if k == "evm.max_state_override_accounts" {
		return o.maxStateOverrideAccounts
	}
	if k == "evm.max_state_override_slots" {
		return o.maxStateOverrideSlots
	}
	if k == "evm.rpc_default_timeout" {
		return o.rpcDefaultTimeout
	}
	if k == "evm.rpc_method_timeouts" {
		return o.rpcMethodTimeouts
	}
	panic("unknown key")
}

// getDefaultOpts returns a valid opts struct with all required fields set
func getDefaultOpts() opts {
	return opts{
		true,
		1,
		true,
		2,
		time.Duration(5),
		time.Duration(5),
		time.Duration(5),
		time.Duration(5),
		uint64(10),
		time.Duration(60),
		"",
		"",
		time.Duration(5),
		maxFiltersForTest,
		maxBlockFilterHashesForTest,
		time.Duration(5),
		1000,
		false,
		true,
		false,
		make([]string, 0),
		20000,
		int64(64 << 20),
		1000,
		100,
		10000,
		1000,
		uint64(10),
		uint64(10),
		int64(100),
		30 * time.Second,
		false,
		10 * time.Second,
		32,
		1000,
		200.0,
		1000,
		nil,
		nil,
		1000,
		25 * 1000 * 1000,
		int64(5 * 1024 * 1024),
		int64(128 * 1024 * 1024),
		30 * time.Second,
		2000,
		10 * time.Second,
		uint64(256 * 1024 * 1024),
		[]string{"callTracer", "prestateTracer"},
		false,
		nil,
		7,
		9,
		30 * time.Second,
		[]string{"eth_estimateGasAfterCalls=5m"},
		45,
		false,
	}
}

func TestReadConfig(t *testing.T) {
	goodOpts := getDefaultOpts()
	cfg, err := config.ReadConfig(&goodOpts)
	require.Nil(t, err)
	require.False(t, cfg.EnableParallelizedBlockTrace)
	require.True(t, cfg.EnableSimulation)
	require.Equal(t, maxFiltersForTest, cfg.MaxFilters)
	require.Equal(t, maxBlockFilterHashesForTest, cfg.MaxBlockFilterHashes)
	// Round-trip: an explicitly-supplied value overrides the default.
	require.Equal(t, uint64(256*1024*1024), cfg.MaxTraceStructLogBytes)
	require.Equal(t, []string{"callTracer", "prestateTracer"}, cfg.TraceAllowedTracers)
	require.False(t, cfg.TraceAllowJSTracers)
	// The shipped default (used when the operator supplies no value).
	require.Equal(t, uint64(32*1024*1024), config.DefaultConfig.MaxTraceStructLogBytes)
	// State override caps: round-trip the supplied values, and assert shipped defaults.
	require.Equal(t, 7, cfg.MaxStateOverrideAccounts)
	require.Equal(t, 9, cfg.MaxStateOverrideSlots)
	require.Equal(t, 100, config.DefaultConfig.MaxStateOverrideAccounts)
	require.Equal(t, 1000, config.DefaultConfig.MaxStateOverrideSlots)
	require.True(t, config.DefaultConfig.EnableSimulation)
	badOpts := goodOpts
	badOpts.httpEnabled = "bad"
	_, err = config.ReadConfig(&badOpts)
	require.NotNil(t, err)
	badOpts = goodOpts
	badOpts.httpPort = "bad"
	_, err = config.ReadConfig(&badOpts)
	require.NotNil(t, err)
	badOpts = goodOpts
	badOpts.wsEnabled = "bad"
	_, err = config.ReadConfig(&badOpts)
	require.NotNil(t, err)
	badOpts = goodOpts
	badOpts.wsPort = "bad"
	_, err = config.ReadConfig(&badOpts)
	require.NotNil(t, err)
	badOpts = goodOpts
	badOpts.readTimeout = "bad"
	_, err = config.ReadConfig(&badOpts)
	require.NotNil(t, err)
	badOpts = goodOpts
	badOpts.readHeaderTimeout = "bad"
	_, err = config.ReadConfig(&badOpts)
	require.NotNil(t, err)
	badOpts = goodOpts
	badOpts.writeTimeout = "bad"
	_, err = config.ReadConfig(&badOpts)
	require.NotNil(t, err)
	badOpts = goodOpts
	badOpts.idleTimeout = "bad"
	_, err = config.ReadConfig(&badOpts)
	require.NotNil(t, err)
	badOpts = goodOpts
	badOpts.filterTimeout = "bad"
	_, err = config.ReadConfig(&badOpts)
	require.NotNil(t, err)
	badOpts = goodOpts
	badOpts.maxFilters = "bad"
	_, err = config.ReadConfig(&badOpts)
	require.NotNil(t, err)
	badOpts = goodOpts
	badOpts.maxBlockFilterHashes = "bad"
	_, err = config.ReadConfig(&badOpts)
	require.NotNil(t, err)
	badOpts = goodOpts
	badOpts.simulationGasLimit = "bad"
	_, err = config.ReadConfig(&badOpts)
	require.NotNil(t, err)
	badOpts = goodOpts
	badOpts.simulationEVMTimeout = "bad"
	_, err = config.ReadConfig(&badOpts)
	require.NotNil(t, err)
	badOpts = goodOpts
	badOpts.corsOrigins = map[string]interface{}{}
	_, err = config.ReadConfig(&badOpts)
	require.NotNil(t, err)
	badOpts = goodOpts
	badOpts.wsOrigins = map[string]interface{}{}
	_, err = config.ReadConfig(&badOpts)
	require.NotNil(t, err)
	badOpts = goodOpts
	badOpts.checkTxTimeout = "bad"
	_, err = config.ReadConfig(&badOpts)
	require.NotNil(t, err)
	badOpts = goodOpts
	badOpts.maxTxPoolTxs = "bad"
	_, err = config.ReadConfig(&badOpts)
	require.NotNil(t, err)
	badOpts = goodOpts
	badOpts.slow = "bad"
	_, err = config.ReadConfig(&badOpts)
	require.NotNil(t, err)
	badOpts = goodOpts
	badOpts.enableSimulation = "bad"
	_, err = config.ReadConfig(&badOpts)
	require.NotNil(t, err)
	badOpts = goodOpts
	badOpts.denyList = map[string]interface{}{}
	_, err = config.ReadConfig(&badOpts)
	require.NotNil(t, err)

	// Test bad types for new trace config options
	badOpts = goodOpts
	badOpts.maxConcurrentTraceCalls = "bad"
	_, err = config.ReadConfig(&badOpts)
	require.NotNil(t, err)

	// Test bad types for new trace config options
	badOpts = goodOpts
	badOpts.maxConcurrentSimulationCalls = "bad"
	_, err = config.ReadConfig(&badOpts)
	require.NotNil(t, err)

	badOpts = goodOpts
	badOpts.maxTraceLookbackBlocks = "bad"
	_, err = config.ReadConfig(&badOpts)
	require.NotNil(t, err)

	badOpts = goodOpts
	badOpts.traceTimeout = "bad"
	_, err = config.ReadConfig(&badOpts)
	require.NotNil(t, err)

	badOpts = goodOpts
	badOpts.enableParallelizedBlockTrace = "bad"
	_, err = config.ReadConfig(&badOpts)
	require.NotNil(t, err)

	badOpts = goodOpts
	badOpts.traceReplayCheckEnabled = "bad"
	_, err = config.ReadConfig(&badOpts)
	require.NotNil(t, err)

	badOpts = goodOpts
	badOpts.maxTraceStructLogBytes = "bad"
	_, err = config.ReadConfig(&badOpts)
	require.NotNil(t, err)

	badOpts = goodOpts
	badOpts.traceAllowedTracers = map[string]interface{}{}
	_, err = config.ReadConfig(&badOpts)
	require.NotNil(t, err)

	badOpts = goodOpts
	badOpts.traceAllowedTracers = []string{"callTracer", "function() { return {}; }"}
	_, err = config.ReadConfig(&badOpts)
	require.NotNil(t, err)

	badOpts = goodOpts
	badOpts.traceAllowJSTracers = "bad"
	_, err = config.ReadConfig(&badOpts)
	require.NotNil(t, err)

	badOpts = goodOpts
	badOpts.maxStateOverrideAccounts = "bad"
	_, err = config.ReadConfig(&badOpts)
	require.NotNil(t, err)

	badOpts = goodOpts
	badOpts.maxStateOverrideSlots = "bad"
	_, err = config.ReadConfig(&badOpts)
	require.NotNil(t, err)

	// Test bad types for worker pool config
	badOpts = goodOpts
	badOpts.workerPoolSize = "bad"
	_, err = config.ReadConfig(&badOpts)
	require.NotNil(t, err)

	badOpts = goodOpts
	badOpts.workerQueueSize = "bad"
	_, err = config.ReadConfig(&badOpts)
	require.NotNil(t, err)

	// Test bad types for rate limit config
	badOpts = goodOpts
	badOpts.ipRateLimitRPS = "bad"
	_, err = config.ReadConfig(&badOpts)
	require.NotNil(t, err)

	badOpts = goodOpts
	badOpts.ipRateLimitBurst = "bad"
	_, err = config.ReadConfig(&badOpts)
	require.NotNil(t, err)

	// Test bad types for batch limit config
	badOpts = goodOpts
	badOpts.batchRequestLimit = "bad"
	_, err = config.ReadConfig(&badOpts)
	require.NotNil(t, err)

	badOpts = goodOpts
	badOpts.batchResponseMaxSize = "bad"
	_, err = config.ReadConfig(&badOpts)
	require.NotNil(t, err)

}

// Test worker pool configuration values
func TestReadConfigWorkerPool(t *testing.T) {
	tests := []struct {
		name            string
		workerPoolSize  interface{}
		workerQueueSize interface{}
		expectedWorkers int
		expectedQueue   int
	}{
		{
			name:            "custom values",
			workerPoolSize:  32,
			workerQueueSize: 1000,
			expectedWorkers: 32,
			expectedQueue:   1000,
		},
		{
			name:            "zero values (use defaults)",
			workerPoolSize:  0,
			workerQueueSize: 0,
			expectedWorkers: 0,
			expectedQueue:   0,
		},
		{
			name:            "only worker size",
			workerPoolSize:  48,
			workerQueueSize: 0,
			expectedWorkers: 48,
			expectedQueue:   0,
		},
		{
			name:            "only queue size",
			workerPoolSize:  0,
			workerQueueSize: 2000,
			expectedWorkers: 0,
			expectedQueue:   2000,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			opts := getDefaultOpts()
			// Only set the fields we're testing
			opts.workerPoolSize = tt.workerPoolSize
			opts.workerQueueSize = tt.workerQueueSize

			cfg, err := config.ReadConfig(&opts)
			require.Nil(t, err)

			require.Equal(t, tt.expectedWorkers, cfg.WorkerPoolSize,
				"WorkerPoolSize mismatch")
			require.Equal(t, tt.expectedQueue, cfg.WorkerQueueSize,
				"WorkerQueueSize mismatch")
		})
	}
}

func TestReadConfigBatchLimits(t *testing.T) {
	// Defaults flow through when not overridden.
	cfg, err := config.ReadConfig(&opts{})
	require.NoError(t, err)
	require.Equal(t, config.DefaultConfig.BatchRequestLimit, cfg.BatchRequestLimit)
	require.Equal(t, config.DefaultConfig.BatchResponseMaxSize, cfg.BatchResponseMaxSize)

	// Custom values (including 0 to disable) flow through.
	o := getDefaultOpts()
	o.batchRequestLimit = 50
	o.batchResponseMaxSize = 0
	cfg, err = config.ReadConfig(&o)
	require.NoError(t, err)
	require.Equal(t, 50, cfg.BatchRequestLimit)
	require.Equal(t, 0, cfg.BatchResponseMaxSize)
}

func TestReadConfigRequestSizeLimits(t *testing.T) {
	// Defaults flow through when not overridden.
	cfg, err := config.ReadConfig(&opts{})
	require.NoError(t, err)
	require.Equal(t, config.DefaultConfig.MaxRequestBodyBytes, cfg.MaxRequestBodyBytes)
	require.Equal(t, config.DefaultConfig.MaxConcurrentRequestBytes, cfg.MaxConcurrentRequestBytes)
	require.Equal(t, config.DefaultConfig.WSAdmissionTimeout, cfg.WSAdmissionTimeout)

	// Custom values (including 0 to use default / disable) flow through.
	o := getDefaultOpts()
	o.maxRequestBodyBytes = int64(1024)
	o.maxConcurrentRequestBytes = int64(0)
	o.wsAdmissionTimeout = 10 * time.Second
	cfg, err = config.ReadConfig(&o)
	require.NoError(t, err)
	require.Equal(t, int64(1024), cfg.MaxRequestBodyBytes)
	require.Equal(t, int64(0), cfg.MaxConcurrentRequestBytes)
	require.Equal(t, 10*time.Second, cfg.WSAdmissionTimeout)
}

func TestReadConfigMaxOpenConnections(t *testing.T) {
	// Default flows through when not overridden.
	cfg, err := config.ReadConfig(&opts{})
	require.NoError(t, err)
	require.Equal(t, config.DefaultConfig.MaxOpenConnections, cfg.MaxOpenConnections)

	// Custom value (including 0 to disable) flows through.
	o := getDefaultOpts()
	o.maxOpenConnections = 0
	cfg, err = config.ReadConfig(&o)
	require.NoError(t, err)
	require.Equal(t, 0, cfg.MaxOpenConnections)

	o.maxOpenConnections = 500
	cfg, err = config.ReadConfig(&o)
	require.NoError(t, err)
	require.Equal(t, 500, cfg.MaxOpenConnections)

	// A negative value is rejected rather than silently disabling the limit.
	o.maxOpenConnections = -1
	_, err = config.ReadConfig(&o)
	require.Error(t, err)
}

func TestReadConfigDeadlineEnforcer(t *testing.T) {
	// Defaults flow through when not overridden.
	cfg, err := config.ReadConfig(&opts{})
	require.NoError(t, err)
	require.Equal(t, config.DefaultConfig.RPCDefaultTimeout, cfg.RPCDefaultTimeout)
	require.Equal(t, config.DefaultConfig.RPCMethodTimeouts, cfg.RPCMethodTimeouts)

	o := getDefaultOpts()
	o.rpcDefaultTimeout = 10 * time.Second
	o.rpcMethodTimeouts = []string{"eth_call=1m"}
	cfg, err = config.ReadConfig(&o)
	require.NoError(t, err)
	require.Equal(t, 10*time.Second, cfg.RPCDefaultTimeout)
	require.Equal(t, []string{"eth_call=1m"}, cfg.RPCMethodTimeouts)

	methodTimeouts, prefixTimeouts, err := config.ParseMethodTimeouts(cfg.RPCMethodTimeouts)
	require.NoError(t, err)
	require.Equal(t, time.Minute, methodTimeouts["eth_call"])
	require.Empty(t, prefixTimeouts)

	deadlineCfg, err := cfg.DeadlineEnforcerConfig()
	require.NoError(t, err)
	require.Equal(t, 10*time.Second, deadlineCfg.Default)
	require.Equal(t, time.Minute, deadlineCfg.Overrides["eth_call"])

	badOpts := o
	badOpts.rpcDefaultTimeout = "bad"
	_, err = config.ReadConfig(&badOpts)
	require.Error(t, err)

	badOpts = o
	badOpts.rpcMethodTimeouts = []string{"not-formatted-as-method-and-duration"}
	_, err = config.ReadConfig(&badOpts)
	require.Error(t, err)

	badOpts = o
	badOpts.rpcMethodTimeouts = []string{"eth_call=not-a-duration"}
	_, err = config.ReadConfig(&badOpts)
	require.Error(t, err)

	badOpts = o
	badOpts.rpcDefaultTimeout = -time.Second
	_, err = config.ReadConfig(&badOpts)
	require.ErrorContains(t, err, "evm.rpc_default_timeout must be >= 0")

	badOpts = o
	badOpts.rpcMethodTimeouts = []string{"eth_call=-1s"}
	_, err = config.ReadConfig(&badOpts)
	require.ErrorContains(t, err, `"eth_call=-1s" duration must be >= 0`)

	zeroOpts := o
	zeroOpts.rpcDefaultTimeout = time.Duration(0)
	zeroOpts.rpcMethodTimeouts = []string{"eth_call=0"}
	_, err = config.ReadConfig(&zeroOpts)
	require.NoError(t, err)
}

func TestParseMethodTimeoutsWildcard(t *testing.T) {
	exact, prefixes, err := config.ParseMethodTimeouts([]string{"eth_call=1m", "debug_trace*=0"})
	require.NoError(t, err)
	require.Equal(t, time.Minute, exact["eth_call"])
	require.NotContains(t, exact, "debug_trace*")
	require.Contains(t, prefixes, "debug_trace")
	require.Zero(t, prefixes["debug_trace"])

	_, _, err = config.ParseMethodTimeouts([]string{"*=0"})
	require.Error(t, err, "a wildcard with an empty prefix is rejected")

	_, _, err = config.ParseMethodTimeouts([]string{"debug_*trace*=0"})
	require.Error(t, err, "more than one \"*\" is rejected")

	_, _, err = config.ParseMethodTimeouts([]string{"debug_*trace=0"})
	require.Error(t, err, "\"*\" only supported as a trailing wildcard")
}

func TestDeadlineEnforcerConfigPreservesMethodOverrides(t *testing.T) {
	cfg, err := config.ReadConfig(&opts{})
	require.NoError(t, err)

	deadlineCfg, err := cfg.DeadlineEnforcerConfig()
	require.NoError(t, err)
	require.Equal(t, time.Minute, deadlineCfg.Overrides["eth_call"])
	require.Equal(t, time.Minute, deadlineCfg.Overrides["eth_estimateGas"])
	require.Equal(t, time.Minute, deadlineCfg.Overrides["eth_createAccessList"])
	require.Equal(t, 5*time.Minute, deadlineCfg.Overrides["eth_estimateGasAfterCalls"])

	// Methods that already carry their own deadline remain exempt even though
	// the operator-provided list replaces RPCMethodTimeouts.
	cfg.RPCMethodTimeouts = []string{"eth_call=90s"}
	deadlineCfg, err = cfg.DeadlineEnforcerConfig()
	require.NoError(t, err)
	require.Equal(t, 90*time.Second, deadlineCfg.Overrides["eth_call"])
	require.Contains(t, deadlineCfg.Overrides, "eth_sendRawTransaction")
	require.Zero(t, deadlineCfg.Overrides["eth_sendRawTransaction"])
	require.Contains(t, deadlineCfg.Overrides, "eth_sendTransaction")
	require.Zero(t, deadlineCfg.Overrides["eth_sendTransaction"])
	require.Contains(t, deadlineCfg.Overrides, "eth_getTransactionCount")
	require.Zero(t, deadlineCfg.Overrides["eth_getTransactionCount"])
	require.Contains(t, deadlineCfg.PrefixOverrides, "debug_trace")
	require.Zero(t, deadlineCfg.PrefixOverrides["debug_trace"])

	// Simulation dispatch deadlines track the handler's configured timeout,
	// while an explicit per-method override still takes precedence.
	cfg.SimulationEVMTimeout = 2 * time.Minute
	deadlineCfg, err = cfg.DeadlineEnforcerConfig()
	require.NoError(t, err)
	require.Equal(t, 90*time.Second, deadlineCfg.Overrides["eth_call"])
	require.Equal(t, 2*time.Minute, deadlineCfg.Overrides["eth_estimateGas"])
	require.Equal(t, 2*time.Minute, deadlineCfg.Overrides["eth_createAccessList"])

	cfg.RPCDefaultTimeout = -time.Second
	_, err = cfg.DeadlineEnforcerConfig()
	require.ErrorContains(t, err, "evm.rpc_default_timeout must be >= 0")
}

func TestReadConfigEnableParallelizedBlockTrace(t *testing.T) {
	opts := getDefaultOpts()
	opts.enableParallelizedBlockTrace = true

	cfg, err := config.ReadConfig(&opts)
	require.NoError(t, err)
	require.True(t, cfg.EnableParallelizedBlockTrace)
}

func TestReadConfigTraceReplayCheckEnabled(t *testing.T) {
	require.False(t, config.DefaultConfig.TraceReplayCheckEnabled)

	cfg, err := config.ReadConfig(&opts{})
	require.NoError(t, err)
	require.False(t, cfg.TraceReplayCheckEnabled, "an absent key must leave the check off")

	opts := getDefaultOpts()
	opts.traceReplayCheckEnabled = true
	cfg, err = config.ReadConfig(&opts)
	require.NoError(t, err)
	require.True(t, cfg.TraceReplayCheckEnabled)
}

// TestTemplateTraceReplayCheckEnabled holds the key app.toml ships to the key ReadConfig reads.
func TestTemplateTraceReplayCheckEnabled(t *testing.T) {
	tmpl, err := template.New("evm").Parse(config.ConfigTemplate)
	require.NoError(t, err)

	for _, enabled := range []bool{false, true} {
		cfg := config.DefaultConfig
		cfg.TraceReplayCheckEnabled = enabled
		var rendered bytes.Buffer
		require.NoError(t, tmpl.Execute(&rendered, struct{ EVM config.Config }{cfg}))

		v := viper.New()
		v.SetConfigType("toml")
		require.NoError(t, v.ReadConfig(&rendered))
		require.Equal(t, enabled, v.GetBool("evm.trace_replay_check_enabled"))
		read, err := config.ReadConfig(v)
		require.NoError(t, err)
		require.Equal(t, enabled, read.TraceReplayCheckEnabled)
	}
}

func TestReadConfigTraceAllowedTracers(t *testing.T) {
	cfg, err := config.ReadConfig(&opts{})
	require.NoError(t, err)
	require.Equal(t, config.DefaultTraceAllowedTracers(), cfg.TraceAllowedTracers)

	opts := getDefaultOpts()
	opts.traceAllowedTracers = []string{
		"callTracer",
		"callTracer",
		"  flatCallTracer  ",
	}
	cfg, err = config.ReadConfig(&opts)
	require.NoError(t, err)
	require.Equal(t, []string{"callTracer", "flatCallTracer"}, cfg.TraceAllowedTracers)

	opts.traceAllowedTracers = []string{"callTracer", ""}
	_, err = config.ReadConfig(&opts)
	require.Error(t, err)

	opts.traceAllowedTracers = []string{"callTracer", "badTracer"}
	_, err = config.ReadConfig(&opts)
	require.Error(t, err)

	opts.traceAllowedTracers = []string{"callTracer", "function() { return {}; }"}
	opts.traceAllowJSTracers = true
	_, err = config.ReadConfig(&opts)
	require.Error(t, err, "trace_allowed_tracers remains native-only even when JS tracers are allowed")

	opts.traceAllowedTracers = []string{"callTracer"}
	opts.traceAllowJSTracers = true
	cfg, err = config.ReadConfig(&opts)
	require.NoError(t, err)
	require.True(t, cfg.TraceAllowJSTracers)
}

func TestReadConfigTraceBakeTracers(t *testing.T) {
	cfg, err := config.ReadConfig(&opts{})
	require.NoError(t, err)
	require.Equal(t, []string{"callTracer"}, cfg.TraceBakeTracers)

	o := getDefaultOpts()
	o.traceBakeTracers = []string{"prestateTracer", "  callTracer  ", "prestateTracer"}
	cfg, err = config.ReadConfig(&o)
	require.NoError(t, err)
	require.Equal(t, []string{"prestateTracer", "callTracer"}, cfg.TraceBakeTracers)

	o.traceBakeTracers = []string{"callTracer", "badTracer"}
	_, err = config.ReadConfig(&o)
	require.Error(t, err)

	// A JS-looking name must fail at startup rather than being evaluated as
	// JS source by the baker on every committed block.
	o.traceBakeTracers = []string{"function() { return {}; }"}
	_, err = config.ReadConfig(&o)
	require.Error(t, err)
}

func TestReadConfigMaxSubscriptionsLogs(t *testing.T) {
	opts := getDefaultOpts()
	opts.maxSubscriptionsLogs = uint64(42)
	cfg, err := config.ReadConfig(&opts)
	require.NoError(t, err)
	require.Equal(t, uint64(42), cfg.MaxSubscriptionsLogs)

	// A non-numeric value is rejected.
	opts.maxSubscriptionsLogs = "bad"
	_, err = config.ReadConfig(&opts)
	require.Error(t, err)
}

func TestReadConfigLargeLogQueryRPS(t *testing.T) {
	cfg, err := config.ReadConfig(&opts{})
	require.NoError(t, err)
	require.Equal(t, 30, cfg.LargeLogQueryRPS)

	o := getDefaultOpts()
	cfg, err = config.ReadConfig(&o)
	require.NoError(t, err)
	require.Equal(t, 45, cfg.LargeLogQueryRPS)

	o.largeLogQueryRPS = 0
	cfg, err = config.ReadConfig(&o)
	require.NoError(t, err)
	require.Zero(t, cfg.LargeLogQueryRPS)

	o.largeLogQueryRPS = -1
	_, err = config.ReadConfig(&o)
	require.ErrorContains(t, err, "evm.large_log_query_rps must be >= 0")
}

func TestReadConfigFilterLimits(t *testing.T) {
	cfg, err := config.ReadConfig(&opts{})
	require.NoError(t, err)
	require.Equal(t, uint64(1000), cfg.MaxFilters)
	require.Equal(t, uint64(1000), cfg.MaxBlockFilterHashes)

	o := getDefaultOpts()
	o.maxFilters = uint64(25)
	o.maxBlockFilterHashes = uint64(50)
	cfg, err = config.ReadConfig(&o)
	require.NoError(t, err)
	require.Equal(t, uint64(25), cfg.MaxFilters)
	require.Equal(t, uint64(50), cfg.MaxBlockFilterHashes)

	o.maxFilters = uint64(0)
	_, err = config.ReadConfig(&o)
	require.Error(t, err)

	o = getDefaultOpts()
	o.maxBlockFilterHashes = uint64(0)
	_, err = config.ReadConfig(&o)
	require.Error(t, err)
}

func TestReadConfigRateLimiting(t *testing.T) {
	cfg, err := config.ReadConfig(&opts{})
	require.NoError(t, err)
	require.True(t, cfg.RateLimitingEnabled)
	require.Nil(t, cfg.TrustedProxyCIDRs)
	require.Equal(t, config.DefaultConfig.IPRateLimitRPS, cfg.IPRateLimitRPS)
	require.Equal(t, config.DefaultConfig.IPRateLimitBurst, cfg.IPRateLimitBurst)
	require.GreaterOrEqual(t, cfg.IPRateLimitBurst, cfg.BatchRequestLimit)
	require.Equal(t, float64(200), cfg.IPRateLimitRPS)
	require.Equal(t, 200, cfg.IPRateLimitBurst)
	require.Equal(t, 100, cfg.BatchRequestLimit)

	o := getDefaultOpts()
	o.rateLimitingEnabled = false
	o.trustedProxyCIDRs = []string{"10.0.0.0/8", "203.0.113.0/24"}
	cfg, err = config.ReadConfig(&o)
	require.NoError(t, err)
	require.False(t, cfg.RateLimitingEnabled)
	require.Equal(t, []string{"10.0.0.0/8", "203.0.113.0/24"}, cfg.TrustedProxyCIDRs)

	rlCfg := cfg.RateLimiterConfig()
	require.Equal(t, cfg.IPRateLimitRPS, rlCfg.RPS)
	require.Equal(t, cfg.IPRateLimitBurst, rlCfg.Burst)
	require.Equal(t, cfg.TrustedProxyCIDRs, rlCfg.TrustedProxyCIDRs)
}

func TestReadConfigRateLimitingBurstBelowBatchLimitRejected(t *testing.T) {
	// A burst below batch_request_limit would permanently reject full-size
	// batches (one token is charged per batch element), so ReadConfig refuses
	// it outright rather than letting an operator discover it in production.
	o := getDefaultOpts()
	o.rateLimitingEnabled = true
	o.ipRateLimitBurst = 400
	o.batchRequestLimit = 1000
	_, err := config.ReadConfig(&o)
	require.Error(t, err)

	// Equal burst and batch limit is allowed.
	o.ipRateLimitBurst = 1000
	_, err = config.ReadConfig(&o)
	require.NoError(t, err)

	// The check is skipped when rate limiting is disabled...
	o.rateLimitingEnabled = false
	o.ipRateLimitBurst = 400
	_, err = config.ReadConfig(&o)
	require.NoError(t, err)

	// ...when the token bucket itself is disabled (burst <= 0)...
	o.rateLimitingEnabled = true
	o.ipRateLimitBurst = 0
	_, err = config.ReadConfig(&o)
	require.NoError(t, err)

	// ...and when the batch limit is unbounded (batch_request_limit <= 0).
	o.ipRateLimitBurst = 400
	o.batchRequestLimit = 0
	_, err = config.ReadConfig(&o)
	require.NoError(t, err)
}

func TestReadConfigRateLimitingPreSwitchConfigRaisesBurst(t *testing.T) {
	// Shaped like an [evm] section written by a template that predates
	// rate_limiting_enabled and batch_request_limit.
	o := getDefaultOpts()
	o.rateLimitingEnabled = nil
	o.batchRequestLimit = nil
	o.ipRateLimitRPS = float64(200)
	o.ipRateLimitBurst = 400
	cfg, err := config.ReadConfig(&o)
	require.NoError(t, err)
	require.True(t, cfg.RateLimitingEnabled)
	require.Equal(t, config.DefaultConfig.BatchRequestLimit, cfg.BatchRequestLimit)
	require.Equal(t, 400, cfg.IPRateLimitBurst)

	// An explicit burst below the inherited batch limit is raised to it.
	o.ipRateLimitBurst = 50
	cfg, err = config.ReadConfig(&o)
	require.NoError(t, err)
	require.True(t, cfg.RateLimitingEnabled)
	require.Equal(t, cfg.BatchRequestLimit, cfg.IPRateLimitBurst)
}
