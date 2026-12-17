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

var (
	errElectorate              = errors.New("electorate unreadable")
	errNoElectorate            = errors.New("no held electorate holds through the end of voting")
	errInvalidStoredElectorate = errors.New("invalid stored electorate")
	errInvalidStoredFrozen     = errors.New("invalid stored frozen delegations")
	errDeductionsExceedShares  = errors.New("delegators' votes deduct more shares than the validator has")
)

// tallyOutcome is a finished tally: whether the proposal passes, whether its
// deposits burn, and the 1e18-scaled voting power behind each option.
type tallyOutcome struct {
	passes       bool
	burnDeposits bool
	results      map[int32]*big.Int
}

// electorateSnapshot is the bonded validators a tally weighs votes against,
// and the id of the held electorate they are, or 0 for the live electorate.
type electorateSnapshot struct {
	id         uint64
	validators []Validator
	byOperator map[common.Address]Validator
}

// newElectorateSnapshot returns validators that have delegator shares, in
// order and by operator.
func newElectorateSnapshot(validators []Validator) electorateSnapshot {
	snap := electorateSnapshot{byOperator: map[common.Address]Validator{}}
	for _, v := range validators {
		if v.DelegatorShares.Sign() > 0 {
			snap.validators = append(snap.validators, v)
			snap.byOperator[v.Operator] = v
		}
	}
	return snap
}

// bonded returns the tokens snap's validators hold.
func (snap electorateSnapshot) bonded() *big.Int {
	total := new(big.Int)
	for _, v := range snap.validators {
		total.Add(total, v.BondedTokens)
	}
	return total
}

// readElectorate returns electorate's bonded validators that have delegator
// shares, failing when electorate cannot read them or they are more than an
// electorate holds.
func readElectorate(state precompiles.State, electorate Electorate) (electorateSnapshot, error) {
	if electorate == nil {
		return newElectorateSnapshot(nil), nil
	}
	validators, err := electorate.BondedValidators(state)
	if err != nil {
		return electorateSnapshot{}, fmt.Errorf("%w: %w", errElectorate, err)
	}
	snap := newElectorateSnapshot(validators)
	if n := len(snap.validators); uint64(n) > maxElectorate {
		return electorateSnapshot{}, fmt.Errorf("%w: %d bonded validators", errElectorate, n)
	}
	return snap, nil
}

// beginCount marks proposal id's votes as being counted against the oldest
// held electorate that holds through end, its voting end, while budget covers
// one unit plus one per validator that electorate holds. It returns the
// electorate and reports whether counting began. A tally already counting
// keeps its electorate.
func beginCount(s store, id uint64, end abevm.EvmTimestamp, budget *uint64) (electorateSnapshot, bool, error) {
	t := s.tally(id)
	if t.counting {
		snap, err := s.electorate(t.electorate)
		return snap, err == nil, err
	}
	k, ok := s.electorateThrough(end)
	if !ok {
		return electorateSnapshot{}, false, errNoElectorate
	}
	snap, err := s.electorate(k)
	if err != nil {
		return electorateSnapshot{}, false, err
	}
	if !take(budget, 1+uint64(len(snap.validators))) {
		return electorateSnapshot{}, false, nil
	}
	t.counting, t.electorate = true, k
	s.setTally(id, t)
	return snap, true, nil
}

// electorateThrough returns the oldest held electorate that holds through
// end, if any.
func (s store) electorateThrough(end abevm.EvmTimestamp) (uint64, bool) {
	first, last := s.heldElectorates()
	for k := first; k <= last && k-first < maxHeldElectorates; k++ {
		if until := s.electorateUntil(k); until == 0 || until.UnixNano() >= end.UnixNano() {
			return k, true
		}
	}
	return 0, false
}

// countVotes adds proposal id's votes to its tally while budget covers each
// voter's voterCost, as x/gov's incremental tally does. It removes each vote it
// counts, except a bonded validator's own vote, which finishTally reads. It
// reports whether every vote is counted.
func countVotes(electorate Electorate, s store, id uint64, snap electorateSnapshot, budget *uint64) (bool, error) {
	t := s.tally(id)
	defer s.setTally(id, t)

	deduct := func(validator common.Address, shares *big.Int) {
		s.setTallyDeduction(id, validator, new(big.Int).Add(s.tallyDeduction(id, validator), shares))
	}
	voters := s.votersByProposal(id)
	for n := voters.Len(); n > 0; n-- {
		member := voters.At(n - 1)
		voter := solstorage.MemberAddress(member)
		cost, err := voterCost(electorate, s, voter, snap)
		if err != nil {
			return false, err
		}
		if !take(budget, cost) {
			return false, nil
		}
		if err := creditVoter(electorate, s, id, voter, snap, &t, deduct); err != nil {
			return false, err
		}
		if _, ok := snap.byOperator[voter]; !ok {
			s.setVote(id, voter, nil)
		}
		voters.Remove(member)
	}
	return true, nil
}

// voterCost is the budget counting voter's vote against snap costs: one unit,
// plus one per delegation voterDelegations reads, which is the fewer of
// voter's delegations and snap's validators, and one per delegation snap froze.
// It fails when snap froze more of voter's delegations than it has validators.
func voterCost(electorate Electorate, s store, voter common.Address, snap electorateSnapshot) (uint64, error) {
	frozen := s.frozenValidators(snap.id, voter).Len()
	if frozen > uint64(len(snap.validators)) {
		return 0, fmt.Errorf("%w: %d for %s", errInvalidStoredFrozen, frozen, voter)
	}
	var delegations uint64
	if electorate != nil {
		delegations = electorate.DelegationCount(s.State, voter)
	}
	return 1 + frozen + min(delegations, uint64(len(snap.validators))), nil
}

// finishTally adds each bonded validator's own vote, weighted by its delegator
// shares less those whose delegators voted, then clears the tally and decides
// the outcome as x/gov's tally does, against the tokens snap's validators hold.
func finishTally(s store, id uint64, prop proposal, params Params, snap electorateSnapshot) (tallyOutcome, error) {
	t := s.tally(id)
	if err := creditValidators(s, id, snap, &t, func(validator common.Address) *big.Int { return s.tallyDeduction(id, validator) }); err != nil {
		return tallyOutcome{}, err
	}
	for _, v := range snap.validators {
		if vote, _ := s.vote(id, v.Operator); len(vote) > 0 { // creditValidators checked every vote
			s.setVote(id, v.Operator, nil)
		}
		s.setTallyDeduction(id, v.Operator, new(big.Int))
	}
	s.setTally(id, tallyState{results: map[int32]*big.Int{
		OptionYes:        new(big.Int),
		OptionAbstain:    new(big.Int),
		OptionNo:         new(big.Int),
		OptionNoWithVeto: new(big.Int),
	}, power: new(big.Int)})

	out := tallyOutcome{results: t.results}
	bonded := snap.bonded()
	if bonded.Sign() == 0 {
		return out, nil
	}
	quorum, threshold := params.Quorum, params.Threshold
	if prop.isExpedited {
		quorum, threshold = params.ExpeditedQuorum, params.ExpeditedThreshold
	}
	if quoDec(t.power, new(big.Int).Mul(bonded, decOneInt)).Cmp(new(big.Int).SetUint64(quorum)) < 0 {
		out.burnDeposits = true
		return out, nil
	}
	nonAbstain := new(big.Int).Sub(t.power, t.results[OptionAbstain])
	if nonAbstain.Sign() == 0 {
		return out, nil
	}
	if quoDec(t.results[OptionNoWithVeto], t.power).Cmp(new(big.Int).SetUint64(params.VetoThreshold)) > 0 {
		out.burnDeposits = true
		return out, nil
	}
	out.passes = quoDec(t.results[OptionYes], nonAbstain).Cmp(new(big.Int).SetUint64(threshold)) > 0
	return out, nil
}

// liveTally returns the tally of proposal id, whose voting ends at end, as if
// its voting ended now, without writing state, as x/gov's TallyResult query
// does for a proposal in voting.
func liveTally(electorate Electorate, s store, id uint64, end abevm.EvmTimestamp) (tallyOutcome, error) {
	t := s.tally(id)
	snap, err := liveElectorate(electorate, s, t, end)
	if err != nil {
		return tallyOutcome{}, err
	}
	deductions := map[common.Address]*big.Int{}
	deducted := func(validator common.Address) *big.Int {
		if d, ok := deductions[validator]; ok {
			return d
		}
		return s.tallyDeduction(id, validator)
	}
	voters := s.votersByProposal(id)
	for i, n := uint64(0), voters.Len(); i < n && !s.State.Failed(); i++ {
		err := creditVoter(electorate, s, id, solstorage.MemberAddress(voters.At(i)), snap, &t, func(validator common.Address, shares *big.Int) {
			deductions[validator] = new(big.Int).Add(deducted(validator), shares)
		})
		if err != nil {
			return tallyOutcome{}, err
		}
	}
	if err := creditValidators(s, id, snap, &t, deducted); err != nil {
		return tallyOutcome{}, err
	}
	return tallyOutcome{results: t.results}, nil
}

// liveElectorate returns the electorate tally t, of a proposal whose voting
// ends at end, is weighed against if its voting ended now: the held electorate
// t is being counted against, else the oldest held electorate that holds
// through end, else electorate as it stands.
func liveElectorate(electorate Electorate, s store, t tallyState, end abevm.EvmTimestamp) (electorateSnapshot, error) {
	if t.counting {
		return s.electorate(t.electorate)
	}
	// A held electorate still holding is the electorate as it stands, so a
	// proposal still in voting weighs the same either way.
	if k, ok := s.electorateThrough(end); ok {
		return s.electorate(k)
	}
	return readElectorate(s.State, electorate)
}

// creditVoter adds voter's vote on proposal id to t through each of its
// delegations to a validator of snap, as voterDelegations reads them, passing
// deduct the shares it takes from that validator's own vote.
func creditVoter(electorate Electorate, s store, id uint64, voter common.Address, snap electorateSnapshot, t *tallyState, deduct func(common.Address, *big.Int)) error {
	vote, err := s.vote(id, voter)
	if err != nil || s.State.Failed() {
		return err
	}
	for _, d := range voterDelegations(electorate, s, voter, snap) {
		v := snap.byOperator[d.Validator]
		deduct(v.Operator, d.Shares)
		t.add(vote, votingPower(d.Shares, v))
	}
	return nil
}

// voterDelegations returns voter's shares in each validator of snap as they
// stood through snap's last block: the shares snap froze, and otherwise the
// shares electorate holds now. It reads voter's delegations from electorate,
// or snap's validators one by one when they are fewer. It stops early once a
// state read fails.
func voterDelegations(electorate Electorate, s store, voter common.Address, snap electorateSnapshot) []Delegation {
	var out []Delegation
	add := func(validator common.Address, shares *big.Int) {
		if _, ok := snap.byOperator[validator]; ok && shares.Sign() > 0 {
			out = append(out, Delegation{Validator: validator, Shares: shares})
		}
	}
	frozen := s.frozenValidators(snap.id, voter)
	isFrozen := map[common.Address]bool{}
	for i, n := uint64(0), frozen.Len(); i < n && !s.State.Failed(); i++ {
		validator := solstorage.MemberAddress(frozen.At(i))
		isFrozen[validator] = true
		add(validator, s.frozenShares(snap.id, voter, validator))
	}
	if electorate == nil {
		return out
	}
	if electorate.DelegationCount(s.State, voter) <= uint64(len(snap.validators)) {
		for _, d := range electorate.Delegations(s.State, voter) {
			if !isFrozen[d.Validator] {
				add(d.Validator, d.Shares)
			}
		}
		return out
	}
	for _, v := range snap.validators {
		if s.State.Failed() {
			break
		}
		if !isFrozen[v.Operator] {
			add(v.Operator, electorate.Delegation(s.State, voter, v.Operator))
		}
	}
	return out
}

// creditValidators adds each bonded validator's own vote on proposal id to t,
// weighted by its delegator shares less deducted(validator). It fails when
// more shares are deducted than the validator has.
func creditValidators(s store, id uint64, snap electorateSnapshot, t *tallyState, deducted func(common.Address) *big.Int) error {
	for _, v := range snap.validators {
		if s.State.Failed() {
			return nil
		}
		vote, err := s.vote(id, v.Operator)
		if err != nil {
			return err
		}
		if len(vote) == 0 {
			continue
		}
		remaining := new(big.Int).Sub(v.DelegatorShares, deducted(v.Operator))
		if remaining.Sign() < 0 {
			return fmt.Errorf("%w: %s", errDeductionsExceedShares, v.Operator)
		}
		t.add(vote, votingPower(remaining, v))
	}
	return nil
}

// votingPower is shares of v's delegator shares, in 1e18-scaled tokens.
func votingPower(shares *big.Int, v Validator) *big.Int {
	return quoDec(new(big.Int).Mul(shares, v.BondedTokens), v.DelegatorShares)
}

// add credits power to vote's options by their weights. store.vote returns
// only options in Yes..NoWithVeto.
func (t *tallyState) add(vote []weightedVote, power *big.Int) {
	for _, option := range vote {
		result := t.results[option.option]
		result.Add(result, mulDec(power, new(big.Int).SetUint64(option.weight)))
	}
	t.power.Add(t.power, power)
}

// recordTally sets p's tally to o's voting power in whole tokens.
func (p *proposal) recordTally(o tallyOutcome) {
	p.tallyYes = o.tokens(OptionYes)
	p.tallyAbstain = o.tokens(OptionAbstain)
	p.tallyNo = o.tokens(OptionNo)
	p.tallyNoWithVeto = o.tokens(OptionNoWithVeto)
}

// tokens returns option's voting power, truncated to whole tokens.
func (o tallyOutcome) tokens(option int32) *big.Int {
	return new(big.Int).Quo(o.results[option], decOneInt)
}

var decOneInt = new(big.Int).SetUint64(decOne)

// mulDec multiplies 1e18-scaled decimals as sdk.Dec's Mul does.
func mulDec(a, b *big.Int) *big.Int {
	return roundDec(new(big.Int).Mul(a, b))
}

// quoDec divides 1e18-scaled decimals as sdk.Dec's Quo does.
func quoDec(a, b *big.Int) *big.Int {
	q := new(big.Int).Mul(a, decOneInt)
	q.Mul(q, decOneInt)
	return roundDec(q.Quo(q, b))
}

// roundDec divides non-negative x by 1e18, rounding half to even, as
// sdk.Dec's chopPrecisionAndRound does.
func roundDec(x *big.Int) *big.Int {
	q, r := new(big.Int).QuoRem(x, decOneInt, new(big.Int))
	switch r.Lsh(r, 1).Cmp(decOneInt) {
	case 1:
		q.Add(q, big.NewInt(1))
	case 0:
		if q.Bit(0) == 1 {
			q.Add(q, big.NewInt(1))
		}
	}
	return q
}
