package sparselake

import (
	"context"
	"math"
	"time"

	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/metric"

	commonmetrics "github.com/sei-protocol/sei-chain/sei-db/common/metrics"
)

const (
	sparseDataLakeMeterName = "seidb_cdksparsedatalake"

	// How often queue depths and watermarks are sampled for gauges.
	metricsSampleIntervalSeconds = 5
)

var (
	sparseDataLakeMeter = otel.Meter(sparseDataLakeMeterName)

	putCallSeconds = mustHistogram(
		"sparse_datalake_put_call_seconds",
		"Time a Put/PutStream call blocks, including control-loop and writer-queue backpressure",
	)
	durableWatermarkGauge = mustGauge(
		"sparse_datalake_durable_watermark",
		"Highest key whose object write is crash durable, exclusive (one above the durable watermark)",
	)
	inFlightWritesGauge = mustGauge(
		"sparse_datalake_in_flight_writes",
		"Accepted puts at or above the durable watermark (writer / control-loop backlog)",
	)
	keyCountGauge = mustGauge(
		"sparse_datalake_key_count",
		"Keys in the store: accepted puts not since deleted",
	)
	bytesWrittenCounter = mustCounter(
		"sparse_datalake_bytes_written",
		"Bytes of data objects written by successful puts since the process started",
		"By",
	)
)

func mustHistogram(name, description string) metric.Float64Histogram {
	h, err := sparseDataLakeMeter.Float64Histogram(
		name,
		metric.WithDescription(description),
		metric.WithUnit("s"),
		metric.WithExplicitBucketBoundaries(commonmetrics.LatencyBuckets...),
	)
	if err != nil {
		panic(err)
	}
	return h
}

func mustGauge(name, description string) metric.Int64Gauge {
	g, err := sparseDataLakeMeter.Int64Gauge(
		name,
		metric.WithDescription(description),
		metric.WithUnit("{count}"),
	)
	if err != nil {
		panic(err)
	}
	return g
}

func mustCounter(name string, description string, unit string) metric.Int64Counter {
	c, err := sparseDataLakeMeter.Int64Counter(
		name,
		metric.WithDescription(description),
		metric.WithUnit(unit),
	)
	if err != nil {
		panic(err)
	}
	return c
}

// storeAttrs labels every measurement for one named store in the bucket.
func storeAttrs(storeName string) metric.MeasurementOption {
	return metric.WithAttributes(attribute.String("store", storeName))
}

func clampToInt64(value uint64) int64 {
	if value > math.MaxInt64 {
		return math.MaxInt64
	}
	return int64(value)
}

// recordPutCall records how long a Put/PutStream call blocked.
func recordPutCall(store metric.MeasurementOption, d time.Duration) {
	putCallSeconds.Record(context.Background(), d.Seconds(), store)
}

// reportWatermarks records the durable watermark and how many accepted puts are not yet durable.
func reportWatermarks(store metric.MeasurementOption, nextKey, durableWatermark uint64) {
	ctx := context.Background()
	inFlight := nextKey - min(durableWatermark, nextKey)
	durableWatermarkGauge.Record(ctx, clampToInt64(durableWatermark), store)
	inFlightWritesGauge.Record(ctx, clampToInt64(inFlight), store)
}

// reportKeyCount records the number of keys in the store.
func reportKeyCount(store metric.MeasurementOption, keyCount uint64) {
	keyCountGauge.Record(context.Background(), clampToInt64(keyCount), store)
}

// recordBytesWritten records the size of a data object a put wrote.
func recordBytesWritten(store metric.MeasurementOption, bytes int64) {
	bytesWrittenCounter.Add(context.Background(), bytes, store)
}
