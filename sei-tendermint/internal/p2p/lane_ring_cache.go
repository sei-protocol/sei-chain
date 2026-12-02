package p2p

import (
	"sync/atomic"

	atypes "github.com/sei-protocol/sei-chain/sei-tendermint/autobahn/types"
	"github.com/sei-protocol/sei-chain/sei-tendermint/libs/utils"
)

// laneRingEntry is a laneRing together with the epoch it serves.
type laneRingEntry struct {
	epoch atypes.EpochIndex
	ring  *laneRing
	// prev is the entry that this entry replaced, with its own prev set to None,
	// so a cache holds at most two rings.
	prev utils.Option[*laneRingEntry]
}

// lookup returns the ring of epoch held by e or by the entry e replaced.
func lookup(e *laneRingEntry, epoch atypes.EpochIndex) utils.Option[*laneRing] {
	// e is nil until the cache receives its first epoch.
	if e == nil {
		return utils.None[*laneRing]()
	}
	if e.epoch == epoch {
		return utils.Some(e.ring)
	}
	if prev, ok := e.prev.Get(); ok && prev.epoch == epoch {
		return utils.Some(prev.ring)
	}
	return utils.None[*laneRing]()
}

// laneRingCache holds the laneRings of the latest epoch it was asked about and
// of the epoch before it. It is safe for concurrent use.
type laneRingCache struct {
	// newRing runs under its mutex, so the cache builds one ring at a time.
	newRing utils.Mutex[func(*atypes.Committee) *laneRing]
	latest  atomic.Pointer[laneRingEntry]
}

// newLaneRingCache returns a laneRingCache that builds the laneRing of each
// epoch's committee with newRing.
func newLaneRingCache(newRing func(*atypes.Committee) *laneRing) *laneRingCache {
	return &laneRingCache{newRing: utils.NewMutex(newRing)}
}

// ForEpoch returns the laneRing of the committee of epoch e.
func (p *laneRingCache) ForEpoch(e *atypes.Epoch) *laneRing {
	if ring, ok := lookup(p.latest.Load(), e.EpochIndex()).Get(); ok {
		return ring
	}
	for newRing := range p.newRing.Lock() {
		// A caller that waited for the lock may find e already stored. Storing e
		// again would replace the previous epoch's entry with a copy of e.
		latest := p.latest.Load()
		if ring, ok := lookup(latest, e.EpochIndex()).Get(); ok {
			return ring
		}
		next := &laneRingEntry{epoch: e.EpochIndex()}
		if latest != nil {
			next.prev = utils.Some(&laneRingEntry{epoch: latest.epoch, ring: latest.ring})
		}
		if latest != nil && latest.ring.MatchesValidators(e.Committee()) {
			// An epoch with the validators of the latest ring keeps that ring, so
			// senders keep their lanes.
			next.ring = latest.ring
		} else {
			next.ring = newRing(e.Committee())
		}
		p.latest.Store(next)
		return next.ring
	}
	panic("unreachable")
}
