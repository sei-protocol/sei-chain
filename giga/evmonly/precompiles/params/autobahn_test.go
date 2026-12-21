package params

import (
	"testing"

	"github.com/stretchr/testify/require"

	atypes "github.com/sei-protocol/sei-chain/sei-tendermint/autobahn/types"
)

// testAutobahn sets every field to a distinct value, so a swapped or mis-offset field fails.
var testAutobahn = Autobahn{
	EpochLength:   108_000,
	ViewTimeout:   1_500_000_000,
	RoadInterval:  150_000_000,
	LaneRangeCap:  10,
	LaneBufferCap: 40,
	MaxGas:        100_000_000,
	MaxGasWanted:  50_000_000,
	MaxTxs:        1000,
}

func TestWriteAutobahnThenRead(t *testing.T) {
	state := newMemState()
	require.False(t, HasAutobahn(state))
	require.Equal(t, Autobahn{}, ReadAutobahn(state), "unwritten params read as zero")

	require.NoError(t, WriteAutobahn(state, testAutobahn))

	require.True(t, HasAutobahn(state))
	require.Equal(t, testAutobahn, ReadAutobahn(state))
	require.ErrorIs(t, WriteAutobahn(state, testAutobahn), errAutobahnWritten)
}

func TestWriteAutobahnRefusesOnceWritten(t *testing.T) {
	state := newMemState()
	require.NoError(t, WriteAutobahn(state, testAutobahn))

	changed := testAutobahn
	changed.EpochLength++
	require.ErrorIs(t, WriteAutobahn(state, changed), errAutobahnWritten)
	require.Equal(t, testAutobahn, ReadAutobahn(state))
}

func TestWriteAutobahnRejectsInvalidParamsAndWritesNothing(t *testing.T) {
	cases := map[string]func(a *Autobahn){
		"epoch_length zero":        func(a *Autobahn) { a.EpochLength = 0 },
		"view_timeout zero":        func(a *Autobahn) { a.ViewTimeout = 0 },
		"road_interval zero":       func(a *Autobahn) { a.RoadInterval = 0 },
		"road_interval >= view":    func(a *Autobahn) { a.RoadInterval = a.ViewTimeout },
		"lane_range_cap zero":      func(a *Autobahn) { a.LaneRangeCap = 0 },
		"lane_buffer_cap < range":  func(a *Autobahn) { a.LaneBufferCap = a.LaneRangeCap - 1 },
		"max_gas zero":             func(a *Autobahn) { a.MaxGas = 0 },
		"max_gas_wanted zero":      func(a *Autobahn) { a.MaxGasWanted = 0 },
		"max_txs zero":             func(a *Autobahn) { a.MaxTxs = 0 },
		"view_timeout over int64":  func(a *Autobahn) { a.ViewTimeout = 1 << 63 },
		"road_interval over int64": func(a *Autobahn) { a.RoadInterval = 1 << 63 },
	}
	for name, mutate := range cases {
		t.Run(name, func(t *testing.T) {
			state := newMemState()
			bad := testAutobahn
			mutate(&bad)
			require.Error(t, WriteAutobahn(state, bad))
			require.False(t, HasAutobahn(state), "nothing is written")
		})
	}
}

func TestWriteAutobahnAcceptsEpochLengthAboveGovernanceCap(t *testing.T) {
	state := newMemState()
	genesis := testAutobahn
	genesis.EpochLength = MaxAutobahnEpochLength + 1
	require.NoError(t, WriteAutobahn(state, genesis))
	require.Equal(t, genesis, ReadAutobahn(state))
}

func TestCheckAutobahnCapsEpochLength(t *testing.T) {
	require.NoError(t, checkAutobahn(testAutobahn.values()))

	atCap := testAutobahn
	atCap.EpochLength = MaxAutobahnEpochLength
	require.NoError(t, checkAutobahn(atCap.values()))

	overCap := testAutobahn
	overCap.EpochLength = MaxAutobahnEpochLength + 1
	require.Error(t, checkAutobahn(overCap.values()))
}

func TestAutobahnRejectsDurationsOverInt64(t *testing.T) {
	a := testAutobahn
	a.ViewTimeout = 1 << 63
	require.ErrorContains(t, a.Validate(), "view_timeout overflows int64")

	a = testAutobahn
	a.RoadInterval = 1 << 63
	require.ErrorContains(t, a.Validate(), "road_interval overflows int64")
}

func TestAutobahnValidateAcceptsTheDefaults(t *testing.T) {
	require.NoError(t, AutobahnFromEpochParams(atypes.DefaultEpochParams()).Validate())
	require.NoError(t, testAutobahn.Validate())
}

func TestAutobahnEpochParamsRoundTrip(t *testing.T) {
	p, err := testAutobahn.ToEpochParams()
	require.NoError(t, err)
	require.Equal(t, testAutobahn, AutobahnFromEpochParams(p))

	back, err := AutobahnFromEpochParams(atypes.DefaultEpochParams()).ToEpochParams()
	require.NoError(t, err)
	require.Equal(t, atypes.DefaultEpochParams().ToBuilder(), back.ToBuilder())
}
