package evm

import (
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promauto"
)

// pqMetrics counts signature work on one path: "admission" for submitted transactions and "block" for the
// transactions of a finalized block.
type pqMetrics struct {
	readSeconds, parseSeconds, verifySeconds, verified prometheus.Counter
}

var (
	pqSeconds = promauto.NewCounterVec(prometheus.CounterOpts{
		Name: "giga_pq_seconds_total", Help: "CPU-path time spent on PQ signatures, by path and step.",
	}, []string{"path", "step"})
	pqVerified = promauto.NewCounterVec(prometheus.CounterOpts{
		Name: "giga_pq_verified_total", Help: "PQ signatures checked, by path.",
	}, []string{"path"})
	pqAdmission = newPQMetrics("admission")
	pqBlock     = newPQMetrics("block")

	parsePhase = promauto.NewHistogramVec(prometheus.HistogramOpts{
		Name: "giga_parse_seconds", Help: "Wall time to parse a block's transactions, by step.",
		Buckets: prometheus.ExponentialBuckets(0.001, 2, 14),
	}, []string{"step"})
	parsedTxs = promauto.NewCounterVec(prometheus.CounterOpts{
		Name: "giga_parsed_txs_total", Help: "Transactions of finalized blocks, by whether their sender was already verified at admission.",
	}, []string{"sender"})
)

func newPQMetrics(path string) *pqMetrics {
	return &pqMetrics{readSeconds: pqSeconds.WithLabelValues(path, "read_state"), parseSeconds: pqSeconds.WithLabelValues(path, "parse_key"), verifySeconds: pqSeconds.WithLabelValues(path, "verify"),
		verified: pqVerified.WithLabelValues(path)}
}
