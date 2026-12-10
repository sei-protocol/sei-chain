package staking

import (
	"fmt"
	"math/big"

	atypes "github.com/sei-protocol/sei-chain/sei-tendermint/autobahn/types"

	"github.com/ethereum/go-ethereum/common"

	"github.com/sei-protocol/sei-chain/giga/evmonly/precompiles"
	"github.com/sei-protocol/sei-chain/giga/evmonly/precompiles/solstorage"
)

// pendingCommission is StakingStorage.PendingCommission: the commission rate an
// editValidator call set and the epoch at whose end it takes effect.
type pendingCommission struct {
	rate  *big.Int
	epoch atypes.EpochIndex
}

func (s store) pendingCommissionSet() solstorage.Set {
	return solstorage.Set{Store: s.Store, Base: solstorage.Slot(slotPendingCommissionSet)}
}

func pendingCommissionBase(op common.Address) common.Hash {
	return solstorage.MapAddress(solstorage.Slot(slotPendingCommissions), op)
}

// pendingCommission returns op's pending commission rate change, reporting
// whether it has one. Without one, the rate is zero.
func (s store) pendingCommission(op common.Address) (pendingCommission, bool) {
	if !s.pendingCommissionSet().Contains(solstorage.AddressKey(op)) {
		return pendingCommission{rate: new(big.Int)}, false
	}
	base := pendingCommissionBase(op)
	return pendingCommission{
		rate:  s.Uint256(at(base, pendingCommissionRate)),
		epoch: atypes.EpochIndex(s.Uint64(at(base, pendingCommissionEpoch), pendingCommissionEpoch.offset)),
	}, true
}

func (s store) setPendingCommission(op common.Address, p pendingCommission) {
	base := pendingCommissionBase(op)
	s.SetUint256(at(base, pendingCommissionRate), p.rate)
	s.SetUint64(at(base, pendingCommissionEpoch), pendingCommissionEpoch.offset, uint64(p.epoch))
	s.pendingCommissionSet().Add(solstorage.AddressKey(op))
}

// clearPendingCommission removes op's pending commission rate change, if it has
// one.
func (s store) clearPendingCommission(op common.Address) {
	base := pendingCommissionBase(op)
	for i := uint64(0); i < pendingCommissionSlots; i++ {
		s.SetWord(solstorage.Offset(base, i), common.Hash{})
	}
	s.pendingCommissionSet().Remove(solstorage.AddressKey(op))
}

// stageCommissionChange makes rate op's pending commission rate, taking effect
// at the end of the epoch after the current one, and returns it. It charges the
// call stagingGas for one unit of work. It fails while op has a change pending,
// or when c, op's commission, may not take rate now, as checkNewRate checks.
func stageCommissionChange(ctx *precompiles.Context, s store, op common.Address, c commission, rate *big.Int) (pendingCommission, error) {
	// c's rate and update time change only when a pending rate takes effect, so
	// checkNewRate would let a second change through against them. Refusing it
	// keeps each rise bounded by the max change rate over the rate in effect,
	// and a day between changes counted from when the last one took effect.
	if _, ok := s.pendingCommission(op); ok {
		return pendingCommission{}, fmt.Errorf("%w: %s", errCommissionChangePending, op)
	}
	if err := c.checkNewRate(rate, ctx.Block.UnixNano); err != nil {
		return pendingCommission{}, err
	}
	if err := chargeStaging(ctx, s, 1); err != nil {
		return pendingCommission{}, err
	}
	p := pendingCommission{rate: rate, epoch: s.currentEpoch() + 1}
	s.setPendingCommission(op, p)
	return p, nil
}

// applyCommissionChanges applies every pending commission rate change due by
// the end of epoch ended, as applyCommissionChange does, and clears it. A change
// that fails is reverted, reported in failures and cleared.
func (p Precompile) applyCommissionChanges(block precompiles.BlockContext, s store, ended atypes.EpochIndex, failures *[]error) {
	set := s.pendingCommissionSet()
	// No budget: the calls that staged these changes, and those passed over
	// here, paid stagingGas for this work. From the last member down, so
	// clearing one moves only a member already passed.
	for i := set.Len(); i > 0; i-- {
		op := solstorage.MemberAddress(set.At(i - 1))
		if pending, _ := s.pendingCommission(op); pending.epoch > ended {
			continue
		}
		snap := s.State.Snapshot()
		if err := p.applyCommissionChange(block, s, op); err != nil {
			s.State.RevertToSnapshot(snap)
			*failures = append(*failures, fmt.Errorf("%w: commission rate change of %s dropped: %w", precompiles.ErrDegraded, op, err))
		}
		s.clearPendingCommission(op)
	}
}

// applyCommissionChange makes op's pending commission rate its rate, with
// block's time as the rate's update time, as x/staking's EditValidator sets a
// new rate, calling BeforeValidatorModified first.
func (p Precompile) applyCommissionChange(block precompiles.BlockContext, s store, op common.Address) error {
	pending, ok := s.pendingCommission(op)
	if !ok {
		return fmt.Errorf("%w: no pending commission rate change for %s", errInvalidTransition, op)
	}
	if _, ok := s.validator(op); !ok {
		return fmt.Errorf("%w: %s", errNoValidatorFound, op)
	}
	if err := p.hooks().BeforeValidatorModified(block, s.State, op); err != nil {
		return err
	}
	c := s.commission(op)
	c.rate, c.updateTime = pending.rate, block.UnixNano
	s.setCommission(op, c)
	return nil
}
