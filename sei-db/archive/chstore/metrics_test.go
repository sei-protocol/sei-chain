package chstore

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/otel/metric"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"
)

// testMeter returns a meter on a reader that the test collects.
func testMeter(t *testing.T) (metric.Meter, *sdkmetric.ManualReader) {
	t.Helper()
	reader := sdkmetric.NewManualReader()
	provider := sdkmetric.NewMeterProvider(sdkmetric.WithReader(reader))
	t.Cleanup(func() { require.NoError(t, provider.Shutdown(context.Background())) })
	return provider.Meter("test"), reader
}

// collect returns the data of each metric that reader holds, by name.
func collect(t require.TestingT, reader *sdkmetric.ManualReader) map[string]metricdata.Aggregation {
	var rm metricdata.ResourceMetrics
	require.NoError(t, reader.Collect(context.Background(), &rm))
	data := map[string]metricdata.Aggregation{}
	for _, scope := range rm.ScopeMetrics {
		for _, m := range scope.Metrics {
			data[m.Name] = m.Data
		}
	}
	return data
}

// sum returns the value of the sum name in data.
func sum[N int64 | float64](t require.TestingT, data map[string]metricdata.Aggregation, name string) N {
	s, ok := data[name].(metricdata.Sum[N])
	require.True(t, ok, "no %s", name)
	require.Len(t, s.DataPoints, 1, name)
	return s.DataPoints[0].Value
}

// committedBlock returns the archive_committed_block gauge in data.
func committedBlock(t *testing.T, data map[string]metricdata.Aggregation) int64 {
	t.Helper()
	g, ok := data["archive_committed_block"].(metricdata.Gauge[int64])
	require.True(t, ok, "no archive_committed_block")
	require.Len(t, g.DataPoints, 1)
	return g.DataPoints[0].Value
}

func TestExporterMetricsRecordAFailedWriteAndItsRetry(t *testing.T) {
	cfg := testConfig(t)
	proxy := newFaultProxy(t, cfg.Addr)
	via := cfg
	via.Addr = proxy.addr()
	meter, reader := testMeter(t)
	exporter, err := startExporter(t.Context(), via, testChain, 1, nil, meter)
	require.NoError(t, err)
	t.Cleanup(func() { _ = exporter.Close() })
	data := collect(t, reader)
	require.Zero(t, committedBlock(t, data), "the block before the first, from the start")
	require.Zero(t, sum[int64](t, data, "archive_batch_write_failures"), "exported before the first failure")

	proxy.setMode(proxyDown)
	block := testBlock(1)
	require.NoError(t, exporter.ArchiveBlock(t.Context(), &block))
	// The periodic flush hands the batch over, and its attempts fail.
	require.EventuallyWithT(t, func(c *assert.CollectT) {
		require.Positive(c, sum[int64](c, collect(c, reader), "archive_batch_write_failures"))
	}, 10*time.Second, 50*time.Millisecond)
	data = collect(t, reader)
	require.Zero(t, committedBlock(t, data))
	require.NotContains(t, data, "archive_batch_write_duration", "a failed attempt records no duration")
	proxy.setMode(proxyPass)

	require.Eventually(t, func() bool { return exporter.LatestBlock() == 1 }, 30*time.Second, 50*time.Millisecond)
	require.NoError(t, exporter.Close())
	data = collect(t, reader)
	require.Equal(t, int64(1), committedBlock(t, data))
	duration, ok := data["archive_batch_write_duration"].(metricdata.Histogram[float64])
	require.True(t, ok, "no archive_batch_write_duration")
	require.Len(t, duration.DataPoints, 1)
	require.Equal(t, uint64(1), duration.DataPoints[0].Count, "the one successful attempt")
}

func TestBlockWaitCountsAWaitWhileItLasts(t *testing.T) {
	meter, reader := testMeter(t)
	e := &Exporter{metrics: newExporterMetrics(meter), full: make(chan *batch), free: make(chan *batch, 1), cur: newBatch()}
	t.Cleanup(e.metrics.close)
	require.Zero(t, sum[float64](t, collect(t, reader), "archive_block_wait"), "exported before the first wait")
	block := testBlock(1)
	require.NoError(t, e.cur.add(&block))
	flushed := make(chan struct{})
	go func() {
		defer close(flushed)
		e.flush()
	}()

	// The writer is still busy with the previous batch.
	const busy = 0.1
	require.EventuallyWithT(t, func(c *assert.CollectT) {
		require.GreaterOrEqual(c, sum[float64](c, collect(c, reader), "archive_block_wait"), busy)
	}, 5*time.Second, 10*time.Millisecond, "a wait in progress is counted")
	// The writer hands the previous batch back and takes the next.
	e.free <- newBatch()
	<-e.full
	<-flushed
	require.GreaterOrEqual(t, sum[float64](t, collect(t, reader), "archive_block_wait"), busy, "an ended wait stays counted")
}
