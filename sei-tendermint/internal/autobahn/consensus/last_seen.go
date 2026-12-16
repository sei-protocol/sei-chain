package consensus

import (
	"github.com/sei-protocol/sei-chain/sei-tendermint/autobahn/types"
	"github.com/sei-protocol/sei-chain/sei-tendermint/libs/utils"
)

const offlineRoadThreshold = 10

type lastSeenInner struct {
	epoch   *types.Epoch
	heights map[types.PublicKey]types.RoadHeight
}

func (inner *lastSeenInner) setEpoch(epoch *types.Epoch) {
	if inner.epoch.EpochIndex() < epoch.EpochIndex() {
		inner.epoch = epoch
		for v := range inner.heights {
			if inner.epoch.Committee().Weight(v) <= 0 {
				delete(inner.heights, v)
			}
		}
	}
}

// lastSeen tracks the latest road height observed for each validator in its current epoch.
type lastSeen struct {
	inner utils.Mutex[*lastSeenInner]
}

// Determines whether validator should skip participation in a given view,
// i.e. sign TimeouVote immediately instead of waiting for view timeout.
// This is an off-chain equivalent of sei-v2 jailing:
// validators which have not been seen (no vote from them was received)
// for a couple of heights are effectively removed from the leader schedule
// (i.e. locally, other validators shorten their view to 0s).
// NOTE: this is a best-effort mechanism for detecting offline validators,
// not byzantine validators.
func (s *lastSeen) ShouldSkip(vs types.ViewSpec) bool {
	for inner := range s.inner.Lock() {
		inner.setEpoch(vs.Epoch)
		// If vs is not the current epoch, then skip.
		if inner.epoch.EpochIndex() != vs.Epoch.EpochIndex() {
			return true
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

func newLastSeen(epoch *types.Epoch) *lastSeen {
	return &lastSeen{inner: utils.NewMutex(&lastSeenInner{
		epoch:   epoch,
		heights: map[types.PublicKey]types.RoadHeight{},
	})}
}

// Observe records a verified vote's road height for validator.
func (s *lastSeen) Observe(epoch *types.Epoch, k types.PublicKey, height types.RoadHeight) {
	for inner := range s.inner.Lock() {
		inner.setEpoch(epoch)
		if inner.epoch.EpochIndex() != epoch.EpochIndex() {
			return
		}
		if inner.epoch.Committee().Weight(k) > 0 {
			if old, ok := inner.heights[k]; !ok || old < height {
				inner.heights[k] = height
			}
		}
	}
}
