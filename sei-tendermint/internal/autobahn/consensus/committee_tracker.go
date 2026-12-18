package consensus

import (
	"github.com/sei-protocol/sei-chain/sei-tendermint/autobahn/types"
	"github.com/sei-protocol/sei-chain/sei-tendermint/libs/utils"
)

// offlineRoadThreshold is the number of road heights since a validator was last
// seen at which the tracker considers it offline.
const offlineRoadThreshold = 10

// committeeTrackerInner holds the current epoch and each member's last-seen road height.
type committeeTrackerInner struct {
	epoch   *types.Epoch
	heights map[types.PublicKey]types.RoadHeight
}

// tryUpdateEpoch adopts a newer epoch and reports whether epoch is current.
func (inner *committeeTrackerInner) tryUpdateEpoch(epoch *types.Epoch) bool {
	current, next := inner.epoch.EpochIndex(), epoch.EpochIndex()
	if next < current {
		return false
	}
	if next > current {
		inner.updateCommittee(epoch)
	}
	return true
}

func (inner *committeeTrackerInner) updateCommittee(epoch *types.Epoch) {
	lanes := epoch.Committee().Lanes()
	heights := make(map[types.PublicKey]types.RoadHeight, lanes.Len())
	firstHeight := epoch.RoadRange().First
	previous := inner.epoch.Committee()
	for lane := range lanes.All() {
		if height, ok := inner.heights[lane.Validator]; ok && previous.HasLane(lane) {
			heights[lane.Validator] = height
			continue
		}
		// Treat new validators as online from the first height. If they are
		// offline, waiting for their views can slow the start of the epoch.
		// Treating them as offline would avoid that slowdown and would have
		// no economic impact as long as proposers receive no individual rewards.
		heights[lane.Validator] = firstHeight
	}
	inner.epoch = epoch
	inner.heights = heights
}

// committeeTracker tracks a last-seen road height for each validator in the current
// committee, retaining heights for validators that stay across epochs.
type committeeTracker struct {
	inner utils.Mutex[*committeeTrackerInner]
}

// ShouldSkip reports whether to vote to time out the view immediately.
// It returns false for views from past epochs.
// This allows to reduce the latency of unsuccessful views to just 0.5 rtt
// for validators which are offline for a meaningful period of time.
// Byzantine validators can still force the committee to wait the whole timeout
// period, but that WAI since a byzantine validator can always simulate an
// honest validator with bad connection.
// This mechanism achieves the same effect as sei-v2 jailing, just in off-chain setup:
// * offline validators are detected and effectively excluded from the leader schedule
// * once back up, validators can immediately add themselves back to the schedule
// This mechanism has the following advantages:
// * it does not introduce extra hardcoded delay after commit, just for collecting lagging commit votes.
// * byzantine leader cannot unilaterally censor collected commit votes, which determine who is online
func (s *committeeTracker) ShouldSkip(vs types.ViewSpec) bool {
	for inner := range s.inner.Lock() {
		// A stale view should not count as a skip.
		if !inner.tryUpdateEpoch(vs.Epoch) {
			return false
		}
		// Check if enough validators are known to be online.
		// If not, then we should wait for the leader.
		onlineWeight := uint64(0)
		c := inner.epoch.Committee()
		viewHeight := vs.Height()
		for k, h := range inner.heights {
			if h+offlineRoadThreshold > viewHeight {
				onlineWeight += c.Weight(k)
			}
		}
		if onlineWeight < c.CommitQuorum() {
			return false
		}
		// Check if leader is online.
		h, ok := inner.heights[c.Leader(vs.View())]
		return !ok || h+offlineRoadThreshold <= viewHeight
	}
	panic("unreachable")
}

func newCommitteeTracker(epoch *types.Epoch) *committeeTracker {
	inner := &committeeTrackerInner{epoch: epoch}
	inner.updateCommittee(epoch)
	return &committeeTracker{inner: utils.NewMutex(inner)}
}

// Observe records a verified vote's road height for validator.
func (s *committeeTracker) Observe(epoch *types.Epoch, k types.PublicKey, height types.RoadHeight) {
	for inner := range s.inner.Lock() {
		if !inner.tryUpdateEpoch(epoch) {
			return
		}
		if inner.epoch.Committee().Weight(k) > 0 {
			if old, ok := inner.heights[k]; !ok || old < height {
				inner.heights[k] = height
			}
		}
	}
}
