package p2p

import (
	"sync/atomic"

	"github.com/ethereum/go-ethereum/common"
	atypes "github.com/sei-protocol/sei-chain/sei-tendermint/autobahn/types"
	"github.com/sei-protocol/sei-chain/sei-tendermint/libs/utils"
)

// lanePicker picks the lane of an EVM sender among the lanes of the committee it
// was built for. Implementations are immutable and safe for concurrent use.
type lanePicker interface {
	// Pick returns the validator of the first lane, in this picker's order for
	// sender, that reachable accepts, or None when reachable accepts no lane.
	Pick(sender common.Address, reachable func(atypes.PublicKey) bool) utils.Option[atypes.PublicKey]
	// MatchesValidators reports whether committee c has the validators of the
	// committee this picker was built for.
	MatchesValidators(c *atypes.Committee) bool
}

// lanePickerEntry is a lanePicker together with the epoch it serves.
type lanePickerEntry struct {
	epoch  atypes.EpochIndex
	picker lanePicker
	// prev is the entry that this entry replaced, with its own prev set to None,
	// so a cache holds at most two pickers.
	prev utils.Option[*lanePickerEntry]
}

// lookup returns the picker of epoch held by e or by the entry e replaced.
func lookup(e *lanePickerEntry, epoch atypes.EpochIndex) utils.Option[lanePicker] {
	// e is nil until the cache receives its first epoch.
	if e == nil {
		return utils.None[lanePicker]()
	}
	if e.epoch == epoch {
		return utils.Some(e.picker)
	}
	if prev, ok := e.prev.Get(); ok && prev.epoch == epoch {
		return utils.Some(prev.picker)
	}
	return utils.None[lanePicker]()
}

// lanePickerCache holds the lanePickers of the latest epoch it was asked about
// and of the epoch before it. It is safe for concurrent use.
type lanePickerCache struct {
	// newPicker runs under its mutex, so the cache builds one picker at a time.
	newPicker utils.Mutex[func(*atypes.Committee) lanePicker]
	latest    atomic.Pointer[lanePickerEntry]
}

// newLanePickerCache returns a lanePickerCache that builds the lanePicker of
// each epoch's committee with newPicker.
func newLanePickerCache(newPicker func(*atypes.Committee) lanePicker) *lanePickerCache {
	return &lanePickerCache{newPicker: utils.NewMutex(newPicker)}
}

// ForEpoch returns the lanePicker of the committee of epoch e.
func (p *lanePickerCache) ForEpoch(e *atypes.Epoch) lanePicker {
	if picker, ok := lookup(p.latest.Load(), e.EpochIndex()).Get(); ok {
		return picker
	}
	for newPicker := range p.newPicker.Lock() {
		// A caller that waited for the lock may find e already stored. Storing e
		// again would replace the previous epoch's entry with a copy of e.
		latest := p.latest.Load()
		if picker, ok := lookup(latest, e.EpochIndex()).Get(); ok {
			return picker
		}
		next := &lanePickerEntry{epoch: e.EpochIndex()}
		if latest != nil {
			next.prev = utils.Some(&lanePickerEntry{epoch: latest.epoch, picker: latest.picker})
		}
		if latest != nil && latest.picker.MatchesValidators(e.Committee()) {
			// An epoch with the validators of the latest picker keeps that picker, so
			// senders keep their lanes.
			next.picker = latest.picker
		} else {
			next.picker = newPicker(e.Committee())
		}
		p.latest.Store(next)
		return next.picker
	}
	panic("unreachable")
}
