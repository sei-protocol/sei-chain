package consensus

import (
	"testing"

	"github.com/sei-protocol/sei-chain/sei-tendermint/autobahn/types"
	"github.com/sei-protocol/sei-chain/sei-tendermint/libs/utils"
	"github.com/sei-protocol/sei-chain/sei-tendermint/libs/utils/require"
)

func TestLastSeen(t *testing.T) {
	rng := utils.TestRng()
	a := types.GenSecretKey(rng).Public()
	b := types.GenSecretKey(rng).Public()
	c := types.GenSecretKey(rng).Public()
	committee := utils.OrPanic1(types.NewCommittee(map[types.PublicKey]uint64{a: 2, b: 1, c: 1}))
	epoch := types.NewEpoch(0, 10, committee, types.DefaultEpochParams())
	seen := newLastSeen(epoch)

	seen.Observe(epoch, a, 11)
	seen.Observe(epoch, a, 10)
	seen.Observe(epoch, c, 12)

	nextCommittee := utils.OrPanic1(committee.DeriveNext(map[types.PublicKey]uint64{a: 2, b: 1}, 1))
	next := types.NewEpoch(1, epoch.RoadRange().Next, nextCommittee, epoch.Params())
	first := next.RoadRange().First
	seen.Observe(next, b, first+1)
	seen.Observe(epoch, a, 12)
	for inner := range seen.inner.Lock() {
		require.Equal(t, next, inner.epoch)
		require.Equal(t, types.RoadHeight(11), inner.heights[a])
		require.Equal(t, first+1, inner.heights[b])
		require.Len(t, inner.heights, 2)
	}
}

func TestLastSeenShouldSkip(t *testing.T) {
	rng := utils.TestRng()
	keys := rng.GenSliceN(4, types.GenSecretKey)
	weights := make(map[types.PublicKey]uint64, len(keys))
	for _, k := range keys {
		weights[k.Public()] = 1
	}
	committee := utils.OrPanic1(types.NewCommittee(weights))
	epoch := types.NewEpoch(0, 10, committee, types.DefaultEpochParams())
	seen := newLastSeen(epoch)
	spec := types.ViewSpec{ConsensusSpec: types.ConsensusSpec{Epoch: epoch}}
	view := spec.View()
	leader := committee.Leader(view)

	require.False(t, seen.ShouldSkip(spec))
	for _, k := range keys {
		if validator := k.Public(); validator != leader {
			seen.Observe(epoch, validator, view.Height)
		}
	}
	require.True(t, seen.ShouldSkip(spec))

	seen.Observe(epoch, leader, view.Height)
	require.False(t, seen.ShouldSkip(spec))
}
