package evm

import (
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promauto"
)

// pqMetrics counts signature work on one path: "admission" for submitted transactions and "block" for the
// transactions of a finalized block, and "recheck" for those whose key changed since.
type pqMetrics struct {
	keySeconds, verifySeconds, verified prometheus.Counter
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
	pqRecheck   = newPQMetrics("recheck")

	parsePhase = promauto.NewHistogramVec(prometheus.HistogramOpts{
		Name: "giga_parse_seconds", Help: "Wall time to parse a block's transactions, by step.",
		Buckets: prometheus.ExponentialBuckets(0.001, 2, 14),
	}, []string{"step"})
	parsedTxs = promauto.NewCounterVec(prometheus.CounterOpts{
		Name: "giga_parsed_txs_total", Help: "Transactions of finalized blocks, by whether their sender was already verified at admission.",
	}, []string{"sender"})
)

func newPQMetrics(path string) *pqMetrics {
	return &pqMetrics{keySeconds: pqSeconds.WithLabelValues(path, "load_key"), verifySeconds: pqSeconds.WithLabelValues(path, "verify"),
		verified: pqVerified.WithLabelValues(path)}
}

// BlockStage records how long each stage of executing a finalized block takes: wait_slot, load, parse, warm,
// prepare, wait_turn and execute.
var BlockStage = promauto.NewHistogramVec(prometheus.HistogramOpts{
	Name: "giga_block_stage_seconds", Help: "Wall time of each stage of executing a finalized block.",
	Buckets: prometheus.ExponentialBuckets(0.001, 2, 15),
}, []string{"stage"})

// BlockTxs records how many of a finalized block's transactions reach execution, which is what the block
// carries less the ones the parser refused (tendermint_internal_autobahn_execution_dropped_txs). What
// execution then makes of them is giga_evmonly_txs_executed_total, by status.
var BlockTxs = promauto.NewHistogram(prometheus.HistogramOpts{
	Name: "giga_block_txs", Help: "Transactions per finalized block that reach execution.", Buckets: prometheus.ExponentialBuckets(250, 2, 12),
})

// ObserveStage records the time since start under stage and returns the current time.
func ObserveStage(stage string, start time.Time) time.Time {
	now := time.Now()
	BlockStage.WithLabelValues(stage).Observe(now.Sub(start).Seconds())
	return now
}
