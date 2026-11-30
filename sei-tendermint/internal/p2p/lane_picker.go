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

// lanePickerEntry is a lanePicker together with the committee it was built for.
type lanePickerEntry struct {
	committee *atypes.Committee
	picker    lanePicker
	// prev is the entry that this entry replaced, with its own prev unset, so a
	// cache holds at most two pickers.
	prev *lanePickerEntry
}

// lookup returns the picker of committee c held by e or by the entry e replaced.
func (e *lanePickerEntry) lookup(c *atypes.Committee) utils.Option[lanePicker] {
	// e is nil until the cache receives its first committee.
	if e == nil {
		return utils.None[lanePicker]()
	}
	if e.committee == c {
		return utils.Some(e.picker)
	}
	if e.prev != nil && e.prev.committee == c {
		return utils.Some(e.prev.picker)
	}
	return utils.None[lanePicker]()
}

// lanePickerCache holds the lanePickers of the latest committee it was asked
// about and of the committee before it. It is safe for concurrent use.
type lanePickerCache struct {
	// newPicker runs under its mutex, so the cache builds one picker at a time.
	newPicker utils.Mutex[func(*atypes.Committee) lanePicker]
	latest    atomic.Pointer[lanePickerEntry]
}

// newLanePickerCache returns a lanePickerCache that builds the lanePicker of
// each committee with newPicker.
func newLanePickerCache(newPicker func(*atypes.Committee) lanePicker) *lanePickerCache {
	return &lanePickerCache{newPicker: utils.NewMutex(newPicker)}
}

// ForCommittee returns the lanePicker of committee c.
func (p *lanePickerCache) ForCommittee(c *atypes.Committee) lanePicker {
	if picker, ok := p.latest.Load().lookup(c).Get(); ok {
		return picker
	}
	for newPicker := range p.newPicker.Lock() {
		// A caller that waited for the lock finds the picker that the caller before
		// it stored, so concurrent callers with one new committee build it once.
		latest := p.latest.Load()
		if picker, ok := latest.lookup(c).Get(); ok {
			return picker
		}
		next := &lanePickerEntry{committee: c}
		if latest != nil {
			next.prev = &lanePickerEntry{committee: latest.committee, picker: latest.picker}
		}
		if latest != nil && latest.picker.MatchesValidators(c) {
			// A committee with the validators of the latest picker keeps that picker, so
			// senders keep their lanes and the next lookup takes the pointer fast path.
			next.picker = latest.picker
		} else {
			next.picker = newPicker(c)
		}
		p.latest.Store(next)
		return next.picker
	}
	panic("unreachable")
}
