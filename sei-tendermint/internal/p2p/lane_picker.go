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
}

// lanePickerCache holds the lanePicker of the latest committee it was asked
// about. It is safe for concurrent use.
type lanePickerCache struct {
	newPicker func(*atypes.Committee) lanePicker
	latest    atomic.Pointer[lanePickerEntry]
}

// newLanePickerCache returns a lanePickerCache that builds the lanePicker of
// each committee with newPicker.
func newLanePickerCache(newPicker func(*atypes.Committee) lanePicker) *lanePickerCache {
	return &lanePickerCache{newPicker: newPicker}
}

// ForCommittee returns the lanePicker of committee c.
func (p *lanePickerCache) ForCommittee(c *atypes.Committee) lanePicker {
	latest := p.latest.Load()
	if latest != nil && latest.committee == c {
		return latest.picker
	}
	next := &lanePickerEntry{committee: c}
	if latest != nil && latest.picker.MatchesValidators(c) {
		// A committee with the validators of the latest picker keeps that picker, so
		// senders keep their lanes and the next lookup takes the pointer fast path.
		next.picker = latest.picker
	} else {
		next.picker = p.newPicker(c)
	}
	// Concurrent callers that see the same new committee may each build a
	// picker. The pickers are equal, so whichever Store lands last is correct.
	// A caller that holds an older committee may replace a newer entry. Each
	// caller still gets the picker of its own committee, and the next caller
	// with the newer committee builds again.
	p.latest.Store(next)
	return next.picker
}
