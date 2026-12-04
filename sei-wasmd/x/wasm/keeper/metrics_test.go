package keeper

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/otel"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"
)

func TestQuerySmartGasUsedLandsInAFiniteBucket(t *testing.T) {
	reader := sdkmetric.NewManualReader()
	provider := sdkmetric.NewMeterProvider(sdkmetric.WithReader(reader))
	t.Cleanup(func() { require.NoError(t, provider.Shutdown(context.Background())) })
	otel.SetMeterProvider(provider)

	ctx, keepers := CreateTestInput(t, false, SupportedFeatures)
	example := InstantiateHackatomExampleContract(t, ctx, keepers)
	_, err := keepers.WasmKeeper.QuerySmart(ctx, example.Contract, []byte(`{"verifier":{}}`))
	require.NoError(t, err)

	var rm metricdata.ResourceMetrics
	require.NoError(t, reader.Collect(context.Background(), &rm))
	var hist metricdata.Histogram[int64]
	found := false
	for _, scope := range rm.ScopeMetrics {
		for _, m := range scope.Metrics {
			if m.Name == "wasm_contract_query_smart_gas_used" {
				hist, found = m.Data.(metricdata.Histogram[int64])
			}
		}
	}
	require.True(t, found, "no wasm_contract_query_smart_gas_used histogram")
	require.Len(t, hist.DataPoints, 1)
	dp := hist.DataPoints[0]
	require.EqualValues(t, 1, dp.Count)
	require.Positive(t, dp.Sum)
	require.Less(t, uint64(dp.Sum), keepers.WasmKeeper.QueryGasLimit(), "recorded in wasmvm gas rather than SDK gas")
	require.Zero(t, dp.BucketCounts[len(dp.BucketCounts)-1], "observation fell into the +Inf bucket")
}
