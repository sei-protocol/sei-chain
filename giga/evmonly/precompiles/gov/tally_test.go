package gov

import (
	"errors"
	"math/big"
	"testing"

	"github.com/ethereum/go-ethereum/common"
	"github.com/stretchr/testify/require"

	"github.com/sei-protocol/sei-chain/giga/evmonly/precompiles"
	"github.com/sei-protocol/sei-chain/giga/evmonly/precompiles/solstorage"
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
	require.Equal(t, uint64(1+len(snap.validators)), must(voterCost(e, s, id, alice, snap)), "alice's bonded validators are read one by one")
	require.Equal(t, []Delegation{
		{Validator: v1, Shares: big.NewInt(10)},
		{Validator: v2, Shares: big.NewInt(30)},
	}, voterDelegations(e, s, id, alice, snap))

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

func TestTallyWeighsTheElectorateItBeganCountingWith(t *testing.T) {
	e := delegatedElectorate()
	h := newElectedHarness(t, e)
	id := countPartly(h)
	before := tally(h.tallyResult(id))
	closeEpoch(h, e, true)
	s := newStore(h.state)
	require.Equal(t, []common.Hash{solstorage.AddressKey(v1), solstorage.AddressKey(v2)}, members(s.frozenValidators(id, alice)))
	require.Zero(t, s.frozenValidators(id, bob).Len(), "bob has no vote to count")
	require.Equal(t, before, tally(h.tallyResult(id)), "the live tally weighs what the count will")

	h.endBlock(1)
	got := h.proposal(id)
	require.Equal(t, StatusPassed, got.Status)
	require.Equal(t, [4]string{"80", "0", "50", "0"}, tally(got.FinalTallyResult), "as TestTallyDeductsDelegatorVotesFromValidators")
	require.Zero(t, s.frozenValidators(id, alice).Len(), "frozen delegations are cleared as they are counted")
	require.Zero(t, s.frozenShares(id, alice, v1).Sign())
	require.Empty(t, s.tallyElectorate(id).validators, "the stored electorate is cleared when the tally finishes")
	require.False(t, s.inTallyElectorate(id, v1))
}

func TestTallyWithoutFrozenDelegationsWeighsThemAsTheyStand(t *testing.T) {
	e := delegatedElectorate()
	h := newElectedHarness(t, e)
	id := countPartly(h)
	closeEpoch(h, e, false)

	h.endBlock(1)
	got := h.proposal(id)
	require.Equal(t, StatusPassed, got.Status)
	// alice's 90 shares of v2 are weighed at v2's stored 60 tokens for 60
	// shares, and v1 keeps all 50 of its stored shares.
	require.Equal(t, [4]string{"100", "0", "90", "0"}, tally(got.FinalTallyResult))
}

func TestFreezeDelegationRecordsOnlyWhatTheCountNeeds(t *testing.T) {
	e := delegatedElectorate()
	h := newElectedHarness(t, e)
	s := newStore(h.state)
	id := h.open(textProposal, usei(10))
	h.vote(alice, id, OptionNo)

	h.gov.FreezeDelegation(h.state, alice, v1)
	require.Zero(t, s.frozenValidators(id, alice).Len(), "nothing records before counting begins")

	id = countPartly(h)
	h.gov.FreezeDelegation(h.state, bob, v1)
	require.Zero(t, s.frozenValidators(id, bob).Len(), "bob has no vote")
	h.gov.FreezeDelegation(h.state, alice, v3)
	require.Zero(t, s.frozenValidators(id, alice).Len(), "v3 is outside the stored electorate")
	counted := depositor(endBlockBudget - 1)
	h.gov.FreezeDelegation(h.state, counted, v1)
	require.Zero(t, s.frozenValidators(id, counted).Len(), "the vote is counted")

	h.gov.FreezeDelegation(h.state, alice, v1)
	e.delegations[alice] = nil
	h.gov.FreezeDelegation(h.state, alice, v1)
	require.Equal(t, []common.Hash{solstorage.AddressKey(v1)}, members(s.frozenValidators(id, alice)))
	require.Equal(t, big.NewInt(10), s.frozenShares(id, alice, v1), "a delegation records once")

	Precompile{}.FreezeDelegation(h.state, alice, v2)
	require.False(t, s.frozenValidators(id, alice).Contains(solstorage.AddressKey(v2)), "gov without an electorate records nothing")
}

func TestStoredFrozenDelegationsPastTheElectorateFailTheProposal(t *testing.T) {
	e := delegatedElectorate()
	h := newElectedHarness(t, e)
	id := countPartly(h)
	s := newStore(h.state)
	for i := range 3 {
		s.frozenValidators(id, alice).Add(solstorage.AddressKey(depositor(i)))
	}

	h.endBlock(1)
	require.Equal(t, StatusFailed, h.status(id))
	require.Len(t, h.failures, 1)
	require.ErrorIs(t, h.failures[0], precompiles.ErrDegraded)
	require.ErrorIs(t, h.failures[0], errInvalidStoredFrozen)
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
	require.Len(t, h.failures, 1)
	require.ErrorIs(t, h.failures[0], errElectorate)
	require.Zero(t, h.state.GetBalance(DepositEscrow).Sign(), "the deposit is refunded")
}
