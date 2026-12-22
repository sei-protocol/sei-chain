package receiptsim

import (
	"context"
	"math"
	"time"

	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/metric"

	"github.com/sei-protocol/sei-chain/sei-db/common/metrics"
)

// receiptsimMeterName is the OTel meter every receiptsim instrument is created on.
const receiptsimMeterName = "receiptsim"

// ReceiptsimMetrics holds the OpenTelemetry instruments for the receiptsim benchmark.
type ReceiptsimMetrics struct {
	// How long each query took, labeled by query.
	querySeconds metric.Float64Histogram

	// Queries whose result did not match what was written, labeled by query.
	queryErrorsTotal metric.Int64Counter

	// How many blocks a client trailed the head by when it last issued a query, labeled by query.
	clientLagBlocks metric.Int64Gauge

	// Blocks a client skipped, never reading them, to reach the head, labeled by query.
	blocksSkippedTotal metric.Int64Counter

	// Blocks written to the store.
	blocksWrittenTotal metric.Int64Counter

	// Receipts written to the store.
	receiptsWrittenTotal metric.Int64Counter

	// How long each SetReceipts() call blocked.
	writeCallSeconds metric.Float64Histogram

	// The highest block whose receipts are queryable.
	head metric.Int64Gauge
}

// NewReceiptsimMetrics creates the benchmark's instruments on the global OTel MeterProvider, which the caller must
// configure first.
func NewReceiptsimMetrics() *ReceiptsimMetrics {
	meter := otel.Meter(receiptsimMeterName)

	querySeconds, _ := meter.Float64Histogram(
		"receiptsim_query_seconds",
		metric.WithDescription("Time a receipt store read took"),
		metric.WithUnit("s"),
		metric.WithExplicitBucketBoundaries(metrics.LatencyBuckets...),
	)
	queryErrorsTotal, _ := meter.Int64Counter(
		"receiptsim_query_errors_total",
		metric.WithDescription("Receipt store reads whose result did not match what was written"),
		metric.WithUnit("{count}"),
	)
	clientLagBlocks, _ := meter.Int64Gauge(
		"receiptsim_client_lag_blocks",
		metric.WithDescription("Blocks a client trailed the head by when it last issued a read"),
		metric.WithUnit("{count}"),
	)
	blocksSkippedTotal, _ := meter.Int64Counter(
		"receiptsim_blocks_skipped_total",
		metric.WithDescription("Blocks a client skipped, never reading them, to reach the head"),
		metric.WithUnit("{block}"),
	)
	blocksWrittenTotal, _ := meter.Int64Counter(
		"receiptsim_blocks_written_total",
		metric.WithDescription("Blocks written to the receipt store"),
		metric.WithUnit("{count}"),
	)
	receiptsWrittenTotal, _ := meter.Int64Counter(
		"receiptsim_receipts_written_total",
		metric.WithDescription("Receipts written to the receipt store"),
		metric.WithUnit("{count}"),
	)
	writeCallSeconds, _ := meter.Float64Histogram(
		"receiptsim_write_call_seconds",
		metric.WithDescription("Time a SetReceipts() call blocked"),
		metric.WithUnit("s"),
		metric.WithExplicitBucketBoundaries(metrics.LatencyBuckets...),
	)
	head, _ := meter.Int64Gauge(
		"receiptsim_head",
		metric.WithDescription("The highest block whose receipts are queryable"),
		metric.WithUnit("{block}"),
	)

	return &ReceiptsimMetrics{
		querySeconds:         querySeconds,
		queryErrorsTotal:     queryErrorsTotal,
		clientLagBlocks:      clientLagBlocks,
		blocksSkippedTotal:   blocksSkippedTotal,
		blocksWrittenTotal:   blocksWrittenTotal,
		receiptsWrittenTotal: receiptsWrittenTotal,
		writeCallSeconds:     writeCallSeconds,
		head:                 head,
	}
}

// QueryAttributes returns the measurement option that labels a query kind's measurements.
func QueryAttributes(query string) metric.MeasurementOption {
	return metric.WithAttributes(attribute.String("query", query))
}

// ReportQuery records one query's latency.
func (m *ReceiptsimMetrics) ReportQuery(
	// The query kind's attributes, from QueryAttributes().
	query metric.MeasurementOption,
	latency time.Duration,
) {
	m.querySeconds.Record(context.Background(), latency.Seconds(), query)
}

// ReportQueryError records a query whose result did not match what was written.
func (m *ReceiptsimMetrics) ReportQueryError(
	// The query kind's attributes, from QueryAttributes().
	query metric.MeasurementOption,
) {
	m.queryErrorsTotal.Add(context.Background(), 1, query)
}

// ReportLag records how many blocks a client trailed the head by when it issued a query.
func (m *ReceiptsimMetrics) ReportLag(
	// The query kind's attributes, from QueryAttributes().
	query metric.MeasurementOption,
	lag uint64,
) {
	m.clientLagBlocks.Record(context.Background(), clampToInt64(lag), query)
}

// ReportSkipped records blocks a client skipped to reach the head.
func (m *ReceiptsimMetrics) ReportSkipped(
	// The query kind's attributes, from QueryAttributes().
	query metric.MeasurementOption,
	blocks uint64,
) {
	m.blocksSkippedTotal.Add(context.Background(), clampToInt64(blocks), query)
}

// ReportBlockWritten records a block handed to the store.
func (m *ReceiptsimMetrics) ReportBlockWritten(
	// The number of receipts in the block.
	receipts int,
	// How long the SetReceipts() call blocked.
	callTime time.Duration,
	// The store's head after the call.
	head uint64,
) {
	ctx := context.Background()
	m.blocksWrittenTotal.Add(ctx, 1)
	m.receiptsWrittenTotal.Add(ctx, int64(receipts))
	m.writeCallSeconds.Record(ctx, callTime.Seconds())
	m.head.Record(ctx, clampToInt64(head))
}

// clampToInt64 converts value to an int64, clamping it to math.MaxInt64.
func clampToInt64(value uint64) int64 {
	if value > math.MaxInt64 {
		return math.MaxInt64
	}
	return int64(value)
}
