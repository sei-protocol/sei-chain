package gov

import (
	"bytes"
	"maps"
	"math/big"
	"slices"

	"github.com/ethereum/go-ethereum/common"

	"github.com/sei-protocol/sei-chain/giga/evmonly/precompiles"
	chainparams "github.com/sei-protocol/sei-chain/giga/evmonly/precompiles/params"
)

// maxElectorate is the most validators an electorate holds: as many as a
// committee has.
const maxElectorate = uint64(chainparams.MaxBondedValidators)

// maxHeldElectorates is the most electorates gov holds at once.
const maxHeldElectorates = 64 // more than two only while a backlog of votes keeps EndBlock counting through a whole epoch

// Validator is a bonded validator as a tally weighs it. A voter whose address
// is Operator votes as the validator.
type Validator struct {
	Operator        common.Address
	BondedTokens    *big.Int
	DelegatorShares *big.Int
}

// Delegation is a delegator's shares in one validator.
type Delegation struct {
	Validator common.Address
	Shares    *big.Int
}

// Electorate is the voting power a tally weighs votes by, in the shape x/staking
// gives it to x/gov. Tallies are in the unit of its tokens, and a tally's
// quorum is measured against the tokens its bonded validators hold.
type Electorate interface {
	// BondedValidators returns every bonded validator, in a deterministic
	// order, failing when the state it reads does not add up.
	BondedValidators(precompiles.State) ([]Validator, error)
	// DelegationCount returns how many validators delegator delegates to.
	DelegationCount(state precompiles.State, delegator common.Address) uint64
	// Delegations returns delegator's delegations, in a deterministic order.
	Delegations(state precompiles.State, delegator common.Address) []Delegation
	// Delegation returns delegator's shares in validator, zero when it
	// delegates none.
	Delegation(state precompiles.State, delegator, validator common.Address) *big.Int
	// MayChange reports whether the electorate may change after gov's EndBlock
	// in block and before the next block's.
	MayChange(block precompiles.BlockContext, state precompiles.State) bool
}

// GenesisElectorate is a fixed electorate from genesis. Each voter is a
// validator bonded with its weight, and nothing is delegated.
type GenesisElectorate map[common.Address]*big.Int

var _ Electorate = GenesisElectorate(nil)

func (e GenesisElectorate) BondedValidators(precompiles.State) ([]Validator, error) {
	operators := slices.SortedFunc(maps.Keys(e), func(a, b common.Address) int {
		return bytes.Compare(a[:], b[:])
	})
	validators := make([]Validator, 0, len(operators))
	for _, op := range operators {
		if e[op].Sign() <= 0 {
			continue
		}
		validators = append(validators, Validator{Operator: op, BondedTokens: e[op], DelegatorShares: e[op]})
	}
	return validators, nil
}

func (GenesisElectorate) DelegationCount(precompiles.State, common.Address) uint64 {
	return 0
}

func (GenesisElectorate) Delegations(precompiles.State, common.Address) []Delegation {
	return nil
}

func (GenesisElectorate) Delegation(precompiles.State, common.Address, common.Address) *big.Int {
	return new(big.Int)
}

func (GenesisElectorate) MayChange(precompiles.BlockContext, precompiles.State) bool {
	return false
}
