package rootmulti

import (
	"bytes"
	"context"
	"sync"
	"testing"

	protoio "github.com/gogo/protobuf/io"
	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/otel"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"

	sctypes "github.com/sei-protocol/sei-chain/sei-db/state_db/sc/types"
)

var (
	metricReaderOnce sync.Once
	metricReader     *sdkmetric.ManualReader
)

// installMetricReader returns a manual reader that receives this package's instruments. It is shared by
// every test in the package, because the global meter provider forwards instruments created before its
// first install only to that first provider.
func installMetricReader() *sdkmetric.ManualReader {
	metricReaderOnce.Do(func() {
		metricReader = sdkmetric.NewManualReader()
		otel.SetMeterProvider(sdkmetric.NewMeterProvider(sdkmetric.WithReader(metricReader)))
	})
	return metricReader
}

// collectGauge collects once from reader and returns the value of every data point of the named int64
// gauge.
func collectGauge(t *testing.T, reader *sdkmetric.ManualReader, name string) []int64 {
	t.Helper()
	var collected metricdata.ResourceMetrics
	require.NoError(t, reader.Collect(context.Background(), &collected))

	var values []int64
	for _, scope := range collected.ScopeMetrics {
		for _, m := range scope.Metrics {
			if m.Name != name {
				continue
			}
			gauge, ok := m.Data.(metricdata.Gauge[int64])
			require.True(t, ok, "unexpected data type %T", m.Data)
			for _, point := range gauge.DataPoints {
				values = append(values, point.Value)
			}
		}
	}
	return values
}

// collectTotalNumKeys collects once from reader and returns the
// iavl_total_num_keys value of every store_name data point.
func collectTotalNumKeys(t *testing.T, reader *sdkmetric.ManualReader) map[string]int64 {
	t.Helper()
	var collected metricdata.ResourceMetrics
	require.NoError(t, reader.Collect(context.Background(), &collected))

	values := map[string]int64{}
	for _, scope := range collected.ScopeMetrics {
		for _, m := range scope.Metrics {
			if m.Name != "iavl_total_num_keys" {
				continue
			}
			gauge, ok := m.Data.(metricdata.Gauge[int64])
			require.True(t, ok, "unexpected data type %T", m.Data)
			for _, point := range gauge.DataPoints {
				name, ok := point.Attributes.Value("store_name")
				require.True(t, ok, "data point has no store_name attribute")
				values[name.AsString()] = point.Value
			}
		}
	}
	return values
}

// TestSnapshotReportsZeroKeysForEmptyStore pins that a store exported with no
// nodes is reported with zero keys rather than left unreported. After the EVM
// migration the memiavl evm store is exported empty; a gauge that is never
// re-recorded keeps exporting its pre-migration value.
func TestSnapshotReportsZeroKeysForEmptyStore(t *testing.T) {
	reader := installMetricReader()

	cfg := evmMigratedConfig()
	evmData := newEVMTestData(0x56)
	store, storeKeys := newTestRootMulti(t, t.TempDir(), cfg)
	for block := 1; block <= 3; block++ {
		simulateBlock(t, store, storeKeys, block, evmData)
	}

	var buf bytes.Buffer
	require.NoError(t, store.Snapshot(3, protoio.NewDelimitedWriter(&buf)))
	require.NoError(t, store.Close())

	totals := collectTotalNumKeys(t, reader)
	require.Contains(t, totals, "evm", "empty memiavl evm store must still be reported")
	require.Zero(t, totals["evm"])
	require.Positive(t, totals["flatkv"], "migrated evm keys are reported under flatkv")
}

func TestCommitReportsWriteModeAndBatchSize(t *testing.T) {
	reader := installMetricReader()

	store, storeKeys := newTestRootMulti(t, t.TempDir(), evmMigratedConfig())
	defer func() { _ = store.Close() }()
	require.NoError(t, store.SetMigrationBatchSize(7, false))
	simulateBlock(t, store, storeKeys, 1, newEVMTestData(0x57))

	require.Equal(t, []int64{2}, collectGauge(t, reader, "sc_write_mode"), "evm_migrated is position 2")
	require.Equal(t, []int64{7}, collectGauge(t, reader, "sc_migration_batch_size"))
}

func TestWriteModeValuesAreStable(t *testing.T) {
	for mode, want := range map[sctypes.WriteMode]int{
		sctypes.MemiavlOnly:   0,
		sctypes.MigrateEVM:    1,
		sctypes.EVMMigrated:   2,
		sctypes.MigrateCosmos: 3,
		sctypes.FlatKVOnly:    4,
	} {
		got, ok := sctypes.ChainDistance(sctypes.MemiavlOnly, mode)
		require.True(t, ok, mode)
		require.Equal(t, want, got, "sc_write_mode value for %s is a dashboard contract", mode)
	}
}
