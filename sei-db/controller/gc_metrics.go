package controller

import (
	"context"
	"math"
	"time"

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

	gcStaleViews = must(gcMeter.Int64Gauge(
		"storage_gc_stale_views",
		metric.WithDescription("Number of read views held longer than the stale threshold"),
		metric.WithUnit("{count}"),
	))

	gcOldestStaleViewAge = must(gcMeter.Float64Gauge(
		"storage_gc_oldest_stale_view_age",
		metric.WithDescription("Age of the oldest read view held past the stale threshold, or 0 if none"),
		metric.WithUnit("s"),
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

// recordStaleViews records how many read views are held longer than the stale threshold, and the age of the oldest.
func recordStaleViews(count int, oldestAge time.Duration) {
	ctx := context.Background()
	gcStaleViews.Record(ctx, int64(count))
	gcOldestStaleViewAge.Record(ctx, oldestAge.Seconds())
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
