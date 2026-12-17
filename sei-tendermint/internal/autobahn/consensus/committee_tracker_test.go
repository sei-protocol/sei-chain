package consensus

import (
	"testing"

	"github.com/sei-protocol/sei-chain/sei-tendermint/autobahn/types"
	"github.com/sei-protocol/sei-chain/sei-tendermint/libs/utils"
	"github.com/sei-protocol/sei-chain/sei-tendermint/libs/utils/require"
)

func TestCommitteeTracker(t *testing.T) {
	rng := utils.TestRng()
	a := types.GenSecretKey(rng).Public()
	b := types.GenSecretKey(rng).Public()
	c := types.GenSecretKey(rng).Public()
	d := types.GenSecretKey(rng).Public()
	committee := utils.OrPanic1(types.NewCommittee(types.TestChainID, map[types.PublicKey]uint64{a: 2, b: 1, c: 1}))
	epoch := types.NewEpoch(0, 10, committee, types.DefaultEpochParams())
	tracker := newCommitteeTracker(epoch)

	tracker.Observe(epoch, a, 11)
	tracker.Observe(epoch, a, 10)
	tracker.Observe(epoch, c, 12)

	nextCommittee := utils.OrPanic1(committee.DeriveNext(map[types.PublicKey]uint64{a: 2, b: 1, d: 1}, 1))
	next := types.NewEpoch(1, epoch.RoadRange().Next, nextCommittee, epoch.Params())
	first := next.RoadRange().First
	tracker.Observe(next, b, first+1)
	tracker.Observe(epoch, a, 12)
	for inner := range tracker.inner.Lock() {
		require.Equal(t, next, inner.epoch)
		require.Equal(t, types.RoadHeight(11), inner.heights[a])
		require.Equal(t, first+1, inner.heights[b])
		require.Equal(t, first, inner.heights[d])
		require.Len(t, inner.heights, 3)
	}
}

func TestCommitteeTrackerShouldSkip(t *testing.T) {
	rng := utils.TestRng()
	keys := rng.GenSliceN(4, types.GenSecretKey)
	weights := make(map[types.PublicKey]uint64, len(keys))
	for _, k := range keys {
		weights[k.Public()] = 1
	}
	committee := utils.OrPanic1(types.NewCommittee(types.TestChainID, weights))
	epoch := types.NewEpoch(0, 10, committee, types.DefaultEpochParams())
	tracker := newCommitteeTracker(epoch)
	spec := types.ViewSpec{ConsensusSpec: types.ConsensusSpec{Epoch: epoch}}

	require.False(t, tracker.ShouldSkip(spec))

	height := epoch.RoadRange().First + offlineRoadThreshold
	spec.CommitQC = utils.Some(commitQCAtRoad(epoch, keys, height-1))
	view := spec.View()
	leader := committee.Leader(view)

	require.False(t, tracker.ShouldSkip(spec))
	for _, k := range keys {
		if validator := k.Public(); validator != leader {
			tracker.Observe(epoch, validator, view.Height)
		}
	}
	require.True(t, tracker.ShouldSkip(spec))

	tracker.Observe(epoch, leader, view.Height)
	require.False(t, tracker.ShouldSkip(spec))

	next := types.NewEpoch(1, epoch.RoadRange().Next, committee, epoch.Params())
	tracker.Observe(next, leader, next.RoadRange().First)
	require.False(t, tracker.ShouldSkip(spec))
}
