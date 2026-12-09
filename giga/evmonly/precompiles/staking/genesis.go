package staking

import (
	"errors"
	"fmt"
	"math/big"
	"time"

	"github.com/ethereum/go-ethereum/common"

	"github.com/sei-protocol/sei-chain/giga/evmonly/precompiles"
	chainparams "github.com/sei-protocol/sei-chain/giga/evmonly/precompiles/params"
)

var (
	errInvalidGenesis    = errors.New("invalid genesis validator")
	errGenesisUnbonded   = errors.New("more genesis validators than max_validators bonds")
	errStakingNotWritten = errors.New("staking's params must be written before its validators")
	errStakingStarted    = errors.New("staking has bonded a set")
)

// DefaultParams returns x/staking's default params as Sei sets them.
func DefaultParams() chainparams.Staking {
	return chainparams.Staking{
		UnbondingTime:                      uint64(21 * 24 * time.Hour),
		MaxValidators:                      35,
		MaxEntries:                         7,
		MaxVotingPowerRatio:                big.NewInt(200_000_000_000_000_000),
		MaxVotingPowerEnforcementThreshold: big.NewInt(1_000_000),
		// Off until committee members can be found without the static autobahn
		// config: see the gate in createValidatorCall.
		CreateValidatorEnabled: false,
	}
}

// SetParams writes p as the params precompile's staking params and as the
// params staking applies, for genesis. It fails once staking has bonded a set.
func SetParams(state precompiles.State, p chainparams.Staking) error {
	s := newStore(state)
	if s.started() {
		return errStakingStarted
	}
	if err := chainparams.WriteStaking(state, p); err != nil {
		return err
	}
	s.adoptParams()
	return nil
}

// HasParams reports whether staking's params have been written.
func HasParams(state precompiles.State) bool {
	return chainparams.HasStaking(state)
}

// Genesis is the state staking starts with: its params and the validators it
// first bonds.
type Genesis struct {
	Params     chainparams.Staking
	Validators []GenesisValidator
}

// Validate checks g's params and each of its validators, that no two
// validators share an operator or a consensus key, and that the first bonded
// set holds every validator.
func (g Genesis) Validate() error {
	if err := g.Params.Validate(); err != nil {
		return err
	}
	if len(g.Validators) > int(g.Params.MaxValidators) {
		return fmt.Errorf("%w: %d validators, max_validators %d", errGenesisUnbonded, len(g.Validators), g.Params.MaxValidators)
	}
	operators := make(map[common.Address]bool, len(g.Validators))
	pubkeys := make(map[common.Hash]bool, len(g.Validators))
	for _, v := range g.Validators {
		if err := v.check(); err != nil {
			return err
		}
		if operators[v.Operator] {
			return fmt.Errorf("%w: %s", errValidatorExists, v.Operator)
		}
		if pubkeys[v.ConsensusPubkey] {
			return fmt.Errorf("%w: %s", errPubkeyExists, v.ConsensusPubkey)
		}
		operators[v.Operator], pubkeys[v.ConsensusPubkey] = true, true
	}
	return nil
}

// WriteGenesis writes g's params and adds its validators in order, as SetParams
// and AddGenesisValidator do.
func (p Precompile) WriteGenesis(block precompiles.BlockContext, state precompiles.State, g Genesis) error {
	if err := SetParams(state, g.Params); err != nil {
		return err
	}
	for _, v := range g.Validators {
		if err := p.AddGenesisValidator(block, state, v); err != nil {
			return fmt.Errorf("genesis validator %s: %w", v.Operator, err)
		}
	}
	return nil
}

// GenesisValidator is a validator staking starts with. Amounts are wei, whole
// usei.
type GenesisValidator struct {
	Operator          common.Address
	ConsensusPubkey   common.Hash // ed25519
	SelfDelegation    *big.Int
	MinSelfDelegation *big.Int
}

// AddGenesisValidator creates g's validator unbonded and delegates its
// self-delegation from the operator's balance, as a genesis transaction's
// MsgCreateValidator does. The next EndBlock bonds it if it ranks among the
// first MaxValidators. It fails when staking's params are not written, once
// staking has bonded a set, or when createValidator refuses the validator.
func (p Precompile) AddGenesisValidator(block precompiles.BlockContext, state precompiles.State, g GenesisValidator) error {
	if !chainparams.HasStaking(state) {
		return errStakingNotWritten
	}
	if err := g.check(); err != nil {
		return err
	}
	s := newStore(state)
	if s.started() {
		return errStakingStarted
	}
	v, err := p.createValidator(block, s, g.Operator, g.ConsensusPubkey, g.MinSelfDelegation, Description{}, commission{})
	if err != nil {
		return err
	}
	_, err = p.delegate(block, s, s.params(), s.lastTotalPower(), g.Operator, g.Operator, &v, g.SelfDelegation, statusUnbonded, g.Operator)
	return err
}

// check requires what checkNewValidator requires of g's validator.
func (g GenesisValidator) check() error {
	if err := checkNewValidator(g.Operator, g.ConsensusPubkey, g.SelfDelegation, g.MinSelfDelegation); err != nil {
		return fmt.Errorf("%w: %w", errInvalidGenesis, err)
	}
	return nil
}
