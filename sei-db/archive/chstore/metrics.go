package chstore

import (
	"context"
	"sync"
	"time"

	"go.opentelemetry.io/otel/metric"

	commonmetrics "github.com/sei-protocol/sei-chain/sei-db/common/metrics"
)

// meterName is the name of the meter of the archive's metrics.
const meterName = "seidb_archive"

// exporterMetrics are the metrics of an exporter's writes to the archive.
type exporterMetrics struct {
	committedBlock metric.Int64Gauge
	writeDuration  metric.Float64Histogram
	writeFailures  metric.Int64Counter
	// blockWait reports the waits below each time the metrics are collected.
	blockWait metric.Registration

	// waitMu guards the time the exporter has waited for its writer: waited in the waits that ended, and
	// waitingSince the start of the wait in progress, zero when there is none.
	waitMu       sync.Mutex
	waited       time.Duration
	waitingSince time.Time
}

// newExporterMetrics returns the exporter metrics of meter, which report the time waited for the writer
// until close.
func newExporterMetrics(meter metric.Meter) *exporterMetrics {
	m := &exporterMetrics{
		committedBlock: must(meter.Int64Gauge(
			"archive_committed_block",
			metric.WithDescription("Newest block the archive has committed, or the block before its first when it holds none"),
			metric.WithUnit("{block}"),
		)),
		writeDuration: must(meter.Float64Histogram(
			"archive_batch_write_duration",
			metric.WithDescription("Time that writing a batch to ClickHouse took, in the attempts that succeeded"),
			metric.WithUnit("s"),
			metric.WithExplicitBucketBoundaries(commonmetrics.LatencyBuckets...),
		)),
		writeFailures: must(meter.Int64Counter(
			"archive_batch_write_failures",
			metric.WithDescription("Number of attempts to write a batch to ClickHouse that failed"),
			metric.WithUnit("{count}"),
		)),
	}
	// Exported from the start, so that the first failure counts as an increase.
	m.writeFailures.Add(context.Background(), 0)
	blockWait := must(meter.Float64ObservableCounter(
		"archive_block_wait",
		metric.WithDescription("Time that the exporter has waited for its writer to finish the previous batch before taking the next one, including a wait still going on"),
		metric.WithUnit("s"),
	))
	m.blockWait = must(meter.RegisterCallback(func(_ context.Context, o metric.Observer) error {
		o.ObserveFloat64(blockWait, m.waitedFor().Seconds())
		return nil
	}, blockWait))
	return m
}

// startWait records that the exporter starts waiting for its writer.
func (m *exporterMetrics) startWait() {
	m.waitMu.Lock()
	defer m.waitMu.Unlock()
	m.waitingSince = time.Now()
}

// endWait records that the wait for the writer is over.
func (m *exporterMetrics) endWait() {
	m.waitMu.Lock()
	defer m.waitMu.Unlock()
	m.waited += time.Since(m.waitingSince)
	m.waitingSince = time.Time{}
}

// waitedFor returns the time the exporter has waited for its writer, including the wait in progress.
func (m *exporterMetrics) waitedFor() time.Duration {
	m.waitMu.Lock()
	defer m.waitMu.Unlock()
	if m.waitingSince.IsZero() {
		return m.waited
	}
	return m.waited + time.Since(m.waitingSince)
}

// close stops reporting the time waited for the writer.
func (m *exporterMetrics) close() {
	if err := m.blockWait.Unregister(); err != nil {
		logger.Error("archive metrics callback not unregistered", "err", err)
	}
}

func must[V any](v V, err error) V {
	if err != nil {
		panic(err)
	}
	return v
}
