package staking

import (
	"errors"
	"fmt"
	"math/big"

	"github.com/ethereum/go-ethereum/common"

	"github.com/sei-protocol/sei-chain/giga/evmonly/precompiles"
	"github.com/sei-protocol/sei-chain/giga/evmonly/precompiles/solstorage"
)

var errNotBondedInSet = errors.New("bonded set member is not bonded")

// BondedStake is a member of the bonded set with the tokens it holds and the
// shares its delegators hold in it.
type BondedStake struct {
	Operator        common.Address
	Tokens          *big.Int
	DelegatorShares *big.Int
}

// Started reports whether staking has bonded a set.
func Started(state precompiles.State) bool {
	return newStore(state).started()
}

// BondedStakes returns the bonded set the last EndBlock stored, in its stored
// order, with each member's tokens and delegator shares. It fails when the
// stored set is longer than any MaxValidators allows or names a validator that
// is not bonded.
func BondedStakes(state precompiles.State) ([]BondedStake, error) {
	s := newStore(state)
	last, err := s.lastValidators()
	if err != nil {
		return nil, err
	}
	stakes := make([]BondedStake, len(last))
	for i, member := range last {
		base := validatorBase(member.operator)
		if status := s.Uint8(at(base, validatorStatus), validatorStatus.offset); status != statusBonded {
			return nil, fmt.Errorf("%w: %s has status %d", errNotBondedInSet, member.operator, status)
		}
		stakes[i] = BondedStake{
			Operator:        member.operator,
			Tokens:          s.Uint256(at(base, validatorTokens)),
			DelegatorShares: s.Uint256(at(base, validatorDelegatorShares)),
		}
	}
	return stakes, nil
}

// DelegationCount returns how many validators delegator delegates to.
func DelegationCount(state precompiles.State, delegator common.Address) uint64 {
	return newStore(state).delegatedValidators(delegator).Len()
}

// DelegatedValidators returns the validators delegator delegates to, in the
// order staking stores them. It stops early once a state read fails.
func DelegatedValidators(state precompiles.State, delegator common.Address) []common.Address {
	set := newStore(state).delegatedValidators(delegator)
	n := set.Len()
	var out []common.Address
	for i := uint64(0); i < n && !state.Failed(); i++ {
		out = append(out, solstorage.MemberAddress(set.At(i)))
	}
	return out
}

// DelegationShares returns delegator's shares in validator, zero when it does
// not delegate to it.
func DelegationShares(state precompiles.State, delegator, validator common.Address) *big.Int {
	return newStore(state).Uint256(delegationSlot(delegator, validator))
}
