package keeper

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"
)

// useTestKeeperMetrics points the keeper's instruments at a fresh meter for the duration of the
// test and returns the reader that collects them.
func useTestKeeperMetrics(t *testing.T) *sdkmetric.ManualReader {
	t.Helper()
	reader := sdkmetric.NewManualReader()
	provider := sdkmetric.NewMeterProvider(sdkmetric.WithReader(reader))
	previous := wasmKeeperMetrics
	wasmKeeperMetrics = newKeeperMetrics(provider.Meter("wasm_keeper"))
	t.Cleanup(func() {
		wasmKeeperMetrics = previous
		require.NoError(t, provider.Shutdown(context.Background()))
	})
	return reader
}

// int64Histogram returns the data point of the histogram name that reader holds.
func int64Histogram(t *testing.T, reader *sdkmetric.ManualReader, name string) metricdata.HistogramDataPoint[int64] {
	t.Helper()
	var rm metricdata.ResourceMetrics
	require.NoError(t, reader.Collect(context.Background(), &rm))
	for _, scope := range rm.ScopeMetrics {
		for _, m := range scope.Metrics {
			if m.Name != name {
				continue
			}
			h, ok := m.Data.(metricdata.Histogram[int64])
			require.True(t, ok, "%s is not an int64 histogram", name)
			require.Len(t, h.DataPoints, 1, name)
			return h.DataPoints[0]
		}
	}
	require.FailNow(t, "no "+name)
	return metricdata.HistogramDataPoint[int64]{}
}

func TestQuerySmartRecordsSDKGasInAFiniteBucket(t *testing.T) {
	reader := useTestKeeperMetrics(t)
	ctx, keepers := CreateTestInput(t, false, SupportedFeatures)
	example := InstantiateHackatomExampleContract(t, ctx, keepers)

	_, err := keepers.WasmKeeper.QuerySmart(ctx, example.Contract, []byte(`{"verifier":{}}`))
	require.NoError(t, err)

	point := int64Histogram(t, reader, "wasm_contract_query_smart_gas_used")
	require.EqualValues(t, 1, point.Count)
	require.Positive(t, point.Sum)
	require.Less(t, uint64(point.Sum), keepers.WasmKeeper.QueryGasLimit(), "recorded in wasmvm gas rather than SDK gas")
	require.Zero(t, point.BucketCounts[len(point.BucketCounts)-1], "recorded in the +Inf bucket")
}
