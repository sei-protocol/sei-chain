package staking

import (
	"errors"
	"math/big"
	"strings"
	"testing"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/stretchr/testify/require"

	"github.com/sei-protocol/sei-chain/giga/evmonly/precompiles"
	"github.com/sei-protocol/sei-chain/giga/evmonly/precompiles/dec"
	"github.com/sei-protocol/sei-chain/sei-tendermint/libs/utils"
)

var (
	dave = common.HexToAddress("0x00000000000000000000000000000000000da7e0")
	erin = common.HexToAddress("0x00000000000000000000000000000000000e1210")
)

// day is one day in nanoseconds.
const day = uint64(24 * time.Hour)

// testDescription is the description createArgsFor gives.
var testDescription = Description{
	Moniker:         "moniker",
	Identity:        "identity",
	Website:         "https://example.com",
	SecurityContact: "security@example.com",
	Details:         "details",
}

// keepDescription keeps every field of a validator's description.
var keepDescription = Description{doNotModify, doNotModify, doNotModify, doNotModify, doNotModify}

// percent returns n percent, 1e18-scaled.
func percent(n int64) *big.Int {
	return new(big.Int).Mul(big.NewInt(n), new(big.Int).Div(dec.One(), big.NewInt(100)))
}

// createArgs are createValidator's arguments.
type createArgs struct {
	pubkey                       common.Hash
	description                  Description
	rate, maxRate, maxChangeRate *big.Int
	minSelf                      *big.Int
}

// createArgsFor returns createValidator's arguments for op: op's address as its
// consensus key, testDescription, a 10% commission rate of at most 20% that
// changes by at most 1%, and a minimum self-delegation of 1 SEI.
func createArgsFor(op common.Address) createArgs {
	return createArgs{
		pubkey:        common.BytesToHash(op[:]),
		description:   testDescription,
		rate:          percent(10),
		maxRate:       percent(20),
		maxChangeRate: percent(1),
		minSelf:       sei(1),
	}
}

// createCall runs createValidator as op with value and a's arguments.
func (h *harness) createCall(op common.Address, opts callOpts, a createArgs) error {
	return h.call(op, opts, CreateValidatorMethod, [32]byte(a.pubkey), a.description, a.rate, a.maxRate, a.maxChangeRate, a.minSelf)
}

// stageCreate funds op with self and creates op's validator with a's
// arguments, staging self as its self-delegation.
func (h *harness) stageCreate(op common.Address, self *big.Int, a createArgs) error {
	h.fund(op, self)
	return h.createCall(op, callOpts{value: self}, a)
}

// edit runs editValidator as op.
func (h *harness) edit(op common.Address, d Description, rate, minSelf *big.Int) error {
	return h.call(op, callOpts{}, EditValidatorMethod, d, rate, minSelf)
}

func (h *harness) validatorRecord(op common.Address) Validator {
	v, err := queryAs[Validator](h, ValidatorMethod, op)
	require.NoError(h.t, err)
	return v
}

// requireRemoved checks that op has no validator and no index names it.
func (h *harness) requireRemoved(op common.Address) {
	s := h.store()
	_, ok := s.validator(op)
	require.False(h.t, ok, "%s has no validator", op)
	require.Zero(h.t, s.validatorByPubkey(common.BytesToHash(op[:])), "%s's consensus key is free", op)
	require.NotContains(h.t, h.powerIndex(), op)
}

func TestCreateValidatorStagesItsSelfDelegation(t *testing.T) {
	h := newHarness(t, testParams)
	var hooks hookLog
	h.staking.Hooks = loggingHooks{&hooks}
	created := h.time
	require.NoError(t, h.stageCreate(dave, sei(25), createArgsFor(dave)))

	require.Equal(t, hookLog{"AfterValidatorCreated " + dave.Hex()}, hooks)
	require.Equal(t, Validator{
		Operator:                dave,
		ConsensusPubkey:         common.BytesToHash(dave[:]),
		Status:                  statusUnbonded,
		Tokens:                  unpackedZero,
		DelegatorShares:         unpackedZero,
		Description:             testDescription,
		CommissionRate:          percent(10),
		CommissionMaxRate:       percent(20),
		CommissionMaxChangeRate: percent(1),
		CommissionUpdateTime:    created,
		MinSelfDelegation:       sei(1),
		PendingCommissionRate:   unpackedZero,
	}, h.validatorRecord(dave), "the validator exists at once, holding no stake")
	require.Equal(t, dave, h.store().validatorByPubkey(common.BytesToHash(dave[:])))
	require.Equal(t, []common.Address{val1, val2, val3}, h.powerIndex(), "it is ranked once its self-delegation takes effect")
	require.Equal(t, sei(25), h.state.GetBalance(StagedEscrow))
	require.Zero(t, h.state.GetBalance(dave).Sign())
	require.Equal(t, []StagedOperation{
		{Epoch: 1, Kind: stagedDelegate, Delegator: dave, Validator: dave, Amount: sei(25), Shares: unpackedZero},
	}, queryAll[StagedOperation](h, StagedOperationsMethod, dave), "the self-delegation is staged as a delegate")

	log := h.state.logs[len(h.state.logs)-1]
	require.Equal(t, []common.Hash{ABI.Events[ValidatorCreatedEvent].ID, addressTopic(dave)}, log.Topics)
	data, err := ABI.Events[ValidatorCreatedEvent].Inputs.NonIndexed().Unpack(log.Data)
	require.NoError(t, err)
	require.Equal(t, []interface{}{[32]byte(common.BytesToHash(dave[:])), testDescription.Moniker, sei(25), uint64(1)}, data)
	h.requireInvariants(dave)

	hooks = nil
	h.endEpoch(0)
	require.Empty(t, h.failures)
	require.Equal(t, []BondedValidator{
		{Operator: val1, ConsensusPubkey: common.BytesToHash(val1[:]), Power: 30},
		{Operator: dave, ConsensusPubkey: common.BytesToHash(dave[:]), Power: 25},
	}, must(EpochValidators(h.state)), "the end of the epoch it is created in snapshots it")
	require.Equal(t, []validatorPower{{val1, 30}, {val2, 20}}, h.lastValidators(), "it is not bonded yet")
	require.Empty(t, hooks)

	h.endEpoch(1)
	require.Empty(t, h.failures)
	require.Equal(t, []validatorPower{{val1, 30}, {dave, 25}}, h.lastValidators(), "the next epoch's end bonds it, outranking val2")
	require.Equal(t, []common.Address{val1, dave, val2, val3}, h.powerIndex())
	require.Equal(t, statusUnbonding, h.validator(val2).status)
	require.Equal(t, dec.FromInt(sei(25)), h.shares(dave, dave))
	require.Equal(t, hookLog{
		"BeforeDelegationCreated " + dave.Hex() + " " + dave.Hex(),
		"AfterDelegationModified " + dave.Hex() + " " + dave.Hex(),
		"AfterValidatorBonded " + dave.Hex(),
		"AfterValidatorBeginUnbonding " + val2.Hex(),
	}, hooks)
	require.Zero(t, h.state.GetBalance(StagedEscrow).Sign())
	h.requireInvariants(dave)
}

func TestACreatedValidatorBelowTheBondedSetStaysUnbonded(t *testing.T) {
	h := newHarness(t, testParams)
	require.NoError(t, h.stageCreate(dave, sei(5), createArgsFor(dave)))
	h.endEpoch(0)
	h.endEpoch(1)
	require.Equal(t, []validatorPower{{val1, 30}, {val2, 20}}, h.lastValidators())
	v := h.validator(dave)
	require.Equal(t, statusUnbonded, v.status)
	require.Equal(t, sei(5), v.tokens)
	require.Equal(t, sei(15), h.state.GetBalance(NotBondedEscrow), "its tokens join val3's in the not-bonded escrow")
	require.Equal(t, []common.Address{val1, val2, val3, dave}, h.powerIndex())
	h.requireInvariants(dave)
}

func TestCreateValidatorRejectsBadCalls(t *testing.T) {
	long := func(n int) string { return strings.Repeat("x", n) }
	for name, tc := range map[string]struct {
		self *big.Int
		edit func(*createArgs)
		want error
	}{
		"no consensus key":             {sei(1), func(a *createArgs) { a.pubkey = common.Hash{} }, errNoConsensusKey},
		"no minimum":                   {sei(1), func(a *createArgs) { a.minSelf = new(big.Int) }, errMinSelfDelegationNotPositive},
		"a minimum of part of a usei":  {sei(1), func(a *createArgs) { a.minSelf = big.NewInt(1) }, errInvalidAmount},
		"a value of part of a usei":    {new(big.Int).Add(sei(1), big.NewInt(1)), func(*createArgs) {}, errInvalidAmount},
		"a value below the minimum":    {sei(1), func(a *createArgs) { a.minSelf = sei(2) }, errSelfDelegationBelowMinimum},
		"a value worth no power":       {new(big.Int).Sub(sei(1), weiPerUsei), func(a *createArgs) { a.minSelf = weiPerUsei }, errSelfDelegationPowerless},
		"an empty description":         {sei(1), func(a *createArgs) { a.description = Description{} }, errEmptyDescription},
		"a long moniker":               {sei(1), func(a *createArgs) { a.description.Moniker = long(71) }, errDescriptionTooLong},
		"a long identity":              {sei(1), func(a *createArgs) { a.description.Identity = long(3001) }, errDescriptionTooLong},
		"a long website":               {sei(1), func(a *createArgs) { a.description.Website = long(141) }, errDescriptionTooLong},
		"a long security contact":      {sei(1), func(a *createArgs) { a.description.SecurityContact = long(141) }, errDescriptionTooLong},
		"long details":                 {sei(1), func(a *createArgs) { a.description.Details = long(281) }, errDescriptionTooLong},
		"a max rate above one":         {sei(1), func(a *createArgs) { a.maxRate = new(big.Int).Add(dec.One(), big.NewInt(1)) }, errCommissionHuge},
		"a rate above the max":         {sei(1), func(a *createArgs) { a.rate = percent(21) }, errCommissionGTMaxRate},
		"a change rate above the max":  {sei(1), func(a *createArgs) { a.maxChangeRate = percent(21) }, errCommissionChangeRateGTMaxRate},
		"a rate above a zero max rate": {sei(1), func(a *createArgs) { a.maxRate, a.maxChangeRate = new(big.Int), new(big.Int) }, errCommissionGTMaxRate},
		"a change rate above zero max": {sei(1), func(a *createArgs) { a.rate, a.maxRate = new(big.Int), new(big.Int) }, errCommissionChangeRateGTMaxRate},
	} {
		t.Run(name, func(t *testing.T) {
			h := newHarness(t, testParams)
			a := createArgsFor(dave)
			tc.edit(&a)
			requireReverts(t, h.stageCreate(dave, tc.self, a), tc.want)
			h.requireRemoved(dave)
			h.requireInvariants(dave)
		})
	}

	h := newHarness(t, testParams)
	requireReverts(t, h.createCall(dave, callOpts{}, createArgsFor(dave)), errInvalidAmount, "no value")
	h.fund(dave, sei(1))
	require.ErrorIs(t, h.createCall(dave, callOpts{value: sei(1), readOnly: true}, createArgsFor(dave)), errStaticCall)
	require.ErrorIs(t, h.createCall(dave, callOpts{value: sei(1), delegateCall: true}, createArgsFor(dave)), errDelegateCall)
	require.ErrorIs(t, h.stageCreate(val1, sei(1), createArgsFor(dave)), errValidatorExists, "val1 has a validator")
	require.ErrorIs(t, h.stageCreate(dave, sei(1), createArgsFor(val1)), errPubkeyExists, "val1's key is taken")
	h.requireRemoved(dave)
	h.requireInvariants(dave)
}

func TestCreateValidatorAcceptsTheLongestDescription(t *testing.T) {
	h := newHarness(t, testParams)
	a := createArgsFor(dave)
	a.description = Description{
		Moniker:         strings.Repeat("m", maxMonikerLength),
		Identity:        strings.Repeat("i", maxIdentityLength),
		Website:         strings.Repeat("w", maxWebsiteLength),
		SecurityContact: strings.Repeat("s", maxSecurityContactLength),
		Details:         strings.Repeat("d", maxDetailsLength),
	}
	a.rate, a.maxRate, a.maxChangeRate = dec.One(), dec.One(), dec.One()
	require.NoError(t, h.stageCreate(dave, sei(1), a))
	require.Equal(t, a.description, h.validatorRecord(dave).Description)
	require.Equal(t, dec.One(), h.validatorRecord(dave).CommissionRate)
}

func TestCreateValidatorKeepsTheVotingPowerRatio(t *testing.T) {
	params := testParams
	params.MaxVotingPowerRatio = new(big.Int).Div(dec.One(), big.NewInt(2))
	params.MaxVotingPowerEnforcementThreshold = big.NewInt(1)
	h := newHarness(t, params)
	require.ErrorIs(t, h.stageCreate(dave, sei(51), createArgsFor(dave)), errExceedMaxVotingPower, "51 of 101")
	h.requireRemoved(dave)
	require.NoError(t, h.stageCreate(dave, sei(50), createArgsFor(dave)), "50 of 100")
	h.requireInvariants(dave)
}

func TestCreateValidatorWaitsForTheFirstBondedSet(t *testing.T) {
	h := newGenesisHarness(t, testParams)
	require.ErrorIs(t, h.stageCreate(dave, sei(1), createArgsFor(dave)), errNotStarted)
	require.ErrorIs(t, h.edit(val1, testDescription, keepCommissionRate, new(big.Int)), errNotStarted)
}

func TestCreateValidatorFollowsCreateValidatorEnabledAsItStands(t *testing.T) {
	params := testParams
	params.CreateValidatorEnabled = false
	h := newHarness(t, params)
	h.validator(val1)
	require.ErrorIs(t, h.stageCreate(dave, sei(1), createArgsFor(dave)), errCreateValidatorDisabled, "genesis validators are created while creation is off")
	h.requireRemoved(dave)

	h.govern("CreateValidatorEnabled", big.NewInt(1))
	require.NoError(t, h.stageCreate(dave, sei(1), createArgsFor(dave)), "turning creation on acts before the epoch ends")

	h.govern("CreateValidatorEnabled", new(big.Int))
	require.ErrorIs(t, h.stageCreate(erin, sei(1), createArgsFor(erin)), errCreateValidatorDisabled, "so does turning it off")
	h.requireRemoved(erin)
	require.NoError(t, h.edit(dave, testDescription, keepCommissionRate, new(big.Int)), "an existing validator is still edited")
	h.requireInvariants(dave)
}

func TestAPendingCreateBlocksASecondOne(t *testing.T) {
	h := newHarness(t, testParams)
	require.NoError(t, h.stageCreate(dave, sei(5), createArgsFor(dave)))
	other := createArgsFor(dave)
	other.pubkey = common.HexToHash("0x01")
	require.ErrorIs(t, h.stageCreate(dave, sei(5), other), errValidatorExists, "dave's validator exists before its self-delegation")
	require.ErrorIs(t, h.stageCreate(erin, sei(5), createArgsFor(dave)), errPubkeyExists, "so does its key")
	require.NoError(t, h.stageCreate(erin, sei(5), createArgsFor(erin)))
	h.requireInvariants(dave, erin)
}

func TestDelegationsToAValidatorPendingCreationFollowItsSelfDelegation(t *testing.T) {
	h := newHarness(t, testParams)
	require.NoError(t, h.stageCreate(dave, sei(10), createArgsFor(dave)))
	require.ErrorIs(t, h.stageUndelegate(dave, dave, sei(1)), errNoDelegation, "the self-delegation is not in effect")
	require.NoError(t, h.stageDelegate(alice, dave, sei(5)))
	require.NoError(t, h.stageRedelegate(val2, val2, dave, sei(1)), "a redelegation into it waits for the stake to arrive")
	require.Equal(t, []common.Address{dave, alice, val2}, delegatorsOf(queryAll[StagedOperation](h, StagedOperationsMethod, common.Address{})))
	h.requireInvariants(alice, dave)

	h.endEpoch(0)
	h.endEpoch(1)
	require.Empty(t, h.failures)
	require.Equal(t, dec.FromInt(sei(10)), h.shares(dave, dave), "the self-delegation sets the exchange rate")
	require.Equal(t, dec.FromInt(sei(5)), h.shares(alice, dave))
	require.Equal(t, dec.FromInt(sei(1)), h.shares(val2, dave))
	require.Equal(t, sei(16), h.validator(dave).tokens)
	h.requireInvariants(alice, dave)
}

func TestADroppedSelfDelegationIsRefundedAndItsValidatorRemoved(t *testing.T) {
	h := newHarness(t, testParams)
	var hooks hookLog
	h.staking.Hooks = loggingHooks{&hooks}
	require.NoError(t, h.stageCreate(dave, sei(40), createArgsFor(dave)), "40 of 90 meets no cap")
	// The cap the end of epoch 0 adopts refuses the self-delegation when it takes
	// effect at the end of epoch 1.
	h.govern("MaxVotingPower", new(big.Int).Div(dec.One(), big.NewInt(3)))
	hooks = nil

	h.endEpoch(0)
	require.Empty(t, h.failures)
	require.Equal(t, []common.Address{val1, val2}, bondedOperators(must(EpochValidators(h.state))), "the snapshot leaves out the self-delegation that will be dropped")

	h.endEpoch(1)
	require.Len(t, h.failures, 1)
	require.ErrorIs(t, h.failures[0], precompiles.ErrDegraded)
	require.ErrorIs(t, h.failures[0], errExceedMaxVotingPower)
	require.Equal(t, sei(40), h.state.GetBalance(dave), "dave's self-delegation comes back")
	h.requireRemoved(dave)
	require.Equal(t, hookLog{"AfterValidatorRemoved " + dave.Hex()}, hooks)
	require.Equal(t, []validatorPower{{val1, 30}, {val2, 20}}, h.lastValidators())
	h.requireInvariants(dave)

	require.NoError(t, h.stageCreate(dave, sei(20), createArgsFor(dave)), "dave and its key are free again")
	h.requireInvariants(dave)
}

func TestADroppedSelfDelegationKeepsAValidatorOthersDelegateTo(t *testing.T) {
	h := newHarness(t, testParams)
	require.NoError(t, h.stageCreate(dave, sei(40), createArgsFor(dave)))
	require.NoError(t, h.stageDelegate(alice, dave, sei(5)))
	h.govern("MaxVotingPower", new(big.Int).Div(dec.One(), big.NewInt(3)))
	h.endEpoch(0)
	h.endEpoch(1)
	require.Len(t, h.failures, 1)
	require.ErrorIs(t, h.failures[0], errExceedMaxVotingPower)
	require.Equal(t, sei(40), h.state.GetBalance(dave))
	v := h.validator(dave)
	require.Equal(t, sei(5), v.tokens, "alice's delegation takes effect without the self-delegation")
	_, found := h.store().delegation(dave, dave)
	require.False(t, found)
	require.Equal(t, dec.FromInt(sei(5)), h.shares(alice, dave))
	h.requireInvariants(alice, dave)
}

// fillPowerIndex creates validators self-delegating 2 SEI each until the power
// index is full once their self-delegations take effect, ends the epochs that
// apply them, and returns their operators in address order. The last of them is
// the last ranked validator.
func (h *harness) fillPowerIndex() []common.Address {
	n := maxRankedValidators - uint64(len(h.powerIndex()))
	ops := make([]common.Address, 0, n)
	for i := range n {
		op := common.BigToAddress(new(big.Int).SetUint64(0x10000 + i))
		ops = append(ops, op)
		require.NoError(h.t, h.stageCreate(op, sei(2), createArgsFor(op)))
	}
	h.endTwoEpochs()
	require.Len(h.t, h.powerIndex(), int(maxRankedValidators))
	require.Equal(h.t, ops[len(ops)-1], h.powerIndex()[maxRankedValidators-1])
	return ops
}

// endTwoEpochs ends the epoch in progress and the next, so that what was staged
// before takes effect, requiring no failures.
func (h *harness) endTwoEpochs() {
	h.endCurrentEpoch()
	require.Empty(h.t, h.failures)
	h.endCurrentEpoch()
	require.Empty(h.t, h.failures)
}

func TestAFullPowerIndexRanksOnlyAValidatorThatOutranksItsLast(t *testing.T) {
	h := newHarness(t, testParams)
	ops := h.fillPowerIndex()
	last := ops[len(ops)-1]
	require.NoError(t, h.stageCreate(dave, sei(2), createArgsFor(dave)), "a full power index refuses no validator")
	require.NoError(t, h.stageCreate(erin, sei(3), createArgsFor(erin)))
	h.endTwoEpochs()

	index := h.powerIndex()
	require.Len(t, index, int(maxRankedValidators))
	require.Contains(t, index, erin, "erin outranks the last ranked validator and takes its place")
	require.NotContains(t, index, last)
	require.False(t, h.validator(last).ranked)
	require.Equal(t, sei(2), h.validator(last).tokens, "the validator that leaves the index keeps its stake")
	require.NotContains(t, index, dave, "dave ties the last ranked validators on power and loses on address")
	require.Equal(t, sei(2), h.validator(dave).tokens)
	require.Equal(t, statusUnbonded, h.validator(dave).status)
	h.requireInvariants(append(ops, dave, erin)...)

	require.NoError(t, h.stageUndelegate(last, last, sei(2)))
	h.endTwoEpochs()
	h.requireRemoved(last)
	require.Len(t, h.powerIndex(), int(maxRankedValidators), "removing an unranked validator leaves the index as it was")
	h.requireInvariants(append(ops, dave, erin)...)
}

func TestAnUnrankedValidatorIsRankedOnceItsStakeOutranksTheLast(t *testing.T) {
	h := newHarness(t, testParams)
	ops := h.fillPowerIndex()
	require.NoError(t, h.stageCreate(dave, sei(2), createArgsFor(dave)))
	h.endTwoEpochs()
	require.False(t, h.validator(dave).ranked)

	require.NoError(t, h.stageDelegate(alice, dave, sei(1)))
	h.endTwoEpochs()
	require.True(t, h.validator(dave).ranked)
	require.Contains(t, h.powerIndex(), dave)
	require.False(t, h.validator(ops[len(ops)-1]).ranked, "dave takes the last ranked validator's place")
	h.requireInvariants(append(ops, alice, dave)...)
}

func TestABondedValidatorThatLeavesTheIndexBeginsUnbonding(t *testing.T) {
	h := newHarness(t, testParams)
	ops := h.fillPowerIndex()
	require.NoError(t, h.stageUndelegate(val2, val2, sei(19)))
	require.NoError(t, h.stageCreate(erin, sei(3), createArgsFor(erin)))
	h.endTwoEpochs()

	v := h.validator(val2)
	require.False(t, v.ranked, "val2 falls to last place, which erin takes")
	require.Equal(t, statusUnbonding, v.status)
	require.Equal(t, []validatorPower{{val1, 30}, {val3, 10}}, h.lastValidators())
	h.requireInvariants(append(ops, erin)...)
}

func TestRedelegateWhenUnbondEvictsDestinationFromPowerIndex(t *testing.T) {
	for _, tc := range []struct {
		name           string
		amount         *big.Int
		wantDaveRanked bool
		wantLastRanked bool
	}{
		{name: "power changes", amount: sei(1), wantDaveRanked: false, wantLastRanked: true},
		{name: "power unchanged", amount: new(big.Int).Set(weiPerUsei), wantDaveRanked: true, wantLastRanked: false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newHarness(t, testParams)
			ops := h.fillPowerIndex()
			last := ops[len(ops)-1]
			require.NoError(t, h.stageCreate(dave, sei(2), createArgsFor(dave)))
			h.endTwoEpochs()
			require.False(t, h.validator(dave).ranked)

			// Lower last's stake to 1 usei (zero consensus power) while keeping it ranked.
			require.NoError(t, h.stageUndelegate(last, last, new(big.Int).Sub(sei(2), weiPerUsei)))
			h.endTwoEpochs()
			require.True(t, h.validator(last).ranked)
			require.Equal(t, last, h.powerIndex()[maxRankedValidators-1])

			// Redelegating from unranked dave to ranked last causes unbond(dave) to
			// rank dave and evict last from the power index before delegate(last) runs.
			require.NoError(t, h.stageRedelegate(dave, dave, last, tc.amount))
			h.endTwoEpochs()

			require.Equal(t, new(big.Int).Sub(sei(2), tc.amount), h.validator(dave).tokens)
			require.Equal(t, new(big.Int).Add(weiPerUsei, tc.amount), h.validator(last).tokens)
			require.Equal(t, tc.wantDaveRanked, h.validator(dave).ranked)
			require.Equal(t, tc.wantLastRanked, h.validator(last).ranked)
			h.requireInvariants(append(ops, dave)...)
		})
	}
}

func TestAFailingCreateHookFailsTheCall(t *testing.T) {
	h := newHarness(t, testParams)
	errHook := errors.New("hook failed")
	h.staking.Hooks = failingHook{afterValidatorCreated: errHook}
	require.ErrorIs(t, h.stageCreate(dave, sei(5), createArgsFor(dave)), errHook)
	h.requireRemoved(dave)
	h.requireInvariants(dave)
}

func TestEditValidatorReplacesTheDescriptionAtOnce(t *testing.T) {
	h := newHarness(t, testParams)
	require.NoError(t, h.stageCreate(dave, sei(10), createArgsFor(dave)))
	var hooks hookLog
	h.staking.Hooks = loggingHooks{&hooks}
	edit := Description{Moniker: "renamed", Identity: doNotModify, SecurityContact: doNotModify, Details: doNotModify}
	require.NoError(t, h.edit(dave, edit, keepCommissionRate, new(big.Int)))

	got := h.validatorRecord(dave)
	require.Equal(t, Description{
		Moniker:         "renamed",
		Identity:        testDescription.Identity,
		SecurityContact: testDescription.SecurityContact,
		Details:         testDescription.Details,
	}, got.Description, "a field that is not "+doNotModify+" replaces the stored one, even when empty")
	require.Equal(t, percent(10), got.CommissionRate)
	require.Equal(t, sei(1), got.MinSelfDelegation)
	require.Empty(t, hooks, "only a commission change calls BeforeValidatorModified")

	log := h.state.logs[len(h.state.logs)-1]
	require.Equal(t, []common.Hash{ABI.Events[ValidatorEditedEvent].ID, addressTopic(dave)}, log.Topics)
	data, err := ABI.Events[ValidatorEditedEvent].Inputs.NonIndexed().Unpack(log.Data)
	require.NoError(t, err)
	require.Equal(t, []interface{}{"renamed", percent(10), false, unpackedZero, uint64(0), sei(1)}, data)

	require.NoError(t, h.edit(dave, keepDescription, keepCommissionRate, new(big.Int)))
	require.Equal(t, got, h.validatorRecord(dave), "keeping every field changes nothing")
	data, err = ABI.Events[ValidatorEditedEvent].Inputs.NonIndexed().Unpack(h.state.logs[len(h.state.logs)-1].Data)
	require.NoError(t, err)
	require.Equal(t, []interface{}{"renamed", percent(10), false, unpackedZero, uint64(0), sei(1)}, data,
		"the event carries the moniker the validator has, not "+doNotModify)
	h.requireInvariants(dave)
}

func TestEditValidatorChangesTheCommissionRateAtTheEndOfTheNextEpoch(t *testing.T) {
	h := newHarness(t, testParams)
	created := h.time
	require.NoError(t, h.stageCreate(dave, sei(10), createArgsFor(dave)))
	var hooks hookLog
	h.staking.Hooks = loggingHooks{&hooks}

	require.ErrorIs(t, h.edit(dave, keepDescription, percent(11), new(big.Int)), errCommissionUpdateTime, "the rate was set at creation")
	h.time += day - second
	require.ErrorIs(t, h.edit(dave, keepDescription, percent(11), new(big.Int)), errCommissionUpdateTime)
	h.time += second
	work := h.store().stagedWork()
	require.NoError(t, h.edit(dave, keepDescription, percent(11), new(big.Int)))
	require.Equal(t, work+1, h.store().stagedWork(), "a rate change is one unit of staged work")
	epoch := h.store().currentEpoch()

	got := h.validatorRecord(dave)
	require.Equal(t, percent(10), got.CommissionRate, "the rate in effect stands")
	require.Equal(t, created, got.CommissionUpdateTime)
	require.True(t, got.CommissionRatePending)
	require.Equal(t, percent(11), got.PendingCommissionRate)
	require.Equal(t, epoch+1, got.PendingCommissionEpoch, "it takes effect at the end of the epoch after this one")
	require.Empty(t, hooks, "BeforeValidatorModified runs when the rate changes")
	data, err := ABI.Events[ValidatorEditedEvent].Inputs.NonIndexed().Unpack(h.state.logs[len(h.state.logs)-1].Data)
	require.NoError(t, err)
	require.Equal(t, []interface{}{testDescription.Moniker, percent(10), true, percent(11), epoch + 1, sei(1)}, data)

	require.ErrorIs(t, h.edit(dave, keepDescription, percent(10), new(big.Int)), errCommissionChangePending, "a second change waits for the first to take effect")
	require.NoError(t, h.edit(dave, Description{Moniker: "renamed", Identity: doNotModify, Website: doNotModify, SecurityContact: doNotModify, Details: doNotModify},
		keepCommissionRate, new(big.Int)), "a description edit takes effect at once while a rate change is pending")
	got = h.validatorRecord(dave)
	require.Equal(t, "renamed", got.Description.Moniker)
	require.Equal(t, percent(11), got.PendingCommissionRate)
	h.requireInvariants(dave)

	h.endBlock()
	require.Equal(t, percent(10), h.validatorRecord(dave).CommissionRate, "a block that closes no epoch leaves the change pending")
	h.endEpoch(epoch)
	require.Empty(t, h.failures)
	got = h.validatorRecord(dave)
	require.Equal(t, percent(10), got.CommissionRate, "the end of the epoch it was made in leaves it pending, so that epoch's rewards see the rate in effect")
	require.True(t, got.CommissionRatePending)
	require.Empty(t, hooks)
	require.ErrorIs(t, h.edit(dave, keepDescription, percent(10), new(big.Int)), errCommissionChangePending, "it stays pending through the next epoch")
	h.requireInvariants(dave)
	h.endBlock()
	require.Equal(t, percent(10), h.validatorRecord(dave).CommissionRate, "the next epoch's blocks, and its rewards, see the rate in effect")

	closed := h.time
	h.endEpoch(epoch + 1)
	require.Empty(t, h.failures)
	got = h.validatorRecord(dave)
	require.Equal(t, percent(11), got.CommissionRate, "the change takes effect at the end of the epoch after the one it was made in")
	require.Equal(t, closed, got.CommissionUpdateTime, "the update time is when the rate took effect")
	require.False(t, got.CommissionRatePending)
	require.Zero(t, got.PendingCommissionRate.Sign())
	require.Zero(t, got.PendingCommissionEpoch)
	require.Equal(t, hookLog{
		"BeforeValidatorModified " + dave.Hex(),
		"BeforeDelegationCreated " + dave.Hex() + " " + dave.Hex(),
		"AfterDelegationModified " + dave.Hex() + " " + dave.Hex(),
	}, hooks, "the rate changes before the staged operations due at the same end, here dave's self-delegation")
	h.requireInvariants(dave)

	h.time = closed + day - second
	require.ErrorIs(t, h.edit(dave, keepDescription, percent(12), new(big.Int)), errCommissionUpdateTime, "a day is counted from when the rate took effect")
	h.time += second
	require.ErrorIs(t, h.edit(dave, keepDescription, percent(21), new(big.Int)), errCommissionGTMaxRate)
	require.ErrorIs(t, h.edit(dave, keepDescription, percent(13), new(big.Int)), errCommissionGTMaxChangeRate, "a rise of 2% over the rate in effect")
	require.NoError(t, h.edit(dave, keepDescription, percent(12), new(big.Int)))
	h.endCurrentEpoch()
	h.endCurrentEpoch()
	require.Equal(t, percent(12), h.validatorRecord(dave).CommissionRate)
	h.time += day
	require.NoError(t, h.edit(dave, keepDescription, new(big.Int), new(big.Int)), "a fall is not bounded by the max change rate")
	h.endCurrentEpoch()
	h.endCurrentEpoch()
	require.Zero(t, h.validatorRecord(dave).CommissionRate.Sign())

	require.ErrorIs(t, h.edit(val1, keepDescription, percent(1), new(big.Int)), errCommissionGTMaxRate, "a genesis validator's max rate is zero")
	h.requireInvariants(dave)
}

func TestRemovingAValidatorClearsItsPendingCommissionRate(t *testing.T) {
	h := newHarness(t, testParams)
	require.NoError(t, h.stageCreate(dave, sei(10), createArgsFor(dave)))
	h.time += day
	require.NoError(t, h.edit(dave, keepDescription, percent(11), new(big.Int)))
	s := h.store()
	require.NoError(t, h.staking.removeValidator(h.block(), s, dave, h.validator(dave)))
	_, ok := s.pendingCommission(dave)
	require.False(t, ok)
	require.Zero(t, s.pendingCommissionSet().Len())
}

func TestAFailingBeforeValidatorModifiedFailsTheBlockThatChangesTheRate(t *testing.T) {
	h := newHarness(t, testParams)
	require.NoError(t, h.stageCreate(dave, sei(10), createArgsFor(dave)))
	h.time += day
	errHook := errors.New("hook failed")
	h.staking.Hooks = failingHook{beforeValidatorModified: errHook}
	require.NoError(t, h.edit(dave, keepDescription, percent(11), new(big.Int)), "the call does not run the hook")
	h.endCurrentEpoch()

	block := h.block()
	block.ClosingEpoch = utils.Some(h.store().currentEpoch())
	_, err := h.staking.EndBlock(block, h.state)
	require.ErrorIs(t, err, errHook)
}

func TestEditValidatorRaisesTheMinimumSelfDelegation(t *testing.T) {
	h := newHarness(t, testParams)
	require.NoError(t, h.stageCreate(dave, sei(10), createArgsFor(dave)))
	require.ErrorIs(t, h.edit(dave, keepDescription, keepCommissionRate, sei(2)), errSelfDelegationBelowMinimum, "it holds no tokens yet")
	h.endEpoch(0)
	h.endEpoch(1)

	require.ErrorIs(t, h.edit(dave, keepDescription, keepCommissionRate, sei(1)), errMinSelfDelegationDecreased, "the minimum stays")
	require.ErrorIs(t, h.edit(dave, keepDescription, keepCommissionRate, new(big.Int).Sub(sei(1), weiPerUsei)), errMinSelfDelegationDecreased)
	require.ErrorIs(t, h.edit(dave, keepDescription, keepCommissionRate, new(big.Int).Add(sei(10), weiPerUsei)), errSelfDelegationBelowMinimum)
	require.NoError(t, h.edit(dave, keepDescription, keepCommissionRate, sei(10)), "as much as its tokens")
	require.Equal(t, sei(10), h.validator(dave).minSelfDelegation)

	require.NoError(t, h.delegate(alice, dave, sei(5)))
	require.NoError(t, h.edit(dave, keepDescription, keepCommissionRate, sei(15)), "its tokens count every delegator's stake, as x/staking's do")
	require.NoError(t, h.edit(dave, keepDescription, keepCommissionRate, new(big.Int)), "zero keeps the minimum")
	require.Equal(t, sei(15), h.validatorRecord(dave).MinSelfDelegation)
	h.requireInvariants(alice, dave)
}

func TestANewMinimumSelfDelegationCountsStakeStagedToLeave(t *testing.T) {
	h := newHarness(t, testParams)
	require.NoError(t, h.stageCreate(dave, sei(10), createArgsFor(dave)))
	h.endEpoch(0)
	h.endEpoch(1)
	require.NoError(t, h.stageUndelegate(dave, dave, sei(4)))

	require.NoError(t, h.edit(dave, keepDescription, keepCommissionRate, sei(10)), "its tokens still hold the stake staged to leave")
	require.NoError(t, h.inEffect(nil))
	v := h.validator(dave)
	require.Equal(t, sei(6), v.tokens)
	require.Equal(t, sei(10), v.minSelfDelegation, "nothing enforces the minimum once set")
	require.False(t, v.jailed)
	h.requireInvariants(dave)
}

func TestEditValidatorRejectsBadCalls(t *testing.T) {
	h := newHarness(t, testParams)
	require.NoError(t, h.stageCreate(dave, sei(10), createArgsFor(dave)))
	before := h.validatorRecord(dave)

	require.ErrorIs(t, h.edit(alice, testDescription, keepCommissionRate, new(big.Int)), errNoValidatorFound)
	requireReverts(t, h.edit(dave, Description{}, keepCommissionRate, new(big.Int)), errEmptyDescription)
	requireReverts(t, h.edit(dave, Description{Details: strings.Repeat("x", maxDetailsLength+1)}, keepCommissionRate, new(big.Int)), errDescriptionTooLong)
	requireReverts(t, h.edit(dave, keepDescription, new(big.Int).Add(dec.One(), big.NewInt(1)), new(big.Int)), errCommissionHuge)
	requireReverts(t, h.edit(dave, keepDescription, keepCommissionRate, big.NewInt(1)), errInvalidAmount)
	h.fund(dave, sei(1))
	require.ErrorIs(t, h.call(dave, callOpts{value: sei(1)}, EditValidatorMethod, keepDescription, keepCommissionRate, new(big.Int)), errNonPayable)
	require.ErrorIs(t, h.call(dave, callOpts{readOnly: true}, EditValidatorMethod, keepDescription, keepCommissionRate, new(big.Int)), errStaticCall)
	require.ErrorIs(t, h.call(dave, callOpts{delegateCall: true}, EditValidatorMethod, keepDescription, keepCommissionRate, new(big.Int)), errDelegateCall)

	require.Equal(t, before, h.validatorRecord(dave), "nothing changes")
	h.requireInvariants(dave)
}

func delegatorsOf(ops []StagedOperation) []common.Address {
	out := make([]common.Address, len(ops))
	for i, op := range ops {
		out[i] = op.Delegator
	}
	return out
}

func bondedOperators(set []BondedValidator) []common.Address {
	out := make([]common.Address, len(set))
	for i, v := range set {
		out[i] = v.Operator
	}
	return out
}
