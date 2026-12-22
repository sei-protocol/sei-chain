package sparselake

import (
	"context"
	"fmt"
	"time"

	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/metric"

	commonmetrics "github.com/sei-protocol/sei-chain/sei-db/common/metrics"
)

// sparseDataLakeMeterName is the name of the meter every store's measurements are recorded on.
const sparseDataLakeMeterName = "seidb_cdksparsedatalake"

// How often queue depths and watermarks are sampled for gauges.
const metricsSampleIntervalSeconds = 5

// dataLakeMetrics records the measurements of one store.
type dataLakeMetrics struct {
	// Creates the instruments of the store's queues.
	meter metric.Meter

	// Names the store in every measurement.
	storeAttribute attribute.KeyValue

	// Labels every measurement with the store.
	store metric.MeasurementOption

	// How long each Put/PutStream call blocked.
	putCallSeconds metric.Float64Histogram

	// The store's durable watermark.
	durableWatermark metric.Int64Gauge

	// The number of accepted puts not yet durable.
	inFlightWrites metric.Int64Gauge

	// The number of keys in the store.
	keyCount metric.Int64Gauge

	// The bytes of data objects written by puts written.
	bytesWritten metric.Int64Counter
}

// newDataLakeMetrics returns the metrics of the store named storeName.
func newDataLakeMetrics(storeName string) (*dataLakeMetrics, error) {
	meter := otel.Meter(sparseDataLakeMeterName)
	putCallSeconds, err := meter.Float64Histogram(
		"sparse_datalake_put_call_seconds",
		metric.WithDescription("Time a Put/PutStream call blocks, including control-loop and "+
			"writer-queue backpressure"),
		metric.WithUnit("s"),
		metric.WithExplicitBucketBoundaries(commonmetrics.LatencyBuckets...),
	)
	if err != nil {
		return nil, fmt.Errorf("create the put call histogram: %w", err)
	}
	durableWatermark, err := meter.Int64Gauge(
		"sparse_datalake_durable_watermark",
		metric.WithDescription("Highest key whose object write is crash durable, exclusive (one above "+
			"the durable watermark)"),
		metric.WithUnit("{count}"),
	)
	if err != nil {
		return nil, fmt.Errorf("create the durable watermark gauge: %w", err)
	}
	inFlightWrites, err := meter.Int64Gauge(
		"sparse_datalake_in_flight_writes",
		metric.WithDescription("Accepted puts at or above the durable watermark (writer / "+
			"control-loop backlog)"),
		metric.WithUnit("{count}"),
	)
	if err != nil {
		return nil, fmt.Errorf("create the in-flight writes gauge: %w", err)
	}
	keyCount, err := meter.Int64Gauge(
		"sparse_datalake_key_count",
		metric.WithDescription("Keys in the store: accepted puts not since deleted"),
		metric.WithUnit("{count}"),
	)
	if err != nil {
		return nil, fmt.Errorf("create the key count gauge: %w", err)
	}
	bytesWritten, err := meter.Int64Counter(
		"sparse_datalake_bytes_written",
		metric.WithDescription("Bytes of data objects written by successful puts since the process "+
			"started"),
		metric.WithUnit("By"),
	)
	if err != nil {
		return nil, fmt.Errorf("create the bytes written counter: %w", err)
	}
	storeAttribute := attribute.String("store", storeName)
	return &dataLakeMetrics{
		meter:            meter,
		storeAttribute:   storeAttribute,
		store:            metric.WithAttributes(storeAttribute),
		putCallSeconds:   putCallSeconds,
		durableWatermark: durableWatermark,
		inFlightWrites:   inFlightWrites,
		keyCount:         keyCount,
		bytesWritten:     bytesWritten,
	}, nil
}

// NewQueueMeter returns a meter of one of the store's queues, whose instruments are named after the provided prefix.
func (m *dataLakeMetrics) NewQueueMeter(prefix string) *commonmetrics.QueueMeter {
	return commonmetrics.NewQueueMeter(m.meter, prefix, m.storeAttribute)
}

// RecordPutCall records how long a Put/PutStream call blocked.
func (m *dataLakeMetrics) RecordPutCall(d time.Duration) {
	m.putCallSeconds.Record(context.Background(), d.Seconds(), m.store)
}

// ReportWatermarks records the durable watermark and how many accepted puts are not yet durable.
func (m *dataLakeMetrics) ReportWatermarks(nextKey uint64, durableWatermark uint64) {
	ctx := context.Background()
	inFlight := nextKey - min(durableWatermark, nextKey)
	//nolint:gosec // a key never nears 2^63
	m.durableWatermark.Record(ctx, int64(durableWatermark), m.store)
	//nolint:gosec // a key never nears 2^63
	m.inFlightWrites.Record(ctx, int64(inFlight), m.store)
}

// ReportKeyCount records the number of keys in the store.
func (m *dataLakeMetrics) ReportKeyCount(keyCount uint64) {
	//nolint:gosec // a key never nears 2^63
	m.keyCount.Record(context.Background(), int64(keyCount), m.store)
}

// RecordBytesWritten records the size of a data object a put wrote.
func (m *dataLakeMetrics) RecordBytesWritten(bytes int64) {
	m.bytesWritten.Add(context.Background(), bytes, m.store)
}
