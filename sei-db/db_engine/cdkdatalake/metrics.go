package cdkdatalake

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
	cdkDataLakeMeterName = "seidb_cdkdatalake"

	// How often queue depths and watermarks are sampled for gauges.
	metricsSampleIntervalSeconds = 5
)

var (
	cdkDataLakeMeter = otel.Meter(cdkDataLakeMeterName)

	putCallSeconds = mustHistogram(
		"cdk_datalake_put_call_seconds",
		"Time a Put/PutStream call blocks, including control-loop and writer-queue backpressure",
	)
	durableWatermarkGauge = mustGauge(
		"cdk_datalake_durable_watermark",
		"Highest key whose object write is crash durable, exclusive (one above the durable watermark)",
	)
	inFlightWritesGauge = mustGauge(
		"cdk_datalake_in_flight_writes",
		"Accepted puts at or above the durable watermark (writer / control-loop backlog)",
	)
)

func mustHistogram(name, description string) metric.Float64Histogram {
	h, err := cdkDataLakeMeter.Float64Histogram(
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
	g, err := cdkDataLakeMeter.Int64Gauge(
		name,
		metric.WithDescription(description),
		metric.WithUnit("{count}"),
	)
	if err != nil {
		panic(err)
	}
	return g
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
