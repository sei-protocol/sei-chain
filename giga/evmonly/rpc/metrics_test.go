package rpc

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"

	"github.com/sei-protocol/sei-chain/sei-tendermint/libs/utils"
)

// bindTestHeadMetrics rebuilds the request head metrics against a manual reader and restores the
// originals when the test ends, so the test collects only its own measurements.
func bindTestHeadMetrics(t *testing.T) *sdkmetric.ManualReader {
	t.Helper()
	reader := sdkmetric.NewManualReader()
	previous := headMetrics
	t.Cleanup(func() { headMetrics = previous })
	headMetrics = newRequestHeadMetrics(sdkmetric.NewMeterProvider(sdkmetric.WithReader(reader)).Meter(meterName))
	return reader
}

// collectMetric returns the collected metric named name.
func collectMetric(t *testing.T, reader *sdkmetric.ManualReader, name string) metricdata.Metrics {
	t.Helper()
	var rm metricdata.ResourceMetrics
	require.NoError(t, reader.Collect(t.Context(), &rm))
	for _, scope := range rm.ScopeMetrics {
		for _, m := range scope.Metrics {
			if m.Name == name {
				return m
			}
		}
	}
	t.Fatalf("metric %s not collected", name)
	return metricdata.Metrics{}
}

// oldestStateHoldAge returns the collected age of the oldest state hold in progress.
func oldestStateHoldAge(t *testing.T, reader *sdkmetric.ManualReader) time.Duration {
	t.Helper()
	gauge, ok := collectMetric(t, reader, "giga_evmonly_rpc_oldest_state_hold_age").Data.(metricdata.Gauge[float64])
	require.True(t, ok)
	require.Len(t, gauge.DataPoints, 1)
	return time.Duration(gauge.DataPoints[0].Value * float64(time.Second))
}

// The oldest state hold is the one of the request that has held its state longest, for as long as
// that request runs, and is zero once no request holds a state.
func TestOldestStateHoldAgeFollowsTheRequestsHoldingState(t *testing.T) {
	reader := bindTestHeadMetrics(t)
	pins := newHeadPins(&testBackend{
		blockNumber: func() uint64 { return 7 },
		holdState:   func() (int64, func()) { return 7, func() {} },
	})
	require.Zero(t, oldestStateHoldAge(t, reader))

	first, endFirst := context.WithCancel(t.Context())
	requirePinnedHead(t, pins.attach(first), 7)
	time.Sleep(50 * time.Millisecond)
	second, endSecond := context.WithCancel(t.Context())
	defer endSecond()
	secondStarted := time.Now()
	requirePinnedHead(t, pins.attach(second), 7)
	require.GreaterOrEqual(t, oldestStateHoldAge(t, reader), 50*time.Millisecond)

	// Once the first request ends, the oldest hold is the second's, which began after secondStarted.
	endFirst()
	require.Eventually(t, func() bool { return oldestStateHoldAge(t, reader) <= time.Since(secondStarted) }, time.Second, time.Millisecond)
	endSecond()
	require.Eventually(t, func() bool { return oldestStateHoldAge(t, reader) == 0 }, time.Second, time.Millisecond)
}

// Each dispatch that resolves its request's head records how long it waited for the head's block to
// be indexed, including a wait its deadline cut short.
func TestReceiptWaitRecordsEachDispatchWait(t *testing.T) {
	reader := bindTestHeadMetrics(t)
	indexed := utils.NewAtomicSend[uint64](6)
	pins := newHeadPins(&testBackend{
		blockNumberUpdates: indexed.Subscribe,
		holdState:          func() (int64, func()) { return 7, func() {} },
	})
	request := t.Context()
	expired, cancel := context.WithTimeout(pins.attach(request), 20*time.Millisecond)
	defer cancel()
	_, err := pinnedHead(expired)
	require.ErrorIs(t, err, context.DeadlineExceeded)

	go func() {
		time.Sleep(30 * time.Millisecond)
		indexed.Store(7)
	}()
	requirePinnedHead(t, pins.attach(request), 7)

	histogram, ok := collectMetric(t, reader, "giga_evmonly_rpc_receipt_wait").Data.(metricdata.Histogram[float64])
	require.True(t, ok)
	require.Len(t, histogram.DataPoints, 1)
	require.Equal(t, uint64(2), histogram.DataPoints[0].Count)
	// The two waits last about 20ms and 30ms; the bound leaves room for the time each took to start.
	require.GreaterOrEqual(t, histogram.DataPoints[0].Sum, (40 * time.Millisecond).Seconds())
}
