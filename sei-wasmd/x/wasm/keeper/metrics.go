package keeper

import (
	"context"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	wasmvmtypes "github.com/sei-protocol/sei-chain/sei-wasmvm/types"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/metric"
)

var (
	// contractLatencyBuckets (seconds) for contract instantiate/execute/migrate/sudo latency.
	contractLatencyBuckets = metric.WithExplicitBucketBoundaries(
		0.025, 0.05, 0.1, 0.25, 0.5, 0.75, 1.0, 1.5, 2.0, 2.5, 3.0, 4.0, 5.0, 10.0,
	)

	// queryLatencyBuckets (seconds) for smart/raw query latency, which typically runs in the
	// microsecond-to-low-millisecond range and needs finer resolution than contractLatencyBuckets.
	queryLatencyBuckets = metric.WithExplicitBucketBoundaries(
		0.000025, 0.000050, 0.0001, 0.0005, 0.001, 0.0025, 0.005, 0.010, 0.020, 0.050, 0.075, 0.1, 0.25, 0.5, 1, 10,
	)

	// queryGasBuckets (SDK gas) for the runtime gas of a smart query, from a trivial query
	// (~100s) up to queries run inside a transaction, which the tx gas limit bounds.
	queryGasBuckets = metric.WithExplicitBucketBoundaries(
		50, 100, 250, 500, 1_000, 2_500, 5_000, 10_000, 25_000, 50_000, 100_000, 250_000,
		500_000, 1_000_000, 2_500_000, 5_000_000, 10_000_000,
	)

	wasmKeeperMetrics = newKeeperMetrics(otel.Meter("wasm_keeper"))
)

// keeperMetrics holds the OTel instruments the wasm keeper records to.
type keeperMetrics struct {
	contractInstantiateDuration metric.Float64Histogram
	contractExecuteDuration     metric.Float64Histogram
	contractMigrateDuration     metric.Float64Histogram
	contractSudoDuration        metric.Float64Histogram
	contractQuerySmartDuration  metric.Float64Histogram
	contractQueryRawDuration    metric.Float64Histogram
	contractQuerySmartGasUsed   metric.Int64Histogram
}

// newKeeperMetrics returns the wasm keeper instruments created on meter.
func newKeeperMetrics(meter metric.Meter) *keeperMetrics {
	return &keeperMetrics{
		contractInstantiateDuration: must(meter.Float64Histogram(
			"wasm_contract_instantiate_duration",
			metric.WithDescription("Duration of wasm contract instantiate operations"),
			metric.WithUnit("s"),
			contractLatencyBuckets,
		)),
		contractExecuteDuration: must(meter.Float64Histogram(
			"wasm_contract_execute_duration",
			metric.WithDescription("Duration of wasm contract execute operations"),
			metric.WithUnit("s"),
			contractLatencyBuckets,
		)),
		contractMigrateDuration: must(meter.Float64Histogram(
			"wasm_contract_migrate_duration",
			metric.WithDescription("Duration of wasm contract migrate operations"),
			metric.WithUnit("s"),
			contractLatencyBuckets,
		)),
		contractSudoDuration: must(meter.Float64Histogram(
			"wasm_contract_sudo_duration",
			metric.WithDescription("Duration of wasm contract sudo operations"),
			metric.WithUnit("s"),
			contractLatencyBuckets,
		)),
		contractQuerySmartDuration: must(meter.Float64Histogram(
			"wasm_contract_query_smart_duration",
			metric.WithDescription("Duration of wasm contract smart query operations"),
			metric.WithUnit("s"),
			queryLatencyBuckets,
		)),
		contractQueryRawDuration: must(meter.Float64Histogram(
			"wasm_contract_query_raw_duration",
			metric.WithDescription("Duration of wasm contract raw query operations"),
			metric.WithUnit("s"),
			queryLatencyBuckets,
		)),
		contractQuerySmartGasUsed: must(meter.Int64Histogram(
			"wasm_contract_query_smart_gas_used",
			metric.WithDescription("Gas used by wasm contract smart query invocations"),
			metric.WithUnit("{gas}"),
			queryGasBuckets,
		)),
	}
}

func must[V any](v V, err error) V {
	if err != nil {
		panic(err)
	}
	return v
}

func recordContractInstantiateDuration(ctx context.Context, start time.Time) {
	wasmKeeperMetrics.contractInstantiateDuration.Record(ctx, time.Since(start).Seconds())
}

func recordContractExecuteDuration(ctx context.Context, start time.Time) {
	wasmKeeperMetrics.contractExecuteDuration.Record(ctx, time.Since(start).Seconds())
}

func recordContractMigrateDuration(ctx context.Context, start time.Time) {
	wasmKeeperMetrics.contractMigrateDuration.Record(ctx, time.Since(start).Seconds())
}

func recordContractSudoDuration(ctx context.Context, start time.Time) {
	wasmKeeperMetrics.contractSudoDuration.Record(ctx, time.Since(start).Seconds())
}

func recordContractQuerySmartDuration(ctx context.Context, start time.Time) {
	wasmKeeperMetrics.contractQuerySmartDuration.Record(ctx, time.Since(start).Seconds())
}

func recordContractQueryRawDuration(ctx context.Context, start time.Time) {
	wasmKeeperMetrics.contractQueryRawDuration.Record(ctx, time.Since(start).Seconds())
}

// recordContractQuerySmartGasUsed records the SDK gas a smart query's contract execution used.
func recordContractQuerySmartGasUsed(ctx context.Context, gasUsed uint64) {
	wasmKeeperMetrics.contractQuerySmartGasUsed.Record(ctx, int64(gasUsed)) //nolint:gosec
}

const (
	labelPinned = "pinned"
	labelMemory = "memory"
	labelFs     = "fs"
)

// metricSource source of wasmvm metrics
type metricSource interface {
	GetMetrics() (*wasmvmtypes.Metrics, error)
}

var _ prometheus.Collector = (*WasmVMMetricsCollector)(nil)

// WasmVMMetricsCollector custom metrics collector to be used with Prometheus
type WasmVMMetricsCollector struct {
	source             metricSource
	CacheHitsDescr     *prometheus.Desc
	CacheMissesDescr   *prometheus.Desc
	CacheElementsDescr *prometheus.Desc
	CacheSizeDescr     *prometheus.Desc
}

// NewWasmVMMetricsCollector constructor
func NewWasmVMMetricsCollector(s metricSource) *WasmVMMetricsCollector {
	return &WasmVMMetricsCollector{
		source:             s,
		CacheHitsDescr:     prometheus.NewDesc("wasmvm_cache_hits_total", "Total number of cache hits", []string{"type"}, nil),
		CacheMissesDescr:   prometheus.NewDesc("wasmvm_cache_misses_total", "Total number of cache misses", nil, nil),
		CacheElementsDescr: prometheus.NewDesc("wasmvm_cache_elements_total", "Total number of elements in the cache", []string{"type"}, nil),
		CacheSizeDescr:     prometheus.NewDesc("wasmvm_cache_size_bytes", "Total number of elements in the cache", []string{"type"}, nil),
	}
}

// Register registers all metrics
func (p *WasmVMMetricsCollector) Register(r prometheus.Registerer) {
	r.MustRegister(p)
}

// Describe sends the super-set of all possible descriptors of metrics
func (p *WasmVMMetricsCollector) Describe(descs chan<- *prometheus.Desc) {
	descs <- p.CacheHitsDescr
	descs <- p.CacheMissesDescr
	descs <- p.CacheElementsDescr
	descs <- p.CacheSizeDescr
}

// Collect is called by the Prometheus registry when collecting metrics.
func (p *WasmVMMetricsCollector) Collect(c chan<- prometheus.Metric) {
	m, err := p.source.GetMetrics()
	if err != nil {
		return
	}
	c <- prometheus.MustNewConstMetric(p.CacheHitsDescr, prometheus.CounterValue, float64(m.HitsPinnedMemoryCache), labelPinned)
	c <- prometheus.MustNewConstMetric(p.CacheHitsDescr, prometheus.CounterValue, float64(m.HitsMemoryCache), labelMemory)
	c <- prometheus.MustNewConstMetric(p.CacheHitsDescr, prometheus.CounterValue, float64(m.HitsFsCache), labelFs)
	c <- prometheus.MustNewConstMetric(p.CacheMissesDescr, prometheus.CounterValue, float64(m.Misses))
	c <- prometheus.MustNewConstMetric(p.CacheElementsDescr, prometheus.GaugeValue, float64(m.ElementsPinnedMemoryCache), labelPinned)
	c <- prometheus.MustNewConstMetric(p.CacheElementsDescr, prometheus.GaugeValue, float64(m.ElementsMemoryCache), labelMemory)
	c <- prometheus.MustNewConstMetric(p.CacheSizeDescr, prometheus.GaugeValue, float64(m.SizeMemoryCache), labelMemory)
	c <- prometheus.MustNewConstMetric(p.CacheSizeDescr, prometheus.GaugeValue, float64(m.SizePinnedMemoryCache), labelPinned)
	// Node about fs metrics:
	// The number of elements and the size of elements in the file system cache cannot easily be obtained.
	// We had to either scan the whole directory of potentially thousands of files or track the values when files are added or removed.
	// Such a tracking would need to be on disk such that the values are not cleared when the node is restarted.
}
