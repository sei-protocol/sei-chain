package evmonlyapp

import (
	"math/big"

	"github.com/ethereum/go-ethereum/common"

	"github.com/sei-protocol/sei-chain/giga/evmonly/precompiles"
	"github.com/sei-protocol/sei-chain/giga/evmonly/precompiles/gov"
	"github.com/sei-protocol/sei-chain/giga/evmonly/precompiles/staking"
)

// stakingElectorate is gov's electorate on a chain that runs staking: staking's
// bonded set and delegations once staking has bonded a set, and genesis until
// then.
type stakingElectorate struct {
	genesis gov.GenesisElectorate
}

var _ gov.Electorate = stakingElectorate{}

func (e stakingElectorate) BondedValidators(state precompiles.State) ([]gov.Validator, error) {
	if !staking.Started(state) {
		return e.genesis.BondedValidators(state)
	}
	stakes, err := staking.BondedStakes(state)
	if err != nil {
		return nil, err
	}
	validators := make([]gov.Validator, len(stakes))
	for i, stake := range stakes {
		validators[i] = gov.Validator{Operator: stake.Operator, BondedTokens: stake.Tokens, DelegatorShares: stake.DelegatorShares}
	}
	return validators, nil
}

func (e stakingElectorate) DelegationCount(state precompiles.State, delegator common.Address) uint64 {
	if !staking.Started(state) {
		return e.genesis.DelegationCount(state, delegator)
	}
	return staking.DelegationCount(state, delegator)
}

func (e stakingElectorate) Delegations(state precompiles.State, delegator common.Address) []gov.Delegation {
	if !staking.Started(state) {
		return e.genesis.Delegations(state, delegator)
	}
	validators := staking.DelegatedValidators(state, delegator)
	delegations := make([]gov.Delegation, 0, len(validators))
	for _, validator := range validators {
		if state.Failed() {
			break
		}
		delegations = append(delegations, gov.Delegation{Validator: validator, Shares: staking.DelegationShares(state, delegator, validator)})
	}
	return delegations
}

func (e stakingElectorate) Delegation(state precompiles.State, delegator, validator common.Address) *big.Int {
	if !staking.Started(state) {
		return e.genesis.Delegation(state, delegator, validator)
	}
	return staking.DelegationShares(state, delegator, validator)
}

// MayChange reports whether block closes an epoch, where staking changes
// delegations and the bonded set, or staking has yet to bond its first set.
func (stakingElectorate) MayChange(block precompiles.BlockContext, state precompiles.State) bool {
	_, closing := block.ClosingEpoch.Get()
	return closing || !staking.Started(state)
}

// govStakingHooks are staking's hooks into gov, which freeze a delegation in
// the electorates gov holds before staking changes it. They never fail.
type govStakingHooks struct {
	staking.NoHooks
	gov gov.Precompile
}

var _ staking.Hooks = govStakingHooks{}

func (h govStakingHooks) BeforeDelegationCreated(_ precompiles.BlockContext, state precompiles.State, delegator, validator common.Address) error {
	h.gov.FreezeDelegation(state, delegator, validator)
	return nil
}

func (h govStakingHooks) BeforeDelegationSharesModified(_ precompiles.BlockContext, state precompiles.State, delegator, validator common.Address) error {
	h.gov.FreezeDelegation(state, delegator, validator)
	return nil
}

func (h govStakingHooks) BeforeDelegationRemoved(_ precompiles.BlockContext, state precompiles.State, delegator, validator common.Address) error {
	h.gov.FreezeDelegation(state, delegator, validator)
	return nil
}
