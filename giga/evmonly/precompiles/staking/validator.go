package staking

import (
	"bytes"
	"fmt"
	"math/big"

	abevm "github.com/sei-protocol/sei-chain/sei-tendermint/autobahn/evm"

	"github.com/ethereum/go-ethereum/common"

	"github.com/sei-protocol/sei-chain/giga/evmonly/precompiles"
	"github.com/sei-protocol/sei-chain/giga/evmonly/precompiles/dec"
	chainparams "github.com/sei-protocol/sei-chain/giga/evmonly/precompiles/params"
	"github.com/sei-protocol/sei-chain/giga/evmonly/precompiles/solstorage"
)

// maxRankedValidators is the most validators the power index holds.
const maxRankedValidators = 2 * uint64(chainparams.MaxBondedValidators)

// powerIndex is StakingStorage.validatorsByPower: the ranked validators,
// highest consensus power first, ties to the lower address, as x/staking's
// power index iterates. Each operation takes the indexed power of the
// validator it moves, so it never reads that validator's tokens.
type powerIndex struct {
	s store
}

func (s store) powerIndex() powerIndex {
	return powerIndex{s}
}

func (p powerIndex) base() common.Hash {
	return solstorage.Slot(slotValidatorsByPower)
}

func (p powerIndex) len() uint64 {
	return p.s.Uint64(p.base(), 0)
}

// at returns the operator at index i, which must be below len.
func (p powerIndex) at(i uint64) common.Address {
	return p.s.AddressAt(solstorage.Offset(solstorage.ArrayData(p.base()), i), 0)
}

func (p powerIndex) set(i uint64, op common.Address) {
	p.s.SetWord(solstorage.Offset(solstorage.ArrayData(p.base()), i), solstorage.AddressKey(op))
}

// ranksBefore reports whether a validator of power pa at a comes before one of
// power pb at b.
func ranksBefore(pa *big.Int, a common.Address, pb *big.Int, b common.Address) bool {
	if c := pa.Cmp(pb); c != 0 {
		return c > 0
	}
	return bytes.Compare(a[:], b[:]) < 0
}

// search returns the first index whose validator does not rank before op at
// power, reading each probed validator's power from its tokens.
func (p powerIndex) search(op common.Address, power *big.Int) uint64 {
	lo, hi := uint64(0), p.len()
	for lo < hi && !p.s.State.Failed() {
		mid := lo + (hi-lo)/2
		if v := p.at(mid); v != op && ranksBefore(p.s.validatorPower(v), v, power, op) {
			lo = mid + 1
		} else {
			hi = mid
		}
	}
	return lo
}

// find returns op's index, where its indexed power places it.
func (p powerIndex) find(op common.Address, indexed *big.Int) (uint64, error) {
	i := p.search(op, indexed)
	if i >= p.len() || p.at(i) != op {
		return 0, fmt.Errorf("%w: %s", errPowerIndexCorrupt, op)
	}
	return i, nil
}

// insert adds op at power.
func (p powerIndex) insert(op common.Address, power *big.Int) {
	i, n := p.search(op, power), p.len()
	for j := n; j > i && !p.s.State.Failed(); j-- {
		p.set(j, p.at(j-1))
	}
	p.set(i, op)
	p.s.SetWord(p.base(), solstorage.Slot(n+1))
}

// remove takes out op, indexed at power.
func (p powerIndex) remove(op common.Address, indexed *big.Int) error {
	i, err := p.find(op, indexed)
	if err != nil {
		return err
	}
	n := p.len()
	for j := i; j+1 < n && !p.s.State.Failed(); j++ {
		p.set(j, p.at(j+1))
	}
	p.s.SetWord(solstorage.Offset(solstorage.ArrayData(p.base()), n-1), common.Hash{})
	p.s.SetWord(p.base(), solstorage.Slot(n-1))
	return nil
}

// move reorders op from indexed power from to power to, one write per
// validator it passes.
func (p powerIndex) move(op common.Address, from, to *big.Int) error {
	if from.Cmp(to) == 0 {
		return nil
	}
	start, err := p.find(op, from)
	if err != nil {
		return err
	}
	i := start
	if to.Cmp(from) > 0 {
		for ; i > 0 && !p.s.State.Failed(); i-- {
			prev := p.at(i - 1)
			if !ranksBefore(to, op, p.s.validatorPower(prev), prev) {
				break
			}
			p.set(i, prev)
		}
	} else {
		for n := p.len(); i+1 < n && !p.s.State.Failed(); i++ {
			next := p.at(i + 1)
			if !ranksBefore(p.s.validatorPower(next), next, to, op) {
				break
			}
			p.set(i, next)
		}
	}
	if i != start {
		p.set(i, op)
	}
	return nil
}

// setTokensAndShares stores v as op's validator with tokens and shares. A
// ranked v moves to its new place in the power index, and an unranked one that
// is not jailed is ranked if rank admits it.
func (s store) setTokensAndShares(op common.Address, v *validator, tokens, shares *big.Int) error {
	switch {
	case v.ranked:
		if err := s.powerIndex().move(op, consensusPower(v.tokens), consensusPower(tokens)); err != nil {
			return err
		}
	case !v.jailed:
		ranked, err := s.rank(op, consensusPower(tokens))
		if err != nil {
			return err
		}
		v.ranked = ranked
	}
	v.tokens, v.delegatorShares = tokens, shares
	s.setValidator(op, *v)
	return nil
}

// rank adds op, which the power index does not hold, to it at power, and
// reports whether it did. It does so when power is positive and either fewer
// than maxRankedValidators are ranked or op ranks before the last of them,
// which then stops being ranked.
func (s store) rank(op common.Address, power *big.Int) (bool, error) {
	if power.Sign() == 0 {
		return false, nil
	}
	index := s.powerIndex()
	// The cap bounds how far an epoch's end, unmetered, moves a validator
	// through the index. Taking the last place rather than refusing op means
	// small validators filling the index shut out nobody with more stake.
	if n := index.len(); n >= maxRankedValidators {
		last := index.at(n - 1)
		if !ranksBefore(power, op, s.validatorPower(last), last) {
			return false, nil
		}
		if err := s.unrank(last); err != nil {
			return false, err
		}
	}
	index.insert(op, power)
	return true, nil
}

// unrank takes op's validator, which must be ranked, out of the power index.
func (s store) unrank(op common.Address) error {
	v, ok := s.validator(op)
	if !ok {
		return fmt.Errorf("%w: %s", errUnknownValidator, op)
	}
	if err := s.powerIndex().remove(op, consensusPower(v.tokens)); err != nil {
		return err
	}
	v.ranked = false
	s.setValidator(op, v)
	return nil
}

// addTokensFromDelegation adds amount to v's tokens and returns the shares it
// issues, as x/staking's AddValidatorTokensAndShares does: the first delegation
// to a validator with no shares sets the exchange rate to one.
func (s store) addTokensFromDelegation(op common.Address, v *validator, amount *big.Int) (*big.Int, error) {
	issued := dec.FromInt(amount)
	if v.delegatorShares.Sign() != 0 {
		var err error
		if issued, err = v.sharesFromTokens(amount); err != nil {
			return nil, err
		}
	}
	tokens := new(big.Int).Add(v.tokens, amount)
	shares := new(big.Int).Add(v.delegatorShares, issued)
	return issued, s.setTokensAndShares(op, v, tokens, shares)
}

// removeDelegationShares takes shares from v and returns the tokens they are
// worth, truncated, as x/staking's RemoveValidatorTokensAndShares does: the last
// shares out take every token left.
func (s store) removeDelegationShares(op common.Address, v *validator, shares *big.Int) (*big.Int, error) {
	remaining := new(big.Int).Sub(v.delegatorShares, shares)
	if remaining.Sign() < 0 {
		return nil, fmt.Errorf("%w: removing %s of %s", errInsufficientShares, shares, v.delegatorShares)
	}
	issued := v.unbondedTokens(shares)
	tokens := new(big.Int).Sub(v.tokens, issued)
	if tokens.Sign() < 0 {
		return nil, fmt.Errorf("%w: removing %s tokens of %s", errInsufficientShares, issued, v.tokens)
	}
	return issued, s.setTokensAndShares(op, v, tokens, remaining)
}

// removeValidator deletes op's validator, which must be unbonded and hold no
// tokens, and every index naming it, then runs AfterValidatorRemoved.
func (p Precompile) removeValidator(block precompiles.BlockContext, s store, op common.Address, v validator) error {
	if v.status != statusUnbonded || v.tokens.Sign() != 0 {
		return fmt.Errorf("%w: removing %s with status %d and %s tokens", errInvalidTransition, op, v.status, v.tokens)
	}
	if v.ranked {
		if err := s.powerIndex().remove(op, consensusPower(v.tokens)); err != nil {
			return err
		}
	}
	s.setValidatorByPubkey(v.consensusPubkey, common.Address{})
	s.validatorSet().Remove(solstorage.AddressKey(op))
	s.clearPendingCommission(op)
	if err := s.deleteValidator(op); err != nil {
		return err
	}
	return p.hooks().AfterValidatorRemoved(block, s.State, op)
}

// removeIfVacant removes op's validator when it is unbonded, holds no shares and
// no staged delegate or redelegate moves stake to it.
func (p Precompile) removeIfVacant(block precompiles.BlockContext, s store, op common.Address, v validator) error {
	if v.status != statusUnbonded || v.delegatorShares.Sign() != 0 {
		return nil
	}
	// The epoch snapshot counted the staged stake as taking effect here, so the
	// validator stays until it does or is dropped.
	if s.stagedInbound(op) > 0 {
		return nil
	}
	return p.removeValidator(block, s, op, v)
}

// removeIfVacantReporting removes op's validator as removeIfVacant does,
// reverting the removal and adding to failures why when it fails.
func (p Precompile) removeIfVacantReporting(block precompiles.BlockContext, s store, op common.Address, failures *[]error) {
	v, ok := s.validator(op)
	if !ok {
		return
	}
	snap := s.State.Snapshot()
	if err := p.removeIfVacant(block, s, op, v); err != nil {
		s.State.RevertToSnapshot(snap)
		*failures = append(*failures, fmt.Errorf("%w: vacant validator %s kept: %w", precompiles.ErrDegraded, op, err))
	}
}

// bond makes op's validator bonded, as x/staking's bondValidator does.
func (p Precompile) bond(block precompiles.BlockContext, s store, op common.Address, v *validator) error {
	if v.status != statusUnbonded && v.status != statusUnbonding {
		return fmt.Errorf("%w: bonding %s with status %d", errInvalidTransition, op, v.status)
	}
	v.status = statusBonded
	s.setValidator(op, *v)
	return p.hooks().AfterValidatorBonded(block, s.State, op)
}

// beginUnbonding makes op's validator unbonding until one unbonding period from
// now, as x/staking's beginUnbondingValidator does, and queues its completion.
func (p Precompile) beginUnbonding(block precompiles.BlockContext, s store, op common.Address, v *validator, unbondingTime uint64) error {
	if v.status != statusBonded {
		return fmt.Errorf("%w: unbonding %s with status %d", errInvalidTransition, op, v.status)
	}
	q := s.validatorQueue()
	v.status = statusUnbonding
	v.unbondingTime = q.clamp(block.UnixNano + abevm.EvmTimestamp(unbondingTime))
	v.unbondingHeight = block.Number
	s.setValidator(op, *v)
	e, err := q.push(v.unbondingTime)
	if err != nil {
		return err
	}
	s.SetUint64(at(e, validatorQueueUnbondingHeight), validatorQueueUnbondingHeight.offset, uint64(v.unbondingHeight))
	s.SetAddressAt(at(e, validatorQueueOperator), validatorQueueOperator.offset, op)
	return p.hooks().AfterValidatorBeginUnbonding(block, s.State, op)
}
