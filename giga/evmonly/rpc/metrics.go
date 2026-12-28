package rpc

import (
	"context"
	"sync"
	"time"

	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/metric"

	commonmetrics "github.com/sei-protocol/sei-chain/sei-db/common/metrics"
	"github.com/sei-protocol/sei-chain/sei-tendermint/libs/utils"
)

// meterName is the name of the meter of the EVM-only RPC server's metrics.
const meterName = "giga_evmonly_rpc"

// headMetrics are the metrics of the heads that the EVM-only RPC servers in this process pin.
var headMetrics = newRequestHeadMetrics(otel.Meter(meterName))

// requestHeadMetrics are the metrics of request heads: how long requests hold committed states, and
// how long method calls wait for the receipt store to index the block of their request's head.
type requestHeadMetrics struct {
	receiptWait metric.Float64Histogram
	holds       *stateHolds
}

// newRequestHeadMetrics returns the request head metrics of meter, which reports the age of the
// oldest state hold in progress each time it is collected.
func newRequestHeadMetrics(meter metric.Meter) *requestHeadMetrics {
	m := &requestHeadMetrics{
		receiptWait: utils.OrPanic1(meter.Float64Histogram(
			"giga_evmonly_rpc_receipt_wait",
			metric.WithDescription("Time a method call waited for the receipt store to index the block of the state its request holds, including waits its deadline cut short"),
			metric.WithUnit("s"),
			metric.WithExplicitBucketBoundaries(commonmetrics.LatencyBuckets...),
		)),
		holds: &stateHolds{since: map[uint64]time.Time{}},
	}
	oldestHold := utils.OrPanic1(meter.Float64ObservableGauge(
		"giga_evmonly_rpc_oldest_state_hold_age",
		metric.WithDescription("Time the longest-running request in progress has held its committed state, or 0 when no request holds one"),
		metric.WithUnit("s"),
	))
	utils.OrPanic1(meter.RegisterCallback(func(_ context.Context, o metric.Observer) error {
		o.ObserveFloat64(oldestHold, m.holds.oldest().Seconds())
		return nil
	}, oldestHold))
	return m
}

// stateHolds are the committed-state holds of the requests in progress, by when each started.
type stateHolds struct {
	mu    sync.Mutex
	next  uint64
	since map[uint64]time.Time
}

// track returns release, recording the hold it ends as in progress until it is called.
func (s *stateHolds) track(release func()) func() {
	s.mu.Lock()
	id := s.next
	s.next++
	s.since[id] = time.Now()
	s.mu.Unlock()
	return func() {
		s.mu.Lock()
		delete(s.since, id)
		s.mu.Unlock()
		release()
	}
}

// oldest returns how long the longest-running hold in progress has lasted, or 0 when none is.
func (s *stateHolds) oldest() time.Duration {
	s.mu.Lock()
	defer s.mu.Unlock()
	var oldest time.Duration
	for _, since := range s.since {
		oldest = max(oldest, time.Since(since))
	}
	return oldest
}
