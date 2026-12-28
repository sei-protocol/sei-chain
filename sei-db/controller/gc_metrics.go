package controller

import (
	"context"
	"math"

	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/metric"
)

const gcMeterName = "seidb_storage_gc"

var (
	gcMeter = otel.Meter(gcMeterName)

	gcPruneCycles = must(gcMeter.Int64Counter(
		"storage_gc_prune_cycles",
		metric.WithDescription("Number of prune cycles the storage garbage collector has run"),
		metric.WithUnit("{count}"),
	))

	gcPruneHeight = must(gcMeter.Int64Gauge(
		"storage_gc_prune_height",
		metric.WithDescription("Height the last prune cycle let every store prune below, before each store's lookback window"),
		metric.WithUnit("{height}"),
	))

	gcStorePruneHeights = must(gcMeter.Int64Gauge(
		"storage_gc_store_prune_heights",
		metric.WithDescription("Height the last prune cycle handed each store, after its lookback window"),
		metric.WithUnit("{height}"),
	))
)

// recordMetrics records that a prune cycle ran, and the rollback floor every store prunes below.
func recordMetrics(rollbackFloor uint64) {
	ctx := context.Background()
	gcPruneCycles.Add(ctx, 1)
	gcPruneHeight.Record(ctx, clampToInt64(rollbackFloor))
}

// recordStorePruneHeight records the pruning height store was handed.
func recordStorePruneHeight(store string, pruneHeight uint64) {
	gcStorePruneHeights.Record(context.Background(), clampToInt64(pruneHeight),
		metric.WithAttributes(attribute.String("store", store)))
}

func clampToInt64(v uint64) int64 {
	if v > math.MaxInt64 {
		return math.MaxInt64
	}
	return int64(v)
}

func must[V any](v V, err error) V {
	if err != nil {
		panic(err)
	}
	return v
}
