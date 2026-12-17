package gov

import (
	"errors"
	"math/big"
	"testing"

	"github.com/ethereum/go-ethereum/common"
	"github.com/stretchr/testify/require"

	"github.com/sei-protocol/sei-chain/giga/evmonly/precompiles"
	"github.com/sei-protocol/sei-chain/giga/evmonly/precompiles/solstorage"
	abevm "github.com/sei-protocol/sei-chain/sei-tendermint/autobahn/evm"
)

var v3 = common.HexToAddress("0x00000000000000000000000000000000000000a3")

// failingElectorate is an Electorate whose bonded validators cannot be read.
type failingElectorate struct{ *testElectorate }

var errUnreadable = errors.New("unreadable")

func (failingElectorate) BondedValidators(precompiles.State) ([]Validator, error) {
	return nil, errUnreadable
}

func TestDelegatorVotesOverrideTheirValidator(t *testing.T) {
	// v1 and v2 hold 100 tokens for 100 shares each. alice holds 60 of v1's
	// shares and bob 10.
	e := &testElectorate{
		validators: []Validator{
			{Operator: v1, BondedTokens: big.NewInt(100), DelegatorShares: big.NewInt(100)},
			{Operator: v2, BondedTokens: big.NewInt(100), DelegatorShares: big.NewInt(100)},
		},
		delegations: map[common.Address][]Delegation{
			alice: {{Validator: v1, Shares: big.NewInt(60)}},
			bob:   {{Validator: v1, Shares: big.NewInt(10)}},
		},
	}
	for name, tc := range map[string]struct {
		votes  map[common.Address]int32
		status int32
		tally  [4]string
	}{
		"the validator votes its delegators' shares": {
			votes:  map[common.Address]int32{v1: OptionYes},
			status: StatusPassed,
			tally:  [4]string{"100", "0", "0", "0"},
		},
		"a delegator's vote takes its shares from the validator's": {
			votes:  map[common.Address]int32{v1: OptionYes, alice: OptionNo},
			status: StatusRejected,
			tally:  [4]string{"40", "0", "60", "0"},
		},
		"delegators vote their shares when the validator does not": {
			votes:  map[common.Address]int32{alice: OptionYes, bob: OptionNo},
			status: StatusPassed, // 70 of 200 bonded tokens is past quorum
			tally:  [4]string{"60", "0", "10", "0"},
		},
		"delegators alone short of quorum burn the deposits": {
			votes:  map[common.Address]int32{bob: OptionYes},
			status: StatusRejected,
			tally:  [4]string{"10", "0", "0", "0"},
		},
	} {
		t.Run(name, func(t *testing.T) {
			h := newElectedHarness(t, e)
			id := h.open(textProposal, usei(10))
			for _, voter := range []common.Address{v1, alice, bob} {
				if option, ok := tc.votes[voter]; ok {
					h.vote(voter, id, option)
				}
			}
			h.time += testParams.VotingPeriod
			h.endBlock(1)
			got := h.proposal(id)
			require.Equal(t, tc.status, got.Status)
			require.Equal(t, tc.tally, tally(got.FinalTallyResult))
		})
	}
}

func TestVoterCostIsCappedByTheElectorate(t *testing.T) {
	e := delegatedElectorate()
	// alice also delegates to 1,000 validators outside the bonded set.
	for i := range 1_000 {
		e.delegations[alice] = append(e.delegations[alice], Delegation{Validator: depositor(i), Shares: big.NewInt(1)})
	}
	h := newElectedHarness(t, e)
	id := h.open(textProposal, usei(10))
	h.vote(alice, id, OptionNo)
	h.vote(v1, id, OptionYes)

	s := newStore(h.state)
	snap := must(readElectorate(h.state, e))
	require.Equal(t, uint64(1+len(snap.validators)), must(voterCost(e, s, alice, snap)), "alice's bonded validators are read one by one")
	require.Equal(t, []Delegation{
		{Validator: v1, Shares: big.NewInt(10)},
		{Validator: v2, Shares: big.NewInt(30)},
	}, voterDelegations(e, s, alice, snap))

	h.time += testParams.VotingPeriod
	h.endBlock(1)
	got := h.proposal(id)
	require.Equal(t, StatusPassed, got.Status)
	require.Equal(t, [4]string{"80", "0", "50", "0"}, tally(got.FinalTallyResult), "as TestTallyDeductsDelegatorVotesFromValidators")
}

// countPartly opens a proposal on h's electorate, has alice vote No and v1
// vote Yes, and ends its voting period with zero-power votes enough that the
// first EndBlock counts neither alice's vote nor v1's.
func countPartly(h *harness) uint64 {
	id := h.open(textProposal, usei(10))
	h.vote(alice, id, OptionNo) // counted last
	h.vote(v1, id, OptionYes)
	for d := range endBlockBudget {
		h.vote(depositor(d), id, OptionNo)
	}
	h.time += testParams.VotingPeriod
	h.endBlock(0)
	s := newStore(h.state)
	require.True(h.t, s.tallyCounting(id))
	require.True(h.t, s.votersByProposal(id).Contains(solstorage.AddressKey(alice)))
	require.True(h.t, s.votersByProposal(id).Contains(solstorage.AddressKey(v1)))
	return id
}

// closeEpoch changes e as an epoch's end might, calling FreezeDelegation
// before each delegation it changes when freeze is set: alice undelegates
// from v1 and delegates 60 more shares to v2, and bob, who did not vote,
// delegates 50 shares to v1.
func closeEpoch(h *harness, e *testElectorate, freeze bool) {
	if freeze {
		h.gov.FreezeDelegation(h.state, alice, v1)
		h.gov.FreezeDelegation(h.state, alice, v2)
		h.gov.FreezeDelegation(h.state, bob, v1)
	}
	e.validators = []Validator{
		{Operator: v1, BondedTokens: big.NewInt(180), DelegatorShares: big.NewInt(90)},
		{Operator: v2, BondedTokens: big.NewInt(120), DelegatorShares: big.NewInt(120)},
	}
	e.delegations = map[common.Address][]Delegation{
		alice: {{Validator: v2, Shares: big.NewInt(90)}},
		bob:   {{Validator: v1, Shares: big.NewInt(50)}},
	}
}

// requireNothingHeld fails unless gov holds no electorate and electorate k,
// which it held, is cleared.
func requireNothingHeld(t *testing.T, s store, k uint64) {
	t.Helper()
	first, last := s.heldElectorates()
	require.Greater(t, first, last, "no electorate is held")
	require.Empty(t, must(s.electorateOperators(k)))
	require.False(t, s.inElectorate(k, v1))
	require.Zero(t, s.electorateUntil(k))
	require.Zero(t, s.frozenDelegators(k).Len())
	require.Zero(t, s.frozenValidators(k, alice).Len())
	require.Zero(t, s.frozenShares(k, alice, v1).Sign())
}

func TestTallyWeighsTheElectorateItBeganCountingWith(t *testing.T) {
	e := delegatedElectorate()
	h := newElectedHarness(t, e)
	id := countPartly(h)
	before := tally(h.tallyResult(id))
	closeEpoch(h, e, true)
	s := newStore(h.state)
	k := s.tally(id).electorate
	require.Equal(t, []common.Hash{solstorage.AddressKey(v1), solstorage.AddressKey(v2)}, members(s.frozenValidators(k, alice)))
	require.Equal(t, []common.Hash{solstorage.AddressKey(v1)}, members(s.frozenValidators(k, bob)), "a delegation freezes whether or not its delegator voted")
	require.Equal(t, before, tally(h.tallyResult(id)), "the live tally weighs what the count will")

	h.endBlock(1)
	got := h.proposal(id)
	require.Equal(t, StatusPassed, got.Status)
	require.Equal(t, [4]string{"80", "0", "50", "0"}, tally(got.FinalTallyResult), "as TestTallyDeductsDelegatorVotesFromValidators")

	h.endBlock(1)
	requireNothingHeld(t, s, k)
}

func TestTallyWithoutFrozenDelegationsWeighsThemAsTheyStand(t *testing.T) {
	e := delegatedElectorate()
	h := newElectedHarness(t, e)
	id := countPartly(h)
	closeEpoch(h, e, false)

	h.endBlock(1)
	got := h.proposal(id)
	require.Equal(t, StatusPassed, got.Status)
	// alice's 90 shares of v2 are weighed at v2's held 60 tokens for 60
	// shares, and v1 keeps all 50 of its held shares.
	require.Equal(t, [4]string{"100", "0", "90", "0"}, tally(got.FinalTallyResult))
}

func TestProposalsDueTogetherWeighTheSameElectorate(t *testing.T) {
	e := delegatedElectorate()
	e.changes = true
	h := newElectedHarness(t, e)
	first := h.open(textProposal, usei(10))
	for d := range endBlockBudget {
		h.vote(depositor(d), first, OptionNo)
	}
	second := h.open(textProposal, usei(10))
	h.vote(alice, second, OptionNo)
	h.vote(v1, second, OptionYes)
	h.time += testParams.VotingPeriod
	end := h.time
	h.endBlock(1)
	s := newStore(h.state)
	require.True(t, s.tallyCounting(first))
	require.False(t, s.tallyCounting(second), "counting the first proposal spent the budget")
	held, _ := s.heldElectorates()
	require.Equal(t, abevm.EvmTimestamp(end), s.electorateUntil(held), "the electorate may change after the block")

	closeEpoch(h, e, true)
	require.Equal(t, [4]string{"80", "0", "50", "0"}, tally(h.tallyResult(second)), "the live tally weighs what the count will")
	h.endBlock(1)
	got := h.proposal(second)
	require.Equal(t, StatusPassed, got.Status)
	require.Equal(t, [4]string{"80", "0", "50", "0"}, tally(got.FinalTallyResult), "as TestTallyDeductsDelegatorVotesFromValidators")

	h.endBlock(1)
	requireNothingHeld(t, s, held)
	requireNothingHeld(t, s, held+1)
}

func TestTallyResultOfAProposalEndingAfterTheHeldElectorateIsLive(t *testing.T) {
	e := delegatedElectorate()
	h := newElectedHarness(t, e)
	first := h.open(textProposal, usei(10))
	for d := range endBlockBudget {
		h.vote(depositor(d), first, OptionNo)
	}
	h.time += testParams.VotingPeriod / 2
	second := h.open(textProposal, usei(10))
	h.vote(alice, second, OptionNo)
	h.vote(v1, second, OptionYes)
	h.time += testParams.VotingPeriod / 2
	h.endBlock(0)
	s := newStore(h.state)
	held, _ := s.heldElectorates()
	require.Zero(t, s.electorateUntil(held), "the held electorate still holds")

	require.Equal(t, [4]string{"80", "0", "50", "0"}, tally(h.tallyResult(second)), "as TestTallyResultIsLiveDuringVoting")
	closeEpoch(h, e, true)
	s.setElectorateUntil(held, abevm.EvmTimestamp(h.time))
	require.Equal(t, [4]string{"180", "0", "90", "0"}, tally(h.tallyResult(second)), "a proposal ending after the electorate weighs the stake as it stands")
}

func TestFreezeDelegationRecordsInEachHeldElectorateWithTheValidator(t *testing.T) {
	e := delegatedElectorate()
	h := newElectedHarness(t, e)
	s := newStore(h.state)
	h.gov.FreezeDelegation(h.state, alice, v1)
	first, last := s.heldElectorates()
	require.Greater(t, first, last, "nothing records while no electorate is held")
	require.Zero(t, s.frozenValidators(first, alice).Len())

	older := s.captureElectorate(must(readElectorate(h.state, e)))
	s.setElectorateUntil(older, abevm.EvmTimestamp(h.time))
	e.validators = e.validators[1:] // v1 leaves the bonded set
	newer := s.captureElectorate(must(readElectorate(h.state, e)))

	for _, v := range []common.Address{v1, v2, v3} {
		h.gov.FreezeDelegation(h.state, alice, v)
	}
	require.Equal(t, []common.Hash{solstorage.AddressKey(v1), solstorage.AddressKey(v2)}, members(s.frozenValidators(older, alice)))
	require.Equal(t, []common.Hash{solstorage.AddressKey(v2)}, members(s.frozenValidators(newer, alice)), "v1 is outside the newer electorate")
	require.Equal(t, []common.Hash{solstorage.AddressKey(alice)}, members(s.frozenDelegators(older)))

	e.delegations[alice] = nil
	h.gov.FreezeDelegation(h.state, alice, v2)
	require.Equal(t, big.NewInt(30), s.frozenShares(newer, alice, v2), "a delegation records once per electorate")

	Precompile{}.FreezeDelegation(h.state, bob, v2)
	require.Zero(t, s.frozenValidators(newer, bob).Len(), "gov without an electorate records nothing")
}

func TestStoredFrozenDelegationsPastTheElectorateFailTheProposal(t *testing.T) {
	e := delegatedElectorate()
	h := newElectedHarness(t, e)
	id := countPartly(h)
	s := newStore(h.state)
	k := s.tally(id).electorate
	for i := range 3 {
		s.frozenValidators(k, alice).Add(solstorage.AddressKey(depositor(i)))
	}

	h.endBlock(1)
	require.Equal(t, StatusFailed, h.status(id))
	require.Len(t, h.failures, 1)
	require.ErrorIs(t, h.failures[0], precompiles.ErrDegraded)
	require.ErrorIs(t, h.failures[0], errInvalidStoredFrozen)
}

func TestTallyCountingAnElectorateNoLongerHeldFails(t *testing.T) {
	e := delegatedElectorate()
	h := newElectedHarness(t, e)
	id := countPartly(h)
	s := newStore(h.state)
	s.setReleasedElectorates(s.tally(id).electorate)

	h.endBlock(1)
	require.Equal(t, StatusFailed, h.status(id))
	require.Len(t, h.failures, 1)
	require.ErrorIs(t, h.failures[0], errInvalidStoredElectorate)
}

func TestStoredElectorateLargerThanACommitteeFails(t *testing.T) {
	e := delegatedElectorate()
	h := newElectedHarness(t, e)
	id := countPartly(h)
	s := newStore(h.state)
	k := s.tally(id).electorate
	s.SetWord(at(electorateBase(k), electorateOperators), solstorage.Slot(maxElectorate+1))
	_, err := h.call(alice, callOpts{}, TallyResultMethod, id)
	require.ErrorIs(t, err, errInvalidStoredElectorate)

	h.endBlock(1)
	require.Equal(t, StatusFailed, h.status(id))
	require.Len(t, h.failures, 1)
	require.ErrorIs(t, h.failures[0], errInvalidStoredElectorate)

	h.endBlock(1)
	require.Len(t, h.failures, 1, "the electorate is released without clearing it")
	require.ErrorIs(t, h.failures[0], precompiles.ErrDegraded)
	require.ErrorIs(t, h.failures[0], errInvalidStoredElectorate)
	first, last := s.heldElectorates()
	require.Greater(t, first, last)
}

func TestDeductionsPastAValidatorsSharesFailTheProposal(t *testing.T) {
	e := delegatedElectorate()
	e.delegations[alice] = []Delegation{{Validator: v1, Shares: big.NewInt(60)}} // v1 has 50
	h := newElectedHarness(t, e)
	id := h.open(textProposal, usei(10))
	h.vote(alice, id, OptionNo)
	h.vote(v1, id, OptionYes)

	h.time += testParams.VotingPeriod
	h.endBlock(1)
	require.Equal(t, StatusFailed, h.status(id))
	require.Len(t, h.failures, 1)
	require.ErrorIs(t, h.failures[0], errDeductionsExceedShares)
}

func TestUnreadableElectorateFailsTheProposal(t *testing.T) {
	h := newElectedHarness(t, failingElectorate{&testElectorate{}})
	id := h.open(textProposal, usei(10))
	h.vote(alice, id, OptionYes)
	_, err := h.call(alice, callOpts{}, TallyResultMethod, id)
	require.ErrorIs(t, err, errUnreadable)

	h.time += testParams.VotingPeriod
	h.endBlock(1)
	require.Equal(t, StatusFailed, h.status(id))
	require.Len(t, h.failures, 2)
	require.ErrorIs(t, h.failures[0], errElectorate, "the electorate is not held")
	require.ErrorIs(t, h.failures[1], errNoElectorate)
	require.Zero(t, h.state.GetBalance(DepositEscrow).Sign(), "the deposit is refunded")
}
