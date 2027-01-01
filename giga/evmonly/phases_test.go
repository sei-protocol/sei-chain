package evmonly

import (
	"fmt"
	"math/big"
	"testing"

	"github.com/ethereum/go-ethereum/crypto"
	"github.com/stretchr/testify/require"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"

	seidbmetrics "github.com/sei-protocol/sei-chain/sei-db/common/metrics"
	abevm "github.com/sei-protocol/sei-chain/sei-tendermint/autobahn/evm"
)

func TestExecutorBlockPhaseMetrics(t *testing.T) {
	for _, workers := range []int{1, 4} {
		t.Run(fmt.Sprintf("workers=%d", workers), func(t *testing.T) {
			reader := sdkmetric.NewManualReader()
			provider := sdkmetric.NewMeterProvider(sdkmetric.WithReader(reader))
			defer func() { require.NoError(t, provider.Shutdown(t.Context())) }()
			snapshot := newMemoryGigaSnapshot(1)
			store := &recordingGigaStore{snapshot: snapshot}
			executor := NewExecutor(Config{OCCWorkers: workers}, withTestStores(store, NewMemoryReceiptStore()))
			defer executor.Close()
			executor.blockPhases = seidbmetrics.NewPhaseTimer(provider.Meter(executorMeterName), "evmonly_block")
			chainID := big.NewInt(testChainID)
			blockCtx := blockContext(chainID)
			blockCtx.Number = 2
			rawTxs := make([]abevm.RawTx, occParallelNoncePrefetchThreshold)
			for i := range rawTxs {
				key, err := crypto.GenerateKey()
				require.NoError(t, err)
				snapshot.setBalance(crypto.PubkeyToAddress(key.PublicKey), big.NewInt(testFundedBalanceWei))
				recipient := testAddress(byte(i + 128)) //nolint:gosec // i is below the 64-sender threshold.
				rawTxs[i] = signLegacyTx(t, key, chainID, 0, &recipient, big.NewInt(1), nil)
			}
			result, err := executor.ExecuteBlock(t.Context(), BlockRequest{Context: blockCtx, Txs: rawTxs})
			require.NoError(t, err)
			defer result.Release()
			collected := collectOCCMetrics(t, reader)
			sum, ok := collected["evmonly_block_phase_duration_seconds_total"].Data.(metricdata.Sum[float64])
			require.True(t, ok)
			phases := make(map[string]float64, len(sum.DataPoints))
			for _, point := range sum.DataPoints {
				phase, ok := point.Attributes.Value("phase")
				require.True(t, ok)
				phases[phase.AsString()] = point.Value
			}
			for _, phase := range []string{
				phaseOpenView, phaseOverlayWait, phaseOrder,
				string(abevm.OrderMetadata), string(abevm.OrderNonceSort), string(abevm.OrderFilter),
				string(abevm.OrderPrioritySort), string(abevm.OrderOutput),
				phaseBeginBlock, phaseExecute, phaseMergeBeginBlock, phaseEndBlock, phaseFinalizeReceipts,
			} {
				require.Contains(t, phases, phase)
				require.GreaterOrEqual(t, phases[phase], float64(0))
			}
			if workers > 1 {
				require.Contains(t, phases, phaseOrderSenders)
				require.Contains(t, phases, phaseOrderNonceFetch)
				require.Contains(t, phases, phaseOCCValidate)
				require.Contains(t, phases, phaseOCCMerge)
			}
		})
	}
}
