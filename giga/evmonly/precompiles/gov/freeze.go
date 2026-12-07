package gov

import (
	"github.com/ethereum/go-ethereum/common"

	"github.com/sei-protocol/sei-chain/giga/evmonly/precompiles"
	"github.com/sei-protocol/sei-chain/giga/evmonly/precompiles/solstorage"
)

// FreezeDelegation records delegator's shares in validator for the tally being
// counted, when delegator's vote on it is not yet counted and validator is in
// the electorate it weighs, so the count weighs those shares as they were when
// it began. Staking calls it before changing a delegation. It records a
// delegation once per tally, and never fails.
func (p Precompile) FreezeDelegation(state precompiles.State, delegator, validator common.Address) {
	if p.Electorate == nil {
		return
	}
	s := newStore(state)
	id, ok := s.countingProposal()
	if !ok || !s.votersByProposal(id).Contains(solstorage.AddressKey(delegator)) || !s.inTallyElectorate(id, validator) {
		return
	}
	frozen := s.frozenValidators(id, delegator)
	if frozen.Contains(solstorage.AddressKey(validator)) {
		return
	}
	s.setFrozenShares(id, delegator, validator, p.Electorate.Delegation(state, delegator, validator))
	frozen.Add(solstorage.AddressKey(validator))
}

// countingProposal returns the proposal whose votes are being counted, if any.
func (s store) countingProposal() (uint64, bool) {
	// EndBlock counts due proposals in queue order and stops at the first it
	// cannot finish, so only the voting queue's head can be mid-count.
	q := s.votingQueue()
	if q.Len() == 0 {
		return 0, false
	}
	id := q.id(0)
	return id, s.tallyCounting(id)
}
