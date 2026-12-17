package receiptsim

import (
	"sync/atomic"
	"time"

	"go.opentelemetry.io/otel/metric"
)

// queryKind names the receipt store read a client issues.
type queryKind int

// The query kinds, one per receipt store read.
const (
	// GetBlockReceipts() of each new block.
	queryBlockReceipts queryKind = 0

	// FilterLogs() of every log in each new block.
	queryLogs queryKind = 1

	// GetReceipt() of a randomly chosen recent transaction.
	queryTransactionReceipt queryKind = 2

	// GetBlockHeaderWithTxHashes() of each new block.
	queryBlockTxHashes queryKind = 3

	// The number of query kinds.
	queryKindCount = 4
)

// queryStats records one query kind's measurements, for the console and for Prometheus. It is safe for
// concurrent use.
type queryStats struct {
	// The latency of every query.
	latencies latencyHistogram

	// The number of queries whose result did not match what was written.
	errors atomic.Uint64

	// The first error counted in errors, or nil.
	firstError atomic.Pointer[error]

	// The furthest a client trailed the head since the last TakeMaxLag(), in blocks.
	maxLag atomic.Uint64

	// The number of blocks clients skipped to reach the head.
	skipped atomic.Uint64

	// The kind's metric attributes.
	attributes metric.MeasurementOption

	// The benchmark's instruments.
	metrics *ReceiptsimMetrics
}

// newQueryStats returns empty stats for kind.
func newQueryStats(kind queryKind, metrics *ReceiptsimMetrics) *queryStats {
	return &queryStats{
		attributes: QueryAttributes(kind.String()),
		metrics:    metrics,
	}
}

// String returns the name of the receipt store read the kind issues.
func (k queryKind) String() string {
	switch k {
	case queryBlockReceipts:
		return "GetBlockReceipts"
	case queryLogs:
		return "FilterLogs"
	case queryTransactionReceipt:
		return "GetReceipt"
	case queryBlockTxHashes:
		return "GetBlockHeaderWithTxHashes"
	}
	return "unknown"
}

// RecordQuery records one query's latency.
func (s *queryStats) RecordQuery(latency time.Duration) {
	s.latencies.Record(latency)
	s.metrics.ReportQuery(s.attributes, latency)
}

// RecordLag records how many blocks a client trailed the head by when it issued a query.
func (s *queryStats) RecordLag(lag uint64) {
	for current := s.maxLag.Load(); lag > current; current = s.maxLag.Load() {
		if s.maxLag.CompareAndSwap(current, lag) {
			break
		}
	}
	s.metrics.ReportLag(s.attributes, lag)
}

// RecordSkipped records blocks a client skipped, never reading them, to reach the head. A client records 0 for each
// read that skipped nothing.
func (s *queryStats) RecordSkipped(blocks uint64) {
	s.skipped.Add(blocks)
	s.metrics.ReportSkipped(s.attributes, blocks)
}

// RecordError records a query whose result did not match what was written.
func (s *queryStats) RecordError(err error) {
	s.errors.Add(1)
	s.firstError.CompareAndSwap(nil, &err)
	s.metrics.ReportQueryError(s.attributes)
}

// Latencies returns the latencies recorded so far.
func (s *queryStats) Latencies() latencySnapshot {
	return s.latencies.Snapshot()
}

// Errors returns the number of queries whose result did not match what was written, and the first of them, or
// nil.
func (s *queryStats) Errors() (uint64, error) {
	if first := s.firstError.Load(); first != nil {
		return s.errors.Load(), *first
	}
	return s.errors.Load(), nil
}

// Skipped returns the number of blocks clients skipped to reach the head.
func (s *queryStats) Skipped() uint64 {
	return s.skipped.Load()
}

// TakeMaxLag returns the furthest a client trailed the head since the previous call.
func (s *queryStats) TakeMaxLag() uint64 {
	return s.maxLag.Swap(0)
}
