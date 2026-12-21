package metrics

import (
	"github.com/sei-protocol/sei-chain/sei-tendermint/autobahn/types"
	"github.com/sei-protocol/sei-chain/sei-tendermint/libs/utils"
	"github.com/sei-protocol/sei-chain/sei-tendermint/libs/utils/prometheus"
)

const MetricsNamespace = "tendermint"
const MetricsSubsystem = "internal_autobahn_data"

//go:generate go run github.com/sei-protocol/sei-chain/sei-tendermint/scripts/metricsgen -struct=metrics
type metrics struct {
	// latency of resource processing up from production to the given stage
	latency prometheus.HistogramVec `metrics_labels:"resource,stage" metrics_buckets:"exp(0.001, 1.5, 30)"`
	// latency of resource processing from the block becoming executable, with it and every earlier block held in full, to its execution
	receiveToExecuteLatency prometheus.HistogramVec `metrics_labels:"resource" metrics_buckets:"exp(0.005, 1.3, 30)"`
	// Next block to process in the given stage.
	nextBlock prometheus.GaugeIntVec `metrics_labels:"stage"`
	// Epoch index of the road of the highest persisted AppQC.
	appQCEpoch prometheus.GaugeIntVec `metrics_name:"app_qc_epoch"`
	// size of executed transactions in bytes
	txSize prometheus.HistogramVec `metrics_buckets:"none"`
}

type stageMetrics[T any] struct {
	Receive T
	Execute T
	Certify T
	Evict   T
}

// nextBlockMetrics are the next_block gauges.
type nextBlockMetrics struct {
	QC      *prometheus.GaugeInt
	Receive *prometheus.GaugeInt
	Execute *prometheus.GaugeInt
	Certify *prometheus.GaugeInt
	Evict   *prometheus.GaugeInt
}

func newNextBlockMetrics() nextBlockMetrics {
	return nextBlockMetrics{
		QC:      Global.nextBlockAt("qc"),
		Receive: Global.nextBlockAt("receive"),
		Execute: Global.nextBlockAt("execute"),
		Certify: Global.nextBlockAt("certify"),
		Evict:   Global.nextBlockAt("evict"),
	}
}

func newStageMetrics[T any](gen func(stage string) T) stageMetrics[T] {
	return stageMetrics[T]{
		Receive: gen("receive"),
		Execute: gen("execute"),
		Certify: gen("certify"),
		Evict:   gen("evict"),
	}
}

type Metrics struct {
	NextBlock    nextBlockMetrics
	BlockLatency stageMetrics[*prometheus.Histogram]
	TxLatency    stageMetrics[*prometheus.Histogram]
	// BlockReceiveToExecute and TxReceiveToExecute measure, on this node's clock, from a
	// block becoming executable, when it and every earlier block are held in full, to its
	// execution.
	BlockReceiveToExecute *prometheus.Histogram
	TxReceiveToExecute    *prometheus.Histogram
	// TxSize has no finite buckets; it exports count and sum only.
	TxSize *prometheus.Histogram
}

// SetAppQCEpoch sets app_qc_epoch to the epoch index of the road of the highest persisted AppQC.
// The series does not exist until the first call.
func (*Metrics) SetAppQCEpoch(epoch types.EpochIndex) {
	Global.appQCEpochAt().Set(utils.Clamp[int64](epoch))
}

func Get() *Metrics {
	return &Metrics{
		NextBlock:             newNextBlockMetrics(),
		BlockLatency:          newStageMetrics(func(stage string) *prometheus.Histogram { return Global.latencyAt("blocks", stage) }),
		TxLatency:             newStageMetrics(func(stage string) *prometheus.Histogram { return Global.latencyAt("txs", stage) }),
		BlockReceiveToExecute: Global.receiveToExecuteLatencyAt("blocks"),
		TxReceiveToExecute:    Global.receiveToExecuteLatencyAt("txs"),
		TxSize:                Global.txSizeAt(),
	}
}
