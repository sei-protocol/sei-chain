package gov

import (
	"errors"
	"fmt"
	"math/big"

	"github.com/ethereum/go-ethereum/common"
	"github.com/sei-protocol/sei-chain/giga/evmonly/precompiles"
	"github.com/sei-protocol/sei-chain/giga/evmonly/precompiles/solstorage"
	abevm "github.com/sei-protocol/sei-chain/sei-tendermint/autobahn/evm"
)

var _ precompiles.EndBlocker = Precompile{}

var (
	errEscrowShort           = errors.New("escrow holds less than the deposit")
	errRefundOverflow        = errors.New("refund would overflow the depositor's balance")
	errDepositOverTotal      = errors.New("deposits exceed the proposal's total deposit")
	errInvalidStoredVote     = errors.New("invalid stored vote")
	errInvalidStoredDeposits = errors.New("invalid stored deposits")
	errStuckInQueue          = errors.New("proposal did not leave its queue")
	errQueueCorrupt          = errors.New("queue holds more entries than proposals exist")
)

// endBlockBudget bounds each of one EndBlock's two kinds of work, dropping
// proposals and ending votes, as x/gov's MaxVotesProcessedPerBlock does. Its
// units are those dropCost, holdElectorate, releaseElectorate, beginCount,
// voterCost and settleCost charge, and failCost per failure. Work past its
// budget waits for the next EndBlock; work larger than a whole budget runs when
// nothing has spent that budget, and uses it up. It drops more of the cheapest
// proposals than a block at the default block gas limit can submit.
const endBlockBudget = 3_000

// failCost is the budget failing a proposal or an electorate in place costs.
const failCost = 1

// EndBlock drops proposals whose deposit period ended short of the minimum
// deposit, then tallies and settles those whose voting period is over, each in
// order of end time, then id, as x/gov's EndBlocker does. Proposals whose
// voting ended while the stake stood unchanged weigh the same electorate, held
// from the first block one of them was due in. Its failures are passed
// proposals that could not execute, which are marked Failed, and proposals or
// electorates whose stored data does not add up, which are failed in place. It
// returns no error.
func (p Precompile) EndBlock(block precompiles.BlockContext, state precompiles.State) ([]error, error) {
	s := newStore(state)
	var failures []error
	dropBudget := uint64(endBlockBudget)
	drain(s, s.depositQueue(), block.Timestamp, &dropBudget, &failures, func(id uint64, end abevm.EvmTimestamp, budget *uint64) (bool, error) {
		return dropProposal(s, id, end, budget)
	})
	budget := uint64(endBlockBudget)
	p.holdElectorate(block, s, &budget, &failures)
	releaseElectorates(s, block.Timestamp, &budget, &failures)
	drain(s, s.votingQueue(), block.Timestamp, &budget, &failures, func(id uint64, end abevm.EvmTimestamp, budget *uint64) (bool, error) {
		return p.endVoting(block, s, id, end, budget, &failures)
	})
	p.closeElectorate(block, s)
	return failures, nil
}

// holdElectorate holds the electorate as it stands, charging budget one unit
// plus one per validator, when the voting queue's head is due and no held
// electorate still holds. It reports an electorate it cannot read, or one past
// the most gov holds, and holds nothing.
func (p Precompile) holdElectorate(block precompiles.BlockContext, s store, budget *uint64, failures *[]error) {
	if _, _, due := s.votingQueue().due(block.Timestamp); !due {
		return
	}
	first, last := s.heldElectorates()
	if first <= last && s.electorateUntil(last) == 0 {
		return
	}
	if first <= last && last-first+1 >= maxHeldElectorates {
		*failures = append(*failures, fmt.Errorf("%w: electorate not held: %d already held", precompiles.ErrDegraded, last-first+1))
		return
	}
	snap, err := readElectorate(s.State, p.Electorate)
	if err != nil {
		*failures = append(*failures, fmt.Errorf("%w: electorate not held: %w", precompiles.ErrDegraded, err))
		return
	}
	take(budget, 1+uint64(len(snap.validators)))
	s.captureElectorate(snap)
}

// closeElectorate ends the newest held electorate at block when the electorate
// may change before the next block's EndBlock.
func (p Precompile) closeElectorate(block precompiles.BlockContext, s store) {
	if p.Electorate == nil || !p.Electorate.MayChange(block, s.State) {
		return
	}
	if first, last := s.heldElectorates(); first <= last && s.electorateUntil(last) == 0 {
		s.setElectorateUntil(last, block.Timestamp)
	}
}

// releaseElectorates releases held electorates, oldest first, while the oldest
// is one no proposal in the voting queue weighs and budget covers it. An
// electorate whose stored data does not add up is reported and released
// without clearing it.
func releaseElectorates(s store, now abevm.EvmTimestamp, budget *uint64, failures *[]error) {
	for k, ok := s.releasableElectorate(now); ok; k, ok = s.releasableElectorate(now) {
		snap := s.State.Snapshot()
		released, err := releaseElectorate(s, k, budget)
		if err == nil && !released {
			return
		}
		if err == nil {
			continue
		}
		s.State.RevertToSnapshot(snap)
		*failures = append(*failures, fmt.Errorf("%w: electorate %d left in storage: %w", precompiles.ErrDegraded, k, err))
		s.setReleasedElectorates(k)
		if !take(budget, failCost) {
			return
		}
	}
}

// releasableElectorate returns the oldest held electorate when it ended before
// the voting queue's head ends, an electorate still holding ending now.
func (s store) releasableElectorate(now abevm.EvmTimestamp) (uint64, bool) {
	first, last := s.heldElectorates()
	if first > last {
		return 0, false
	}
	until := s.electorateUntil(first)
	if until == 0 {
		until = now
	}
	if _, _, queued := s.votingQueue().due(until); queued {
		return 0, false
	}
	return first, true
}

// releaseElectorate clears electorate k and releases it, reporting whether
// budget covered it: one unit per delegator, plus one per delegation it froze,
// then one unit plus one per validator. It fails when k's stored data does not
// add up.
func releaseElectorate(s store, k uint64, budget *uint64) (bool, error) {
	operators, err := s.electorateOperators(k)
	if err != nil {
		return false, err
	}
	delegators := s.frozenDelegators(k)
	for n := delegators.Len(); n > 0; n-- {
		member := delegators.At(n - 1)
		delegator := solstorage.MemberAddress(member)
		frozen := s.frozenValidators(k, delegator)
		count := frozen.Len()
		if count > uint64(len(operators)) {
			return false, fmt.Errorf("%w: %d for %s", errInvalidStoredFrozen, count, delegator)
		}
		if !take(budget, 1+count) {
			return false, nil
		}
		for ; count > 0; count-- {
			validator := frozen.At(count - 1)
			s.setFrozenShares(k, delegator, solstorage.MemberAddress(validator), nil)
			if !frozen.Remove(validator) {
				return false, fmt.Errorf("%w: %s for %s", errInvalidStoredFrozen, solstorage.MemberAddress(validator), delegator)
			}
		}
		if !delegators.Remove(member) {
			return false, fmt.Errorf("%w: delegator %s", errInvalidStoredFrozen, delegator)
		}
	}
	if !take(budget, 1+uint64(len(operators))) {
		return false, nil
	}
	s.clearElectorate(k, operators)
	return true, nil
}

// drain runs step on each proposal due in q, in queue order, under budget,
// until the queue holds nothing due or a step reports it did not finish. A
// step that fails, or that leaves its proposal at the head of q, is reverted
// and the proposal is failed in place, so it holds up no other proposal. A
// queue longer than the proposal ids ever assigned is reported and still
// drained.
func drain(s store, q proposalQueue, now abevm.EvmTimestamp, budget *uint64, failures *[]error, step func(id uint64, end abevm.EvmTimestamp, budget *uint64) (bool, error)) {
	if q.Len() > s.proposalIDCount() {
		*failures = append(*failures, fmt.Errorf("%w: %w: %d entries", precompiles.ErrDegraded, errQueueCorrupt, q.Len()))
	}
	for id, end, ok := q.due(now); ok; id, end, ok = q.due(now) {
		snap := s.State.Snapshot()
		finished, err := step(id, end, budget)
		if err == nil && !finished {
			return
		}
		if err == nil {
			if next, nextEnd, ok := q.due(now); ok && next == id && nextEnd == end {
				err = errStuckInQueue
			}
		}
		if err == nil {
			continue
		}
		s.State.RevertToSnapshot(snap)
		*failures = append(*failures, fmt.Errorf("%w: proposal %d: %w", precompiles.ErrDegraded, id, err))
		failInPlace(s, q, id, failures)
		if !take(budget, failCost) {
			return
		}
	}
}

// failInPlace takes proposal id, the head of q, out of q and marks it Failed,
// refunding its deposits. When the refund fails it leaves the deposits in
// escrow, recorded, and reports why.
func failInPlace(s store, q proposalQueue, id uint64, failures *[]error) {
	snap := s.State.Snapshot()
	q.popHead()
	markFailed(s, id)
	if err := settleDeposits(s, id, false); err != nil {
		s.State.RevertToSnapshot(snap)
		*failures = append(*failures, fmt.Errorf("%w: proposal %d deposits left in escrow: %w", precompiles.ErrDegraded, id, err))
		q.popHead()
		markFailed(s, id)
	}
}

func markFailed(s store, id uint64) {
	if prop, ok := s.proposal(id); ok {
		prop.status = StatusFailed
		s.setProposal(id, prop)
	}
}

// dropCost is the budget dropping proposal id costs: one unit, plus one per
// depositor cleared and one per word of content cleared.
func dropCost(s store, id uint64) (uint64, error) {
	depositors, err := s.depositorCount(id)
	if err != nil {
		return 0, err
	}
	chunks, err := s.proposalContentChunks(id)
	if err != nil {
		return 0, err
	}
	return 1 + depositors + chunks, nil
}

// settleCost is the budget finishing proposal id's tally costs: one unit, plus
// one per bonded validator credited and cleared, one per depositor settled, and
// one per word of content read and executed.
func settleCost(s store, id uint64, snap electorateSnapshot) (uint64, error) {
	depositors, err := s.depositorCount(id)
	if err != nil {
		return 0, err
	}
	chunks, err := s.proposalContentChunks(id)
	if err != nil {
		return 0, err
	}
	return uint64(len(snap.validators)) + 1 + depositors + chunks, nil
}

// take spends n of budget, reporting whether the work may run. Work larger than
// the whole budget runs only on a budget nothing else has spent, and uses it up.
func take(budget *uint64, n uint64) bool {
	switch {
	case n <= *budget:
		*budget -= n
	case *budget == endBlockBudget:
		*budget = 0
	default:
		return false
	}
	return true
}

// dropProposal burns proposal id's deposits, deletes it, and removes it from
// the deposit queue, where it is keyed by end, reporting whether the budget
// covered it.
func dropProposal(s store, id uint64, end abevm.EvmTimestamp, budget *uint64) (bool, error) {
	cost, err := dropCost(s, id)
	if err != nil {
		return false, err
	}
	if !take(budget, cost) {
		return false, nil
	}
	if err := settleDeposits(s, id, true); err != nil {
		return false, err
	}
	s.depositQueue().remove(id, end)
	return true, s.deleteProposal(id)
}

// endVoting counts proposal id's votes and, once all are counted, settles it
// and removes it from the voting queue, where it is keyed by end, reporting
// whether it settled within budget. A failed expedited proposal becomes a
// regular one with a fresh round of voting for the rest of the regular period.
// A passed proposal that fails to execute is marked Failed and adds its error to
// failures.
func (p Precompile) endVoting(block precompiles.BlockContext, s store, id uint64, end abevm.EvmTimestamp, budget *uint64, failures *[]error) (bool, error) {
	prop, ok := s.proposal(id)
	if !ok {
		s.votingQueue().remove(id, end)
		return true, nil
	}
	snap, begun, err := beginCount(s, id, end, budget)
	if err != nil || !begun {
		return false, err
	}
	if counted, err := countVotes(p.Electorate, s, id, snap, budget); err != nil || !counted {
		return false, err
	}
	cost, err := settleCost(s, id, snap)
	if err != nil {
		return false, err
	}
	if !take(budget, cost) {
		return false, nil
	}
	params := s.params()
	outcome, err := finishTally(s, id, prop, params, snap)
	if err != nil {
		return false, err
	}

	s.votingQueue().remove(id, end)
	if !prop.isExpedited || outcome.passes {
		if err := settleDeposits(s, id, outcome.burnDeposits); err != nil {
			return false, err
		}
	}
	switch {
	case outcome.passes:
		prop.status = StatusPassed
		if err := executeProposal(block, s, id); err != nil {
			prop.status = StatusFailed
			*failures = append(*failures, fmt.Errorf("proposal %d failed to execute: %w", id, err))
		}
	case prop.isExpedited:
		prop.isExpedited = false
		end, err := block.Timestamp.AddNanoseconds(params.VotingPeriod - min(params.ExpeditedVotingPeriod, params.VotingPeriod))
		if err != nil {
			return false, err
		}
		prop.votingEndTime = end
		s.votingQueue().add(id, prop.votingEndTime)
	default:
		prop.status = StatusRejected
	}
	prop.recordTally(outcome)
	s.setProposal(id, prop)
	return true, nil
}

// settleDeposits releases every deposit on proposal id from escrow, burning it
// or refunding it to its depositor, and clears the deposit records. It fails
// when the deposits do not add up: more depositors than allowed, deposits past
// the proposal's total, or a release the escrow or a depositor's balance cannot
// take.
func settleDeposits(s store, id uint64, burn bool) error {
	n, err := s.depositorCount(id)
	if err != nil {
		return err
	}
	remaining := new(big.Int)
	if prop, ok := s.proposal(id); ok {
		remaining.Set(prop.totalDeposit)
	}
	depositors := s.depositors(id)
	for ; n > 0; n-- {
		member := depositors.At(n - 1)
		depositor := solstorage.MemberAddress(member)
		amount := s.deposit(id, depositor)
		if amount.Cmp(remaining) > 0 {
			return fmt.Errorf("%w: %s from %s", errDepositOverTotal, amount, depositor)
		}
		remaining.Sub(remaining, amount)
		if err := releaseDeposit(s.State, depositor, amount, burn); err != nil {
			return fmt.Errorf("deposit from %s: %w", depositor, err)
		}
		s.setDeposit(id, depositor, new(big.Int))
		depositors.Remove(member)
	}
	return nil
}

// releaseDeposit moves amount out of escrow, to depositor unless burn, failing
// without moving anything when the escrow holds less than amount or a refund
// would overflow the depositor's balance.
func releaseDeposit(state precompiles.State, depositor common.Address, amount *big.Int, burn bool) error {
	if state.GetBalance(DepositEscrow).Cmp(amount) < 0 {
		return errEscrowShort
	}
	if !burn && new(big.Int).Add(state.GetBalance(depositor), amount).BitLen() > 256 {
		return errRefundOverflow
	}
	if err := state.SubBalance(DepositEscrow, amount); err != nil {
		return err
	}
	if !burn {
		state.AddBalance(depositor, amount)
	}
	return nil
}
