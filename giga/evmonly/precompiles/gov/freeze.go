package gov

import (
	"github.com/ethereum/go-ethereum/common"

	"github.com/sei-protocol/sei-chain/giga/evmonly/precompiles"
	"github.com/sei-protocol/sei-chain/giga/evmonly/precompiles/solstorage"
)

// FreezeDelegation records delegator's shares in validator in each held
// electorate that has validator and has not yet recorded them, so a tally
// weighing that electorate weighs the shares as they stood through its last
// block. Staking calls it before changing a delegation. It never fails.
func (p Precompile) FreezeDelegation(state precompiles.State, delegator, validator common.Address) {
	if p.Electorate == nil {
		return
	}
	s := newStore(state)
	first, last := s.heldElectorates()
	for k := first; k <= last && k-first < maxHeldElectorates; k++ {
		if !s.inElectorate(k, validator) || !s.frozenValidators(k, delegator).Add(solstorage.AddressKey(validator)) {
			continue
		}
		s.setFrozenShares(k, delegator, validator, p.Electorate.Delegation(state, delegator, validator))
		s.frozenDelegators(k).Add(solstorage.AddressKey(delegator))
	}
}
