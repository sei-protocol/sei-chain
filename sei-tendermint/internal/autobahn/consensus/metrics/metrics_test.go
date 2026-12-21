package metrics

import (
	"testing"

	dto "github.com/prometheus/client_model/go"

	"github.com/sei-protocol/sei-chain/sei-tendermint/autobahn/types"
	"github.com/sei-protocol/sei-chain/sei-tendermint/libs/utils"
	"github.com/sei-protocol/sei-chain/sei-tendermint/libs/utils/prometheus"
	"github.com/sei-protocol/sei-chain/sei-tendermint/libs/utils/require"
)

func TestObserveTimeoutAndCommit(t *testing.T) {
	rng := utils.TestRng()
	a := types.GenSecretKey(rng).Public()
	b := types.GenSecretKey(rng).Public()

	m := Get()
	addr := func(k types.PublicKey) string { return k.ED25519().Address().String() }
	timeoutsA := counterValue(Global.timeoutsAt(addr(a)))
	timeoutsB := counterValue(Global.timeoutsAt(addr(b)))
	commitsA := counterValue(Global.commitsAt(addr(a)))

	m.TimeoutsInc(a)
	m.TimeoutsInc(a)
	m.TimeoutsInc(b)
	m.CommitsInc(a)

	require.Equal(t, timeoutsA+2, counterValue(Global.timeoutsAt(addr(a))))
	require.Equal(t, timeoutsB+1, counterValue(Global.timeoutsAt(addr(b))))
	require.Equal(t, commitsA+1, counterValue(Global.commitsAt(addr(a))))

	votesProposal := counterValue(Global.timeoutVotesAt(addr(a), PhaseNoProposal))
	votesCommit := counterValue(Global.timeoutVotesAt(addr(a), PhaseNoCommit))
	m.TimeoutVotesInc(a, PhaseNoProposal)
	m.TimeoutVotesInc(a, PhaseNoCommit)
	require.Equal(t, votesProposal+1, counterValue(Global.timeoutVotesAt(addr(a), PhaseNoProposal)))
	require.Equal(t, votesCommit+1, counterValue(Global.timeoutVotesAt(addr(a), PhaseNoCommit)))

	prepareCounter := Global.votesIngestedAt(string(VotePrepare), addr(a))
	prepare := counterValue(prepareCounter)
	m.VotesIngestedInc(VotePrepare, a)
	m.VotesIngestedInc(VotePrepare, a)
	require.Equal(t, prepare+2, counterValue(prepareCounter))
}

func TestViewsSkippedInc(t *testing.T) {
	rng := utils.TestRng()
	leader := types.GenSecretKey(rng).Public()
	otherLeader := types.GenSecretKey(rng).Public()
	counter := Global.viewsSkippedAt(leader.ED25519().Address().String())
	other := Global.viewsSkippedAt(otherLeader.ED25519().Address().String())
	before := counterValue(counter)
	otherBefore := counterValue(other)
	Get().ViewsSkippedInc(leader)
	require.Equal(t, before+1, counterValue(counter))
	require.Equal(t, otherBefore, counterValue(other))
}

func counterValue(c *prometheus.CounterInt) int64 {
	var m dto.Metric
	if err := c.Write(&m); err != nil {
		return 0
	}
	return int64(m.GetCounter().GetValue())
}

func TestSetView(t *testing.T) {
	Get().ViewNumber.Set(2)
	require.Equal(t, int64(2), gaugeValue(Get().ViewNumber))
}

func gaugeValue(g *prometheus.GaugeInt) int64 {
	var m dto.Metric
	if err := g.Write(&m); err != nil {
		return 0
	}
	return int64(m.GetGauge().GetValue())
}
