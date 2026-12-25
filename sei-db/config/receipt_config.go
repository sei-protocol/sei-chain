package config

import (
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/spf13/cast"
)

// AppOptions is a minimal interface for reading config (e.g. from Viper).
// Implemented by sei-cosmos server/types.AppOptions; defined here to avoid import cycles.
type AppOptions interface {
	Get(string) interface{}
}

const (
	flagRSEnable               = "receipt-store.rs-enable"
	flagRSDBDirectory          = "receipt-store.db-directory"
	flagRSBackend              = "receipt-store.rs-backend"
	flagRSMisnamedBackend      = "receipt-store.backend"
	flagRSAsyncWriteBuffer     = "receipt-store.async-write-buffer"
	flagRSPruneIntervalSeconds = "receipt-store.prune-interval-seconds"
	flagRSReadWriteMetrics     = "receipt-store.enable-read-write-metrics"
	flagRSLogFilterParallelism = "receipt-store.log-filter-parallelism"
	flagRSRewardPercentiles    = "receipt-store.rs-reward-percentiles"
)

// DefaultReceiptLogFilterParallelism is the default per-query block fan-out for
// littidx eth_getLogs (see ReceiptStoreConfig.LogFilterParallelism).
const DefaultReceiptLogFilterParallelism = 16

// DefaultReceiptAsyncWriteBuffer is the default queue depth for receipt writes. It is small because
// the depth is also how far an unclean exit sets recovery back.
const DefaultReceiptAsyncWriteBuffer = 10

// DefaultReceiptLittRetention is the default ReceiptStoreConfig.LittRetention.
const DefaultReceiptLittRetention = time.Hour

// ReceiptStoreConfig defines configuration for the receipt store database.
type ReceiptStoreConfig struct {
	// Enable reports whether the receipt store is opened. A node with it off keeps no receipt
	// history, and its EVM RPC listeners refuse to start, since most eth_* methods read a
	// block's transactions or receipts.
	// defaults to true
	Enable bool `mapstructure:"rs-enable"`

	// DBDirectory defines the directory to store the receipt store db files
	// If not explicitly set, default to application home directory
	// default to empty
	DBDirectory string `mapstructure:"db-directory"`

	// Backend defines the backend database used for receipt-store.
	// Supported backends: pebbledb (aka pebble)
	// defaults to pebbledb
	Backend string `mapstructure:"rs-backend"`

	// AsyncWriteBuffer defines the async queue length for commits to be applied to receipt store.
	// It bounds how many blocks the store may fall behind the chain before a write blocks.
	//
	// Raising it costs more than memory. The queue is not on disk, so an unclean exit loses it and
	// the store comes back that far behind, dragging recovery of every other store down with it;
	// the EVM RPC head also trails by the queue's depth. Size it for the burst the writer absorbs.
	//
	// Set <= 0 for synchronous writes.
	// defaults to 10
	AsyncWriteBuffer int `mapstructure:"async-write-buffer"`

	// KeepRecent defines the number of versions to keep in receipt store.
	// Setting it to 0 means keep everything (no pruning).
	// This is NOT read from receipt-store config; it is always derived from
	// the global min-retain-blocks flag at the app layer.
	KeepRecent int `mapstructure:"-"`

	// PruneIntervalSeconds defines the interval in seconds to trigger pruning
	// default to every 600 seconds
	PruneIntervalSeconds int `mapstructure:"prune-interval-seconds"`

	// ExternalPruning hands retention to the StorageGarbageCollector: the littidx backend stops
	// running its own KeepRecent pruner, and the collector prunes it instead.
	//
	// Like KeepRecent this is not read from the receipt-store config. It is set by whatever
	// constructs the collector, since it is only correct when this store is registered with a
	// running one.
	//
	// Only the littidx backend supports it; pebble.NewReceiptStore rejects it.
	ExternalPruning bool `mapstructure:"-"`

	// EnableReadWriteMetrics emits estimated read/write counters for Pebble-backed receipt storage.
	// Not written to app.toml; ReadReceiptConfig still honors receipt-store.enable-read-write-metrics.
	EnableReadWriteMetrics bool `mapstructure:"-"`

	// LittMetricsEnabled has the littidx backend record its litt_* instruments into the process-wide
	// OTel MeterProvider, which the embedding application is responsible for exporting.
	//
	// Like ExternalPruning this is not read from the receipt-store config, since it is only useful to a
	// process that serves a metrics endpoint. Only the littidx backend reads it.
	LittMetricsEnabled bool `mapstructure:"-"`

	// LittWriteCacheSize is the size in bytes of the littidx backend's write cache for receipts, which holds
	// recently written values. 0 disables it. Like LittMetricsEnabled it is not read from the receipt-store config.
	// A node sets it in write_cache_size_hack.go, a short-term hack until the config framework is overhauled.
	LittWriteCacheSize uint64 `mapstructure:"-"`

	// LittReadCacheSize is the size in bytes of the littidx backend's read cache for receipts, which holds recently
	// read values. 0 disables it. Like LittMetricsEnabled it is not read from the receipt-store config.
	LittReadCacheSize uint64 `mapstructure:"-"`

	// LittRetention is the failsafe minimum age before the littidx backend may reclaim a pruned receipt body.
	// Like LittMetricsEnabled it is not read from the receipt-store config.
	LittRetention time.Duration `mapstructure:"-"`

	// LogFilterParallelism bounds how many blocks a single eth_getLogs query
	// scans concurrently in the littidx backend; per-block tag scans and litt
	// body reads are independent, so a range fans across this many workers.
	// Applies only to the littidx backend. <= 0 falls back to the default.
	// defaults to 16
	LogFilterParallelism int `mapstructure:"log-filter-parallelism"`

	// RewardPercentiles is the set of gas-weighted eth_feeHistory reward percentiles stored per
	// block ([0, 100], no duplicates). littidx only; empty defaults to DefaultRewardPercentiles
	// in sei-db/receipt_db/metrics.
	RewardPercentiles []float64 `mapstructure:"rs-reward-percentiles"`
}

// DefaultReceiptStoreConfig returns the default ReceiptStoreConfig.
// KeepRecent defaults to 0 (no pruning). The app layer is responsible
// for setting KeepRecent from the global min-retain-blocks flag.
func DefaultReceiptStoreConfig() ReceiptStoreConfig {
	return ReceiptStoreConfig{
		Enable:               true,
		Backend:              "pebbledb",
		AsyncWriteBuffer:     DefaultReceiptAsyncWriteBuffer,
		KeepRecent:           0,
		PruneIntervalSeconds: DefaultSSPruneInterval,
		LogFilterParallelism: DefaultReceiptLogFilterParallelism,
		LittRetention:        DefaultReceiptLittRetention,
	}
}

// ReadReceiptConfig reads receipt store config from app options (e.g. TOML / Viper).
func ReadReceiptConfig(opts AppOptions) (ReceiptStoreConfig, error) {
	cfg := DefaultReceiptStoreConfig()
	if v := opts.Get(flagRSMisnamedBackend); v != nil {
		return cfg, fmt.Errorf("unsupported receipt-store config key %q; use %q instead", flagRSMisnamedBackend, flagRSBackend)
	}
	if v := opts.Get(flagRSEnable); v != nil {
		enable, err := cast.ToBoolE(v)
		if err != nil {
			return cfg, err
		}
		cfg.Enable = enable
	}
	if v := opts.Get(flagRSDBDirectory); v != nil {
		dbDirectory, err := cast.ToStringE(v)
		if err != nil {
			return cfg, err
		}
		cfg.DBDirectory = strings.TrimSpace(dbDirectory)
	}
	if v := opts.Get(flagRSBackend); v != nil {
		backend, err := cast.ToStringE(v)
		if err != nil {
			return cfg, err
		}
		backend = strings.ToLower(strings.TrimSpace(backend))
		switch backend {
		case "pebbledb", "pebble":
			cfg.Backend = backend
		case gigaReceiptBackend:
			return cfg, fmt.Errorf("receipt-store backend %q cannot be selected from app.toml; it is "+
				"opened by Giga through its own storage config", backend)
		default:
			return cfg, fmt.Errorf("unsupported receipt-store backend %q; supported: pebbledb", backend)
		}
	}
	if v := opts.Get(flagRSAsyncWriteBuffer); v != nil {
		asyncWriteBuffer, err := cast.ToIntE(v)
		if err != nil {
			return cfg, err
		}
		cfg.AsyncWriteBuffer = asyncWriteBuffer
	}
	if v := opts.Get(flagRSPruneIntervalSeconds); v != nil {
		pruneIntervalSeconds, err := cast.ToIntE(v)
		if err != nil {
			return cfg, err
		}
		cfg.PruneIntervalSeconds = pruneIntervalSeconds
	}
	if v := opts.Get(flagRSReadWriteMetrics); v != nil {
		enableReadWriteMetrics, err := cast.ToBoolE(v)
		if err != nil {
			return cfg, err
		}
		cfg.EnableReadWriteMetrics = enableReadWriteMetrics
	}
	if v := opts.Get(flagRSLogFilterParallelism); v != nil {
		logFilterParallelism, err := cast.ToIntE(v)
		if err != nil {
			return cfg, err
		}
		cfg.LogFilterParallelism = logFilterParallelism
	}
	if v := opts.Get(flagRSRewardPercentiles); v != nil {
		rewardPercentiles, err := toFloat64SliceE(v)
		if err != nil {
			return cfg, fmt.Errorf("invalid %q: %w", flagRSRewardPercentiles, err)
		}
		if err := validateRewardPercentiles(rewardPercentiles); err != nil {
			return cfg, fmt.Errorf("invalid %q: %w", flagRSRewardPercentiles, err)
		}
		cfg.RewardPercentiles = rewardPercentiles
	}
	return cfg, nil
}

// toFloat64SliceE parses a config value (a TOML/Viper array, or a comma- or whitespace-separated
// environment-variable string) into a []float64.
func toFloat64SliceE(v interface{}) ([]float64, error) {
	raw, err := cast.ToStringSliceE(v)
	if err != nil {
		return nil, err
	}
	var out []float64
	for _, s := range raw {
		for _, element := range strings.Split(s, ",") {
			element = strings.TrimSpace(element)
			if element == "" {
				continue
			}
			f, err := strconv.ParseFloat(element, 64)
			if err != nil {
				return nil, fmt.Errorf("element %q: %w", element, err)
			}
			out = append(out, f)
		}
	}
	return out, nil
}

// validateRewardPercentiles rejects a percentile outside [0, 100], a duplicate, or a list long
// enough to strain the uint16 count encodeBlockStats writes per block.
func validateRewardPercentiles(percentiles []float64) error {
	if len(percentiles) > 100 {
		return fmt.Errorf("too many reward percentiles: %d, must be 100 or fewer", len(percentiles))
	}
	seen := make(map[float64]struct{}, len(percentiles))
	for _, p := range percentiles {
		if p < 0 || p > 100 {
			return fmt.Errorf("reward percentile %v must be between 0 and 100", p)
		}
		if _, dup := seen[p]; dup {
			return fmt.Errorf("duplicate reward percentile %v", p)
		}
		seen[p] = struct{}{}
	}
	return nil
}

// RewardPercentilesTOML renders RewardPercentiles as a TOML float array literal (e.g.
// "[0, 10, 25]"), or "[]" when unset.
func (c ReceiptStoreConfig) RewardPercentilesTOML() string {
	if len(c.RewardPercentiles) == 0 {
		return "[]"
	}
	parts := make([]string, len(c.RewardPercentiles))
	for i, p := range c.RewardPercentiles {
		parts[i] = strconv.FormatFloat(p, 'g', -1, 64)
	}
	return "[" + strings.Join(parts, ", ") + "]"
}
