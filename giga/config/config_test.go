package config_test

import (
	"bytes"
	"testing"
	"text/template"
	"time"

	"github.com/spf13/viper"
	"github.com/stretchr/testify/require"

	evmrpcconfig "github.com/sei-protocol/sei-chain/evmrpc/config"
	gigaconfig "github.com/sei-protocol/sei-chain/giga/config"
	"github.com/sei-protocol/sei-chain/ratelimiter"
	seidbconfig "github.com/sei-protocol/sei-chain/sei-db/config"
	"github.com/sei-protocol/sei-chain/sei-db/db_engine/litt"
	"github.com/sei-protocol/sei-chain/sei-tendermint/autobahn/blockstore"
	"github.com/sei-protocol/sei-chain/testutil/configtest"
)

// TestReadConfigAbsentKeysKeepDefaults pins the section baseline: no [giga] section means the node
// runs what it ran before the section existed.
func TestReadConfigAbsentKeysKeepDefaults(t *testing.T) {
	cfg, err := gigaconfig.ReadConfig(configtest.AppOpts{})
	require.NoError(t, err, "an absent [giga] section must read cleanly")
	require.Equal(t, gigaconfig.DefaultConfig, cfg)
}

// TestDefaultsMatchTheStorageDefaults holds the section's storage defaults against the values
// sei-db builds when nothing configures it.
func TestDefaultsMatchTheStorageDefaults(t *testing.T) {
	gc := seidbconfig.DefaultStorageGarbageCollectorConfig()
	cp := seidbconfig.DefaultCheckpointConfig()
	s := gigaconfig.DefaultConfig.Storage
	require.True(t, s.Receipts)
	require.Equal(t, gc.RollbackWindow, s.RollbackWindow)
	require.Equal(t, gc.LookbackWindow, s.LookbackWindow)
	require.Equal(t, gc.PruneInterval, s.PruneInterval)
	require.Equal(t, cp.TimeInterval, s.CheckpointTimeInterval)
	require.Equal(t, cp.BlockInterval, s.CheckpointBlockInterval)
	require.Equal(t, blockstore.DefaultRetentionTime, s.BlockDBRetention)
	require.Equal(t, litt.DefaultConfigNoPaths().GCPeriod, s.BlockDBGCPeriod)
}

// TestRPCDefaultsMatchTheV2EVMRPC holds the [giga.rpc] limits to the v2 EVM RPC's defaults, so
// both RPCs refuse the same load out of the box.
func TestRPCDefaultsMatchTheV2EVMRPC(t *testing.T) {
	v2 := evmrpcconfig.DefaultConfig
	r := gigaconfig.DefaultConfig.RPC
	require.Equal(t, v2.MaxSubscriptionsNewHead, r.MaxSubscriptionsNewHead)
	require.Equal(t, v2.MaxSubscriptionsLogs, r.MaxSubscriptionsLogs)
	require.Equal(t, v2.MaxRequestBodyBytes, int64(r.MaxRequestBodyBytes))
	require.Equal(t, v2.MaxConcurrentRequestBytes, r.MaxConcurrentRequestBytes)
	require.Equal(t, v2.WSAdmissionTimeout, r.WSAdmissionTimeout)
	require.Equal(t, v2.BatchRequestLimit, r.BatchRequestLimit)
	require.Equal(t, v2.BatchResponseMaxSize, r.BatchResponseMaxSize)
	require.Equal(t, v2.MaxOpenConnections, r.MaxWSConnections)
	require.Equal(t, v2.MaxConcurrentTraceCalls, uint64(r.MaxConcurrentTraceCalls))
	require.Equal(t, v2.TraceTimeout, r.TraceTimeout)
	require.Equal(t, v2.MaxTraceStructLogBytes, uint64(r.MaxTraceStructLogBytes))
	require.Equal(t, v2.MaxStateOverrideAccounts, r.MaxStateOverrideAccounts)
	require.Equal(t, v2.MaxStateOverrideSlots, r.MaxStateOverrideSlots)
	require.Equal(t, uint64(100), r.MaxSubscriptionsPerConnection)
	require.Equal(t, v2.MaxEstimateGasCalls, r.MaxEstimateGasCalls)
	require.Equal(t, v2.FilterTimeout, r.FilterTimeout)
	require.Equal(t, v2.MaxFilters, r.MaxFilters)
	require.Equal(t, v2.MaxBlockFilterHashes, r.MaxBlockFilterHashes)
}

// TestRPCMethodDeadlinesMatchTheV2EVMRPC holds the default [giga.rpc] method deadlines to the ones
// the v2 EVM RPC applies out of the box.
func TestRPCMethodDeadlinesMatchTheV2EVMRPC(t *testing.T) {
	v2Cfg, err := evmrpcconfig.DefaultConfig.DeadlineEnforcerConfig()
	require.NoError(t, err)
	gigaCfg, err := gigaconfig.DefaultConfig.RPC.DeadlineConfig()
	require.NoError(t, err)
	v2, giga := ratelimiter.NewDeadlineEnforcer(v2Cfg), ratelimiter.NewDeadlineEnforcer(gigaCfg)
	for _, method := range []string{
		"eth_getBalance",
		"eth_getLogs",
		"eth_call",
		"eth_estimateGas",
		"eth_estimateGasAfterCalls",
		"eth_createAccessList",
		"debug_traceTransaction",
		"debug_traceBlockByNumber",
	} {
		require.Equal(t, v2.Deadline(method), giga.Deadline(method), method)
	}
}

// TestMethodTimeoutsApplyOverTheBuiltInDeadlines holds [giga.rpc] method_timeouts to changing only
// the deadlines its entries name.
func TestMethodTimeoutsApplyOverTheBuiltInDeadlines(t *testing.T) {
	cfg, err := gigaconfig.ReadConfig(configtest.AppOpts{
		"giga.rpc.default_timeout": "0s",
		"giga.rpc.method_timeouts": []string{"eth_getLogs=10s", "eth_call=2m", "eth_*=0"},
	})
	require.NoError(t, err)
	deadlines, err := cfg.RPC.DeadlineConfig()
	require.NoError(t, err)
	enforcer := ratelimiter.NewDeadlineEnforcer(deadlines)
	for method, want := range map[string]time.Duration{
		"eth_getLogs":               10 * time.Second,
		"eth_call":                  2 * time.Minute,
		"eth_estimateGas":           time.Minute,
		"eth_createAccessList":      time.Minute,
		"eth_estimateGasAfterCalls": 5 * time.Minute,
		"eth_getBalance":            0,
		"debug_traceTransaction":    0,
	} {
		require.Equal(t, want, enforcer.Deadline(method), method)
	}
}

// TestConfigTemplateRendersTheDefaults holds the app.toml template to the section: the rendered
// defaults read back as DefaultConfig.
func TestConfigTemplateRendersTheDefaults(t *testing.T) {
	tmpl := template.Must(template.New("giga").Parse(gigaconfig.ConfigTemplate))
	var rendered bytes.Buffer
	require.NoError(t, tmpl.Execute(&rendered, struct{ Giga gigaconfig.Config }{gigaconfig.DefaultConfig}))
	v := viper.New()
	v.SetConfigType("toml")
	require.NoError(t, v.ReadConfig(&rendered))
	cfg, err := gigaconfig.ReadConfig(v)
	require.NoError(t, err)
	require.Equal(t, gigaconfig.DefaultConfig, cfg)
}

// TestConfigTemplateRendersLookbackWindowOverrides holds that a set override, 0 and -1 included, reads back
// through the template, and an unset one stays unset.
func TestConfigTemplateRendersLookbackWindowOverrides(t *testing.T) {
	tmpl := template.Must(template.New("giga").Parse(gigaconfig.ConfigTemplate))
	want := gigaconfig.DefaultConfig
	want.Storage.ReceiptDBLookbackWindow = ptr(int64(50_000))
	want.Storage.StateWALLookbackWindow = ptr(int64(0))
	want.Storage.HistoricalStateLookbackWindow = ptr(int64(-1))
	var rendered bytes.Buffer
	require.NoError(t, tmpl.Execute(&rendered, struct{ Giga gigaconfig.Config }{want}))
	v := viper.New()
	v.SetConfigType("toml")
	require.NoError(t, v.ReadConfig(&rendered))
	cfg, err := gigaconfig.ReadConfig(v)
	require.NoError(t, err)
	require.Equal(t, want, cfg)
	require.Nil(t, cfg.Storage.BlockDBLookbackWindow)
}

// TestLookbackWindowOverridesAreIndependent holds each override to its own key: setting one leaves the
// others unset, and lookback_window unchanged.
func TestLookbackWindowOverridesAreIndependent(t *testing.T) {
	cfg, err := gigaconfig.ReadConfig(configtest.AppOpts{"giga.storage.receipt_db_lookback_window": "100"})
	require.NoError(t, err)
	require.Equal(t, ptr(int64(100)), cfg.Storage.ReceiptDBLookbackWindow)
	require.Nil(t, cfg.Storage.BlockDBLookbackWindow)
	require.Nil(t, cfg.Storage.StateWALLookbackWindow)
	require.Nil(t, cfg.Storage.HistoricalStateLookbackWindow)
	require.Nil(t, cfg.Storage.AppHashVaultLookbackWindow)
	require.Equal(t, gigaconfig.DefaultConfig.Storage.LookbackWindow, cfg.Storage.LookbackWindow)
}

func TestConfigTemplateRendersSkipUpgrades(t *testing.T) {
	tmpl := template.Must(template.New("giga").Parse(gigaconfig.ConfigTemplate))
	want := gigaconfig.DefaultConfig
	want.Execution.UnsafeSkipUpgrades = []uint64{100, 101}
	var rendered bytes.Buffer
	require.NoError(t, tmpl.Execute(&rendered, struct{ Giga gigaconfig.Config }{want}))
	v := viper.New()
	v.SetConfigType("toml")
	require.NoError(t, v.ReadConfig(&rendered))
	cfg, err := gigaconfig.ReadConfig(v)
	require.NoError(t, err)
	require.Equal(t, want, cfg)
}

func TestConfigTemplateRendersArchivePassword(t *testing.T) {
	tmpl := template.Must(template.New("giga").Parse(gigaconfig.ConfigTemplate))
	want := gigaconfig.DefaultConfig
	want.Archive.ClickHouseAddr = "ch:9000"
	want.Archive.Password = `p"a\ss#word`
	var rendered bytes.Buffer
	require.NoError(t, tmpl.Execute(&rendered, struct{ Giga gigaconfig.Config }{want}))
	v := viper.New()
	v.SetConfigType("toml")
	require.NoError(t, v.ReadConfig(&rendered))
	cfg, err := gigaconfig.ReadConfig(v)
	require.NoError(t, err)
	require.Equal(t, want, cfg)
}

func TestConfigTemplateRendersDataLake(t *testing.T) {
	tmpl := template.Must(template.New("giga").Parse(gigaconfig.ConfigTemplate))
	want := gigaconfig.DefaultConfig
	want.DataLake.Enabled = true
	want.DataLake.BucketURL = `r2://sei-lake?account_id=abc123&prefix=pa"ci\fic-1/`
	want.DataLake.StoreBlocks = false
	want.DataLake.StoreAppQCs = false
	want.DataLake.StoreStateChanges = true
	want.DataLake.StateChangesMaxValueBytes = 0
	var rendered bytes.Buffer
	require.NoError(t, tmpl.Execute(&rendered, struct{ Giga gigaconfig.Config }{want}))
	v := viper.New()
	v.SetConfigType("toml")
	require.NoError(t, v.ReadConfig(&rendered))
	cfg, err := gigaconfig.ReadConfig(v)
	require.NoError(t, err)
	require.Equal(t, want, cfg)
}

func TestReadConfigReadsEveryKey(t *testing.T) {
	cfg, err := gigaconfig.ReadConfig(configtest.AppOpts{
<<<<<<< HEAD
		"giga.storage.mode":                            "full",
		"giga.storage.receipts":                        "false",
		"giga.storage.rollback_window":                 "250",
		"giga.storage.lookback_window":                 "-1",
		"giga.storage.prune_interval":                  "90s",
		"giga.storage.checkpoint_time_interval":        "1h",
		"giga.storage.checkpoint_block_interval":       "5000",
		"giga.storage.block_db_retention":              "30s",
		"giga.storage.block_db_gc_period":              "5s",
		"giga.execution.min_gas_price":                 "7",
		"giga.execution.occ_workers":                   "3",
		"giga.execution.parse_workers":                 "2",
		"giga.execution.early_speculation_workers":     "5",
		"giga.execution.max_blocks_in_flight":          "4",
		"giga.execution.block_result_pool_size":        "4",
		"giga.execution.evm_rpc_port":                  "8600",
		"giga.execution.evm_ws_port":                   "8601",
		"giga.execution.gc_percent":                    "200",
		"giga.execution.unsafe_skip_upgrades":          []int{100, 101},
		"giga.rpc.max_subscriptions_new_head":          "20",
		"giga.rpc.max_subscriptions_logs":              "15",
		"giga.rpc.max_subscriptions_per_connection":    "5",
		"giga.rpc.max_request_body_bytes":              "2048",
		"giga.rpc.max_concurrent_request_bytes":        "4096",
		"giga.rpc.ws_admission_timeout":                "2s",
		"giga.rpc.batch_request_limit":                 "10",
		"giga.rpc.batch_response_max_size":             "1000",
		"giga.rpc.max_ws_connections":                  "7",
		"giga.rpc.max_estimate_gas_calls":              "9",
		"giga.rpc.filter_timeout":                      "45s",
		"giga.rpc.max_filters":                         "12",
		"giga.rpc.max_block_filter_hashes":             "34",
		"giga.rpc.max_concurrent_trace_calls":          "3",
		"giga.rpc.max_concurrent_send_calls":           "7",
		"giga.rpc.trace_timeout":                       "4s",
		"giga.rpc.max_trace_struct_log_bytes":          "512",
		"giga.rpc.max_state_override_accounts":         "5",
		"giga.rpc.max_state_override_slots":            "6",
		"giga.rpc.default_timeout":                     "8s",
		"giga.rpc.method_timeouts":                     []string{"eth_call=2m", "debug_trace*=0"},
		"giga.state_sync.enabled":                      "true",
		"giga.state_sync.snapshot_bucket":              "sei-snapshots",
		"giga.state_sync.snapshot_region":              "eu-central-1",
		"giga.state_sync.snapshot_upload":              "true",
		"giga.state_sync.snapshot_upload_interval":     "6h",
		"giga.archive.clickhouse_addr":                 "ch:9000",
		"giga.archive.database":                        "arch",
		"giga.archive.user":                            "writer",
		"giga.archive.password":                        "secret",
		"giga.data_lake.enabled":                       "true",
		"giga.data_lake.bucket_url":                    "r2://sei-lake?account_id=abc123",
		"giga.data_lake.store_blocks":                  "false",
		"giga.data_lake.store_app_qcs":                 "false",
		"giga.data_lake.store_state_changes":           "true",
		"giga.data_lake.state_changes_max_value_bytes": "1048576",
=======
		"giga.storage.mode":                         "full",
		"giga.storage.receipts":                     "false",
		"giga.storage.rollback_window":              "250",
		"giga.storage.lookback_window":              "-1",
		"giga.storage.prune_interval":               "90s",
		"giga.storage.checkpoint_time_interval":     "1h",
		"giga.storage.checkpoint_block_interval":    "5000",
		"giga.storage.block_db_retention":           "30s",
		"giga.storage.block_db_gc_period":           "5s",
		"giga.execution.min_gas_price":              "7",
		"giga.execution.occ_workers":                "3",
		"giga.execution.parse_workers":              "2",
		"giga.execution.early_speculation_workers":  "5",
		"giga.execution.max_blocks_in_flight":       "4",
		"giga.execution.block_result_pool_size":     "4",
		"giga.execution.evm_rpc_port":               "8600",
		"giga.execution.evm_ws_port":                "8601",
		"giga.execution.gc_percent":                 "200",
		"giga.execution.unsafe_skip_upgrades":       []int{100, 101},
		"giga.rpc.max_subscriptions_new_head":       "20",
		"giga.rpc.max_subscriptions_logs":           "15",
		"giga.rpc.max_subscriptions_per_connection": "5",
		"giga.rpc.max_request_body_bytes":           "2048",
		"giga.rpc.max_concurrent_request_bytes":     "4096",
		"giga.rpc.ws_admission_timeout":             "2s",
		"giga.rpc.batch_request_limit":              "10",
		"giga.rpc.batch_response_max_size":          "1000",
		"giga.rpc.max_ws_connections":               "7",
		"giga.rpc.max_estimate_gas_calls":           "9",
		"giga.rpc.filter_timeout":                   "45s",
		"giga.rpc.max_filters":                      "12",
		"giga.rpc.max_block_filter_hashes":          "34",
		"giga.rpc.max_concurrent_trace_calls":       "3",
		"giga.rpc.max_concurrent_send_calls":        "7",
		"giga.rpc.trace_timeout":                    "4s",
		"giga.rpc.max_trace_struct_log_bytes":       "512",
		"giga.rpc.max_state_override_accounts":      "5",
		"giga.rpc.max_state_override_slots":         "6",
		"giga.rpc.default_timeout":                  "8s",
		"giga.rpc.method_timeouts":                  []string{"eth_call=2m", "debug_trace*=0"},
		"giga.state_sync.enabled":                   "true",
		"giga.state_sync.snapshot_bucket":           "sei-snapshots",
		"giga.state_sync.snapshot_region":           "eu-central-1",
		"giga.state_sync.snapshot_upload":           "true",
		"giga.state_sync.snapshot_upload_interval":  "6h",
		"giga.archive.clickhouse_addr":              "ch:9000",
		"giga.archive.database":                     "arch",
		"giga.archive.user":                         "writer",
		"giga.archive.password":                     "secret",
		"giga.data_lake.enabled":                    "true",
		"giga.data_lake.bucket_url":                 "r2://sei-lake?account_id=abc123",
		"giga.data_lake.store_blocks":               "false",
		"giga.data_lake.store_app_qcs":              "false",
		"giga.data_lake.store_state_changes":        "true",

		"giga.storage.block_db_lookback_window":         "200",
		"giga.storage.receipt_db_lookback_window":       "100",
		"giga.storage.state_wal_lookback_window":        "0",
		"giga.storage.historical_state_lookback_window": "-1",
		"giga.storage.app_hash_vault_lookback_window":   "300",
>>>>>>> main
	})
	require.NoError(t, err)
	want := gigaconfig.Config{
		Storage: gigaconfig.StorageConfig{
			Mode:                    gigaconfig.StorageModeFull,
			Receipts:                false,
			RollbackWindow:          250,
			LookbackWindow:          -1,
			PruneInterval:           90 * time.Second,
			CheckpointTimeInterval:  time.Hour,
			CheckpointBlockInterval: 5000,
			BlockDBRetention:        30 * time.Second,
			BlockDBGCPeriod:         5 * time.Second,

			BlockDBLookbackWindow:         ptr(int64(200)),
			ReceiptDBLookbackWindow:       ptr(int64(100)),
			StateWALLookbackWindow:        ptr(int64(0)),
			HistoricalStateLookbackWindow: ptr(int64(-1)),
			AppHashVaultLookbackWindow:    ptr(int64(300)),
		},
		Execution: gigaconfig.ExecutionConfig{
			MinGasPrice:             7,
			OCCWorkers:              3,
			ParseWorkers:            2,
			EarlySpeculationWorkers: 5,
			MaxBlocksInFlight:       4,
			BlockResultPoolSize:     4,
			EvmRpcPort:              8600,
			EvmWsPort:               8601,
			GCPercent:               200,
			UnsafeSkipUpgrades:      []uint64{100, 101},
		},
		RPC: gigaconfig.RPCConfig{
			MaxSubscriptionsNewHead:       20,
			MaxSubscriptionsLogs:          15,
			MaxSubscriptionsPerConnection: 5,
			MaxRequestBodyBytes:           2048,
			MaxConcurrentRequestBytes:     4096,
			WSAdmissionTimeout:            2 * time.Second,
			BatchRequestLimit:             10,
			BatchResponseMaxSize:          1000,
			MaxWSConnections:              7,
			MaxEstimateGasCalls:           9,
			FilterTimeout:                 45 * time.Second,
			MaxFilters:                    12,
			MaxBlockFilterHashes:          34,
			MaxConcurrentTraceCalls:       3,
			MaxConcurrentSendCalls:        7,
			TraceTimeout:                  4 * time.Second,
			MaxTraceStructLogBytes:        512,
			MaxStateOverrideAccounts:      5,
			MaxStateOverrideSlots:         6,
			DefaultTimeout:                8 * time.Second,
			MethodTimeouts:                []string{"eth_call=2m", "debug_trace*=0"},
		},
		StateSync: gigaconfig.StateSyncConfig{
			Enabled:                true,
			SnapshotBucket:         "sei-snapshots",
			SnapshotRegion:         "eu-central-1",
			SnapshotUpload:         true,
			SnapshotUploadInterval: 6 * time.Hour,
		},
		Archive: gigaconfig.ArchiveConfig{
			ClickHouseAddr: "ch:9000",
			Database:       "arch",
			User:           "writer",
			Password:       "secret",
		},
		DataLake: gigaconfig.DataLakeConfig{
			Enabled:                   true,
			BucketURL:                 "r2://sei-lake?account_id=abc123",
			StoreBlocks:               false,
			StoreAppQCs:               false,
			StoreStateChanges:         true,
			StateChangesMaxValueBytes: 1 << 20,
		},
	}
	require.Equal(t, want, cfg)
}

func TestReadConfigRejectsUnusableValues(t *testing.T) {
	for name, opts := range map[string]configtest.AppOpts{
		"unknown mode": {"giga.storage.mode": "archive"},
		"upload without state sync": {
			"giga.state_sync.snapshot_upload": "true",
			"giga.state_sync.snapshot_bucket": "sei-snapshots",
		},
		"upload without bucket": {
			"giga.state_sync.enabled":         "true",
			"giga.state_sync.snapshot_upload": "true",
		},
		"non-boolean receipts":            {"giga.storage.receipts": "maybe"},
		"lookback below -1":               {"giga.storage.lookback_window": "-2"},
		"block db lookback below -1":      {"giga.storage.block_db_lookback_window": "-2"},
		"receipt db lookback below -1":    {"giga.storage.receipt_db_lookback_window": "-2"},
		"state wal lookback below -1":     {"giga.storage.state_wal_lookback_window": "-2"},
		"historical lookback below -1":    {"giga.storage.historical_state_lookback_window": "-2"},
		"vault lookback below -1":         {"giga.storage.app_hash_vault_lookback_window": "-2"},
		"non-numeric receipt db lookback": {"giga.storage.receipt_db_lookback_window": "forever"},
		"zero prune interval":             {"giga.storage.prune_interval": "0s"},
		"negative occ workers":            {"giga.execution.occ_workers": "-1"},
		"negative early speculation":      {"giga.execution.early_speculation_workers": "-1"},
		"zero max blocks in flight":       {"giga.execution.max_blocks_in_flight": "0"},
		"negative gc percent":             {"giga.execution.gc_percent": "-1"},
		"empty result pool":               {"giga.execution.block_result_pool_size": "0"},
		"non-numeric gas price":           {"giga.execution.min_gas_price": "cheap"},
		"negative block interval":         {"giga.storage.checkpoint_block_interval": "-1"},
		"zero block db retention":         {"giga.storage.block_db_retention": "0s"},
		"negative block db retention":     {"giga.storage.block_db_retention": "-1s"},
		"zero block db gc period":         {"giga.storage.block_db_gc_period": "0s"},
		"negative block db gc period":     {"giga.storage.block_db_gc_period": "-1s"},
		"evm rpc port zero":               {"giga.execution.evm_rpc_port": "0"},
		"evm rpc port too high":           {"giga.execution.evm_rpc_port": "65536"},
		"evm ws port zero":                {"giga.execution.evm_ws_port": "0"},
		"evm ws port too high":            {"giga.execution.evm_ws_port": "65536"},
		"evm ws port is rpc port":         {"giga.execution.evm_ws_port": "8545"},
		"zero skip height":                {"giga.execution.unsafe_skip_upgrades": []int{0}},
		"negative skip height":            {"giga.execution.unsafe_skip_upgrades": []int{-1}},
		"negative subscription cap":       {"giga.rpc.max_subscriptions_new_head": "-1"},
		"non-numeric logs cap":            {"giga.rpc.max_subscriptions_logs": "lots"},
		"non-numeric per-connection cap":  {"giga.rpc.max_subscriptions_per_connection": "many"},
		"zero request body size":          {"giga.rpc.max_request_body_bytes": "0"},
		"negative request body size":      {"giga.rpc.max_request_body_bytes": "-1"},
		"non-numeric request body size":   {"giga.rpc.max_request_body_bytes": "huge"},
		"negative request bytes":          {"giga.rpc.max_concurrent_request_bytes": "-1"},
		"negative admission timeout":      {"giga.rpc.ws_admission_timeout": "-1s"},
		"negative batch limit":            {"giga.rpc.batch_request_limit": "-1"},
		"negative batch response size":    {"giga.rpc.batch_response_max_size": "-1"},
		"negative ws connections":         {"giga.rpc.max_ws_connections": "-1"},
		"negative send calls":             {"giga.rpc.max_concurrent_send_calls": "-1"},
		"non-numeric send calls":          {"giga.rpc.max_concurrent_send_calls": "many"},
		"negative trace calls":            {"giga.rpc.max_concurrent_trace_calls": "-1"},
		"negative trace timeout":          {"giga.rpc.trace_timeout": "-1s"},
		"negative struct log bytes":       {"giga.rpc.max_trace_struct_log_bytes": "-1"},
		"non-numeric trace calls":         {"giga.rpc.max_concurrent_trace_calls": "many"},
		"non-duration trace timeout":      {"giga.rpc.trace_timeout": "later"},
		"non-numeric struct log bytes":    {"giga.rpc.max_trace_struct_log_bytes": "big"},
		"negative override accounts":      {"giga.rpc.max_state_override_accounts": "-1"},
		"negative override slots":         {"giga.rpc.max_state_override_slots": "-1"},
		"non-numeric override accounts":   {"giga.rpc.max_state_override_accounts": "all"},
		"non-numeric override slots":      {"giga.rpc.max_state_override_slots": "all"},
		"non-numeric request bytes":       {"giga.rpc.max_concurrent_request_bytes": "lots"},
		"non-duration admission timeout":  {"giga.rpc.ws_admission_timeout": "soon"},
		"non-numeric batch limit":         {"giga.rpc.batch_request_limit": "many"},
		"non-numeric batch response size": {"giga.rpc.batch_response_max_size": "big"},
		"non-numeric ws connections":      {"giga.rpc.max_ws_connections": "some"},
		"negative estimate gas calls":     {"giga.rpc.max_estimate_gas_calls": "-1"},
		"non-numeric estimate gas calls":  {"giga.rpc.max_estimate_gas_calls": "several"},
		"negative filter timeout":         {"giga.rpc.filter_timeout": "-1s"},
		"non-duration filter timeout":     {"giga.rpc.filter_timeout": "later"},
		"negative filter cap":             {"giga.rpc.max_filters": "-1"},
		"non-numeric block filter hashes": {"giga.rpc.max_block_filter_hashes": "plenty"},
		"negative default timeout":        {"giga.rpc.default_timeout": "-1s"},
		"non-duration default timeout":    {"giga.rpc.default_timeout": "eventually"},
		"method timeout without duration": {"giga.rpc.method_timeouts": []string{"eth_call"}},
		"non-duration method timeout":     {"giga.rpc.method_timeouts": []string{"eth_call=soon"}},
		"negative method timeout":         {"giga.rpc.method_timeouts": []string{"eth_call=-1s"}},
		"bare wildcard method timeout":    {"giga.rpc.method_timeouts": []string{"*=1s"}},
		"unbounded eth_call":              {"giga.rpc.method_timeouts": []string{"eth_call=0"}},
		"unbounded debug_trace*":          {"giga.rpc.trace_timeout": "0s"},
		"unbounded debug_trace* by wildcard": {
			"giga.rpc.trace_timeout":   "0s",
			"giga.rpc.method_timeouts": []string{"debug_trace*=0"},
		},
		"unbounded block traces": {
			"giga.rpc.trace_timeout":   "0s",
			"giga.rpc.method_timeouts": []string{"debug_traceCall=30s", "debug_traceTransaction=30s"},
		},
		"unbounded debug_traceTransaction": {
			"giga.rpc.trace_timeout":   "0s",
			"giga.rpc.method_timeouts": []string{"debug_traceCall=30s", "debug_traceBlock*=30s"},
		},
		"unbounded eth_estimateGasAfterCalls": {
			"giga.rpc.default_timeout": "0s",
			"giga.rpc.method_timeouts": []string{"eth_estimateGasAfterCalls=0"},
		},
		"non-boolean state sync":       {"giga.state_sync.enabled": "maybe"},
		"non-string bucket":            {"giga.state_sync.snapshot_bucket": []string{"a", "b"}},
		"non-string region":            {"giga.state_sync.snapshot_region": []string{"a", "b"}},
		"non-boolean upload":           {"giga.state_sync.snapshot_upload": "maybe"},
		"negative upload interval":     {"giga.state_sync.snapshot_upload_interval": "-1s"},
		"non-duration upload interval": {"giga.state_sync.snapshot_upload_interval": "daily"},
		"archive without database":     {"giga.archive.clickhouse_addr": "ch:9000", "giga.archive.database": ""},
		"data lake without bucket":     {"giga.data_lake.enabled": "true"},
		"non-boolean data lake":        {"giga.data_lake.enabled": "maybe"},
		"non-string data lake bucket":  {"giga.data_lake.bucket_url": []string{"a", "b"}},
	} {
		_, err := gigaconfig.ReadConfig(opts)
		require.Error(t, err, name)
	}
}

// TestSnapshotBucketAloneUploadsNothing holds a node that only names the snapshot bucket, to read
// snapshots from it, to a valid config that does not upload.
func TestSnapshotBucketAloneUploadsNothing(t *testing.T) {
	cfg, err := gigaconfig.ReadConfig(configtest.AppOpts{"giga.state_sync.snapshot_bucket": "sei-snapshots"})
	require.NoError(t, err)
	require.Equal(t, "sei-snapshots", cfg.StateSync.SnapshotBucket)
	require.False(t, cfg.StateSync.Enabled)
	require.False(t, cfg.StateSync.SnapshotUpload)
	require.Equal(t, time.Hour, cfg.StateSync.SnapshotUploadInterval)
}

// TestTraceTimeoutZeroNeedsTraceDeadlines holds a zero [giga.rpc] trace_timeout to being
// accepted only when method_timeouts bounds every debug_trace* method.
func TestTraceTimeoutZeroNeedsTraceDeadlines(t *testing.T) {
	for name, entries := range map[string][]string{
		"exact entries": {
			"debug_traceTransaction=30s",
			"debug_traceCall=30s",
			"debug_traceBlockByNumber=30s",
			"debug_traceBlockByHash=30s",
		},
		"wildcard entry": {"debug_trace*=30s"},
	} {
		cfg, err := gigaconfig.ReadConfig(configtest.AppOpts{
			"giga.rpc.trace_timeout":   "0s",
			"giga.rpc.method_timeouts": entries,
		})
		require.NoError(t, err, name)
		require.Zero(t, cfg.RPC.TraceTimeout, name)
	}
}

func TestSendConcurrencyLimitDefaultAndZero(t *testing.T) {
	require.Equal(t, 4096, gigaconfig.DefaultConfig.RPC.MaxConcurrentSendCalls)
	cfg, err := gigaconfig.ReadConfig(configtest.AppOpts{"giga.rpc.max_concurrent_send_calls": "0"})
	require.NoError(t, err)
	require.Zero(t, cfg.RPC.MaxConcurrentSendCalls)
}

// TestGCPercentDefaultAndZero pins Autobahn's binary default at 400 (seid init / unset key) and
// keeps explicit 0 as the opt-out that leaves Go's process default.
func TestGCPercentDefaultAndZero(t *testing.T) {
	require.Equal(t, 400, gigaconfig.DefaultConfig.Execution.GCPercent)
	absent, err := gigaconfig.ReadConfig(configtest.AppOpts{})
	require.NoError(t, err)
	require.Equal(t, 400, absent.Execution.GCPercent)
	cfg, err := gigaconfig.ReadConfig(configtest.AppOpts{"giga.execution.gc_percent": "0"})
	require.NoError(t, err)
	require.Zero(t, cfg.Execution.GCPercent)
}

func ptr[T any](v T) *T {
	return &v
}
