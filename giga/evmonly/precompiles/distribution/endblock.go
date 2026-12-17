package distribution

import (
	"fmt"
	"math/big"

	"github.com/ethereum/go-ethereum/common"

	"github.com/sei-protocol/sei-chain/giga/evmonly/precompiles"
	chainparams "github.com/sei-protocol/sei-chain/giga/evmonly/precompiles/params"
	"github.com/sei-protocol/sei-chain/giga/evmonly/precompiles/staking"
)

var _ precompiles.EndBlocker = Precompile{}

// EndBlock sends the block's base fees from the fee collector to the epoch's
// DAO and, in the last block of an epoch not yet settled, settles it, then
// fixes the DAO address of the epoch after it. Its first EndBlock fixes the DAO
// address of the epoch the block is in and settles from that epoch on. Before
// distribution's params are written it does nothing.
//
// It reports what it could not do and never returns an error: base fees it
// could not send stay in the fee collector as the epoch's tips; a settlement
// it could not make writes nothing, so the next one pays both epochs; a mint
// it could not make releases nothing until the release schedule adds up; and
// the shares of committee members it could not credit go to the DAO.
func (Precompile) EndBlock(block precompiles.BlockContext, state precompiles.State) ([]error, error) {
	if !chainparams.HasDistribution(state) {
		return nil, nil
	}
	s := newStore(state)
	if s.epochDAO() == (common.Address{}) {
		s.start(block)
	}
	var failures []error
	if err := s.sendBaseFees(block); err != nil {
		failures = append(failures, err)
	}
	if epoch, ok := block.ClosingEpoch.Get(); ok && epoch >= s.nextSettlementEpoch() {
		failures = append(failures, s.settleReporting(block, epoch)...)
		s.setEpochDAO(s.params().DAOAddress)
	}
	return failures, nil
}

// start fixes the params' DAO address for the epoch block is in, and
// settlement to start with that epoch.
func (s store) start(block precompiles.BlockContext) {
	s.setEpochDAO(s.params().DAOAddress)
	epoch, ok := block.Epoch.Get()
	if !ok {
		epoch = block.ClosingEpoch.Or(0)
	}
	s.setNextSettlementEpoch(epoch)
}

// sendBaseFees sends block's base fees, its gas used times its base fee, from
// the fee collector to the epoch's DAO.
func (s store) sendBaseFees(block precompiles.BlockContext) error {
	if block.BaseFee.IsZero() {
		return nil
	}
	fees := new(big.Int).Mul(new(big.Int).SetUint64(block.GasUsed), block.BaseFee.ToBig())
	if err := s.transfer(precompiles.FeeCollector, s.epochDAO(), fees); err != nil {
		return fmt.Errorf("%w: block %d's base fees stay in the fee collector: %w", precompiles.ErrDegraded, block.Number, err)
	}
	return nil
}

// settleReporting settles epoch as settle does, writing nothing and reporting
// why when it fails, and marks it settled when it succeeds.
func (s store) settleReporting(block precompiles.BlockContext, epoch uint64) []error {
	snap := s.State.Snapshot()
	failures, err := s.settle(block)
	if err != nil {
		s.State.RevertToSnapshot(snap)
		return []error{fmt.Errorf("%w: epoch %d not settled: %w", precompiles.ErrDegraded, epoch, err)}
	}
	s.setNextSettlementEpoch(epoch + 1)
	return failures
}

// settle pays the epoch closing at block as SIP-8 settles it: its tips and
// mint to the bonded set's validators by power, and the rest to the DAO. It
// returns the parts it could not pay as planned: a mint it could not make,
// which releases nothing, and the members it could not credit, whose shares go
// to the DAO.
func (s store) settle(block precompiles.BlockContext) ([]error, error) {
	// The base fees have left the fee collector, so what it holds is the
	// epoch's tips.
	tips := s.State.GetBalance(precompiles.FeeCollector)
	var failures []error
	minted, err := s.mint(block.UnixNano.UnixNano())
	if err != nil {
		// A release schedule that does not add up holds up only the mint. The
		// failed mint records nothing, so once the schedule is repaired the next
		// one releases the time this one missed.
		failures = append(failures, fmt.Errorf("%w: nothing minted: %w", precompiles.ErrDegraded, err))
		minted = new(big.Int)
	}
	// The bonded set staking stored at the previous epoch's end is the
	// committee this epoch ran under: its snapshot then projected the
	// operations that end applied.
	committee, err := staking.BondedValidators(s.State)
	if err != nil {
		return nil, err
	}
	// Half the tips, rounded down, go to the DAO; the other half and the mint
	// are the pool.
	daoTips := new(big.Int).Rsh(tips, 1)
	pool := new(big.Int).Add(minted, tips)
	pool.Sub(pool, daoTips)

	total := new(big.Int)
	for _, m := range committee {
		total.Add(total, new(big.Int).SetUint64(m.Power))
	}
	credited := new(big.Int)
	for _, m := range committee {
		if total.Sign() == 0 {
			break
		}
		// Each share is rounded down once, after multiplying.
		share := new(big.Int).Mul(pool, new(big.Int).SetUint64(m.Power))
		share.Quo(share, total)
		if err := s.credit(m.Operator, share); err != nil {
			failures = append(failures, fmt.Errorf("%w: %s's share of %s goes to the DAO: %w", precompiles.ErrDegraded, m.Operator, share, err))
			continue
		}
		credited.Add(credited, share)
	}

	// The fee collector ends empty: the DAO takes its half of the tips and what
	// no share took, rounding included.
	s.State.AddBalance(precompiles.FeeCollector, minted)
	if err := s.transfer(precompiles.FeeCollector, DistributionEscrow, credited); err != nil {
		return nil, err
	}
	return failures, s.transfer(precompiles.FeeCollector, s.epochDAO(), s.State.GetBalance(precompiles.FeeCollector))
}

// credit allocates amount to val at its commission rate.
func (s store) credit(val common.Address, amount *big.Int) error {
	v, err := validatorStake(s, val)
	if err != nil {
		return err
	}
	return s.allocate(val, amount, v.CommissionRate)
}
