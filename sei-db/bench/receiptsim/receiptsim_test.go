package receiptsim

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"
)

// testConfig returns a configuration for a short run in dir with every kind of client, and pruning that runs
// during it.
func testConfig(dir string) *ReceiptsimConfig {
	config := DefaultReceiptsimConfig()
	config.TransactionsPerBlock = 50
	config.MaxTps = 50 * 200
	config.NumberOfErc20Contracts = 10
	config.SetupBlocks = 20
	config.RetentionBlocks = 100
	config.PruneIntervalSeconds = 1
	config.BlockReceiptsClients = 2
	config.LogsClients = 2
	config.TransactionReceiptClients = 2
	config.BlockTxHashesClients = 2
	config.TransactionReceiptLookbackBlocks = 10
	config.LittMetricsEnabled = false
	config.DataDir = dir
	config.CannedRandomSize = 1 << 20
	config.MaxRuntimeSeconds = 3
	config.ConsoleUpdateIntervalSeconds = 0
	config.MetricsAddr = ""
	config.BackgroundMetricsScrapeInterval = 0
	return config
}

// runReceiptsim runs the benchmark described by config to completion, and returns what it measured.
func runReceiptsim(t *testing.T, config *ReceiptsimConfig) RunSummary {
	sim, err := NewReceiptsim(context.Background(), config, NewReceiptsimMetrics())
	require.NoError(t, err)
	summary, err := sim.Wait()
	require.NoError(t, err)
	return summary
}

// requireEveryQueryKindServed checks that every kind of client issued reads and every result matched what was
// written.
func requireEveryQueryKindServed(t *testing.T, summary RunSummary) {
	require.Len(t, summary.Queries, queryKindCount)
	for name, query := range summary.Queries {
		require.Positive(t, query.Queries, name)
		require.Zero(t, query.Errors, name)
	}
}

func TestReceiptsimServesEveryQueryKind(t *testing.T) {
	summary := runReceiptsim(t, testConfig(t.TempDir()))
	require.Equal(t, uint64(1), summary.FirstBlock)
	require.Positive(t, summary.BlocksWritten)
	requireEveryQueryKindServed(t, summary)
}

func TestReceiptsimResumesWhereThePreviousRunStopped(t *testing.T) {
	config := testConfig(t.TempDir())
	first := runReceiptsim(t, config)
	second := runReceiptsim(t, config)
	require.Equal(t, first.Head+1, second.FirstBlock)
	require.Greater(t, second.Head, first.Head)
	requireEveryQueryKindServed(t, second)
}
