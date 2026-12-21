package data

import (
	"testing"

	"github.com/prometheus/client_golang/prometheus"
	dto "github.com/prometheus/client_model/go"
	abevm "github.com/sei-protocol/sei-chain/sei-tendermint/autobahn/evm"
	"github.com/sei-protocol/sei-chain/sei-tendermint/autobahn/types"
	"github.com/sei-protocol/sei-chain/sei-tendermint/internal/autobahn/epoch"
	"github.com/sei-protocol/sei-chain/sei-tendermint/libs/utils"
	tmprometheus "github.com/sei-protocol/sei-chain/sei-tendermint/libs/utils/prometheus"
	"github.com/sei-protocol/sei-chain/sei-tendermint/libs/utils/require"
)

// gathered reads one series from the default registry. A missing label set is 0.
func gathered(t *testing.T, name string, labels map[string]string) int64 {
	t.Helper()
	families, err := prometheus.DefaultGatherer.Gather()
	require.NoError(t, err)
	for _, fam := range families {
		if fam.GetName() != name {
			continue
		}
		for _, m := range fam.GetMetric() {
			got := map[string]string{}
			for _, lp := range m.GetLabel() {
				got[lp.GetName()] = lp.GetValue()
			}
			if len(got) != len(labels) {
				continue
			}
			match := true
			for k, v := range labels {
				if got[k] != v {
					match = false
					break
				}
			}
			if !match {
				continue
			}
			if c := m.GetCounter(); c != nil {
				return int64(c.GetValue())
			}
			return int64(m.GetGauge().GetValue())
		}
		return 0
	}
	return 0
}

func TestPushPartialBlock_RecordsNextBlockQC(t *testing.T) {
	ctx := t.Context()
	rng := utils.TestRng()
	registry, keys := epoch.GenRegistry(rng, 3)
	ep0 := registry.MustEpoch(0)
	store := newTestBlockStore(t, t.TempDir())
	qc1, blocks1 := TestCommitQC(rng, ep0, keys, utils.None[*types.CommitQC]())
	writeToBlockStore(t, store, []*types.FullCommitQC{qc1}, [][]*types.LaneBlock{blocks1})

	state := newTestState(t, &Config{App: abevm.TestEpochApp(registry)}, store)
	require.Equal(t, int64(qc1.Height()+1), gathered(t, "tendermint_internal_autobahn_data_next_block", map[string]string{"stage": "qc"}))

	qc2, _ := TestCommitQC(rng, ep0, keys, utils.Some(qc1.QC()))
	require.NoError(t, state.PushPartialBlock(ctx, qc2, nil))
	require.Equal(t, int64(qc2.Height()+1), gathered(t, "tendermint_internal_autobahn_data_next_block", map[string]string{"stage": "qc"}))

	require.NoError(t, state.PushPartialBlock(ctx, qc2, nil))
	require.Equal(t, int64(qc2.Height()+1), gathered(t, "tendermint_internal_autobahn_data_next_block", map[string]string{"stage": "qc"}))
}

// sampleCount returns how many observations h holds.
func sampleCount(t *testing.T, h *tmprometheus.Histogram) uint64 {
	t.Helper()
	var m dto.Metric
	require.NoError(t, h.Write(&m))
	return m.GetHistogram().GetSampleCount()
}

func TestPushAppHashRecordsReceiveToExecuteLatency(t *testing.T) {
	ctx := t.Context()
	rng := utils.TestRng()
	registry, keys := epoch.GenRegistry(rng, 3)
	state := newTestState(t, &Config{App: abevm.TestEpochApp(registry)}, newTestBlockStore(t, t.TempDir()))
	qc, blocks := TestCommitQC(rng, registry.MustEpoch(0), keys, utils.None[*types.CommitQC]())
	var txs uint64
	for _, b := range blocks {
		txs += uint64(len(b.Payload().Txs()))
	}
	m := state.metrics
	blocksBefore, txsBefore := sampleCount(t, m.BlockReceiveToExecute), sampleCount(t, m.TxReceiveToExecute)

	require.NoError(t, state.PushPartialBlock(ctx, qc, TestBlockMap(blocks)))
	require.NoError(t, pushAppHashesRunning(ctx, state, rng, qc.Height(), qc.Height()+1))

	require.Equal(t, uint64(len(blocks)), sampleCount(t, m.BlockReceiveToExecute)-blocksBefore)
	require.Equal(t, txs, sampleCount(t, m.TxReceiveToExecute)-txsBefore)
}

func TestPushAppHashRecordsReceiveToExecuteLatencyForReplayedBlocks(t *testing.T) {
	ctx := t.Context()
	rng := utils.TestRng()
	registry, keys := epoch.GenRegistry(rng, 3)
	store := newTestBlockStore(t, t.TempDir())
	qc, blocks := TestCommitQC(rng, registry.MustEpoch(0), keys, utils.None[*types.CommitQC]())
	writeToBlockStore(t, store, []*types.FullCommitQC{qc}, [][]*types.LaneBlock{blocks})
	state := newTestState(t, &Config{App: abevm.TestEpochApp(registry)}, store)
	m := state.metrics
	before := sampleCount(t, m.BlockReceiveToExecute)

	require.NoError(t, pushAppHashesRunning(ctx, state, rng, qc.Height(), qc.Height()+1))

	require.Equal(t, uint64(len(blocks)), sampleCount(t, m.BlockReceiveToExecute)-before)
}
