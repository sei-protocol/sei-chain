package params

import (
	"bytes"
	"errors"
	"fmt"
	"math/big"
	"os"
	"reflect"
	"strings"
	"testing"

	"github.com/ethereum/go-ethereum/accounts/abi"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/vm"
	"github.com/stretchr/testify/require"

	"github.com/sei-protocol/sei-chain/giga/evmonly/precompiles"
)

// testGov is x/gov's default params.
var testGov = Gov{
	MaxDepositPeriod:      172_800_000_000_000,
	VotingPeriod:          172_800_000_000_000,
	ExpeditedVotingPeriod: 86_400_000_000_000,
	MinDeposit:            new(big.Int).Mul(big.NewInt(10_000_000), weiPerUsei),
	MinExpeditedDeposit:   new(big.Int).Mul(big.NewInt(20_000_000), weiPerUsei),
	Quorum:                big.NewInt(334_000_000_000_000_000),
	Threshold:             big.NewInt(500_000_000_000_000_000),
	VetoThreshold:         big.NewInt(334_000_000_000_000_000),
	ExpeditedQuorum:       big.NewInt(667_000_000_000_000_000),
	ExpeditedThreshold:    big.NewInt(667_000_000_000_000_000),
}

func newGovState(t *testing.T) *memState {
	require.NoError(t, testGov.Validate())
	state := newMemState()
	require.NoError(t, WriteGov(state, testGov))
	return state
}

func word(v uint64) []byte {
	return common.BigToHash(new(big.Int).SetUint64(v)).Bytes()
}

func call(t *testing.T, state precompiles.State, method string, args ...interface{}) ([]interface{}, error) {
	input, err := ABI.Pack(method, args...)
	require.NoError(t, err)
	out, err := Precompile{}.Run(&precompiles.Context{Address: Address, ReadOnly: true, State: state}, input)
	if errors.Is(err, vm.ErrExecutionReverted) {
		reason, unpackErr := abi.UnpackRevert(out)
		require.NoError(t, unpackErr)
		return nil, fmt.Errorf("%w: %s", err, reason)
	}
	if err != nil {
		return nil, err
	}
	return ABI.Methods[method].Outputs.Unpack(out)
}

// requireReverts checks that err is a revert whose reason carries want's message.
func requireReverts(t *testing.T, err error, want error) {
	t.Helper()
	require.ErrorIs(t, err, vm.ErrExecutionReverted)
	require.ErrorContains(t, err, want.Error())
}

// TestKeys pins the declared params. The flat keys of one V2 key stay adjacent
// and in the V2 struct's field order; a new param goes in its place in that order.
func TestKeys(t *testing.T) {
	require.Equal(t, []Key{
		{"gov", "depositparams.min_deposit", KindCoins, "uint256"},
		{"gov", "depositparams.max_deposit_period", KindDuration, "uint64"},
		{"gov", "depositparams.min_expedited_deposit", KindCoins, "uint256"},
		{"gov", "votingparams.voting_period", KindDuration, "uint64"},
		{"gov", "votingparams.expedited_voting_period", KindDuration, "uint64"},
		{"gov", "tallyparams.quorum", KindDec, "uint256"},
		{"gov", "tallyparams.threshold", KindDec, "uint256"},
		{"gov", "tallyparams.veto_threshold", KindDec, "uint256"},
		{"gov", "tallyparams.expedited_quorum", KindDec, "uint256"},
		{"gov", "tallyparams.expedited_threshold", KindDec, "uint256"},
		{"staking", "UnbondingTime", KindDuration, "uint64"},
		{"staking", "MaxValidators", KindInt, "uint32"},
		{"staking", "MaxEntries", KindInt, "uint32"},
		{"staking", "MaxVotingPower", KindDec, "uint256"},
		{"staking", "MaxVotingPowerEnforcementThreshold", KindInt, "uint256"},
		{"staking", "CreateValidatorEnabled", KindBool, "bool"},
		{"evm", "KeyMaxDynamicBaseFeeUpwardAdjustment", KindDec, "uint256"},
		{"evm", "KeyMaxDynamicBaseFeeDownwardAdjustment", KindDec, "uint256"},
		{"evm", "KeyMinFeePerGas", KindDec, "uint256"},
		{"evm", "KeyBaseFeeLag", KindInt, "uint32"},
		{"distribution", "withdrawaddrenabled", KindBool, "bool"},
		{"distribution", "daoaddress", KindAddress, "address"},
		{"autobahn", "epoch_length", KindInt, "uint64"},
		{"autobahn", "view_timeout", KindDuration, "uint64"},
		{"autobahn", "road_interval", KindDuration, "uint64"},
		{"autobahn", "lane_range_cap", KindInt, "uint64"},
		{"autobahn", "lane_buffer_cap", KindInt, "uint64"},
		{"autobahn", "max_gas", KindInt, "uint64"},
		{"autobahn", "max_gas_wanted", KindInt, "uint64"},
		{"autobahn", "max_txs", KindInt, "uint64"},
	}, Keys())
}

func TestParamReturnsTheStoredValue(t *testing.T) {
	state := newGovState(t)
	out, err := call(t, state, ParamMethod, "gov", "votingparams.voting_period")
	require.NoError(t, err)
	require.Equal(t, word(testGov.VotingPeriod), out[0])

	_, err = call(t, state, ParamMethod, "gov", "votingparams")
	requireReverts(t, err, errUnknownKey)
	_, err = call(t, state, ParamMethod, "baseapp", "TimeoutParams")
	requireReverts(t, err, errUnknownSubspace)
}

func TestApplyWritesEachChange(t *testing.T) {
	state := newGovState(t)
	require.NoError(t, Apply(state, []Change{
		{"gov", "votingparams.voting_period", word(300_000_000_000_000)},
		{"gov", "depositparams.min_deposit", word(5_000_000_000_000)},
	}))
	want := testGov
	want.VotingPeriod = 300_000_000_000_000
	want.MinDeposit = big.NewInt(5_000_000_000_000)
	require.Equal(t, want, ReadGov(state))
}

func TestApplyRejectsAndWritesNothing(t *testing.T) {
	for name, changes := range map[string][]Change{
		"none":                {},
		"undeclared subspace": {{"baseapp", "TimeoutParams", word(1)}},
		"undeclared key":      {{"gov", "voting_period", word(1)}},
		"short value":         {{"gov", "votingparams.voting_period", word(1)[1:]}},
		"duration overflow":   {{"gov", "votingparams.voting_period", common.BigToHash(new(big.Int).Lsh(big.NewInt(1), 64)).Bytes()}},
		"zero voting period":  {{"gov", "votingparams.voting_period", word(0)}},
		"quorum above one":    {{"gov", "tallyparams.quorum", common.BigToHash(new(big.Int).Add(decOne, big.NewInt(1))).Bytes()}},
		"expedited deposit":   {{"gov", "depositparams.min_expedited_deposit", common.BigToHash(testGov.MinDeposit).Bytes()}},
		"partial usei":        {{"gov", "depositparams.min_deposit", word(5_000_000_000_001)}},
		"expedited threshold": {{"gov", "tallyparams.expedited_threshold", word(500_000_000_000_000_000)}},
		"huge deposit":        {{"gov", "depositparams.min_expedited_deposit", common.MaxHash.Bytes()}},
		"valid then invalid": {
			{"gov", "votingparams.voting_period", word(200_000_000_000_000)},
			{"gov", "votingparams.expedited_voting_period", word(200_000_000_000_000)},
		},
	} {
		state := newGovState(t)
		require.Error(t, Apply(state, changes), name)
		require.Equal(t, testGov, ReadGov(state), name)
	}
}

func TestGovUpperBounds(t *testing.T) {
	sei := func(n int64) *big.Int { return new(big.Int).Mul(big.NewInt(n), big.NewInt(1_000_000_000_000_000_000)) }
	ratio := func(v int64) *big.Int { return big.NewInt(v) }
	for name, set := range map[string]func(g *Gov, over bool){
		"voting_period": func(g *Gov, over bool) {
			g.VotingPeriod = MaxVotingPeriod
			if over {
				g.VotingPeriod++
			}
		},
		"min_deposit": func(g *Gov, over bool) {
			g.MinDeposit, g.MinExpeditedDeposit = sei(1_000_000), sei(2_000_000)
			if over {
				g.MinDeposit = new(big.Int).Add(sei(1_000_000), weiPerUsei)
			}
		},
		"quorum": func(g *Gov, over bool) {
			g.Quorum, g.ExpeditedQuorum = ratio(800_000_000_000_000_000), ratio(900_000_000_000_000_000)
			if over {
				g.Quorum = ratio(800_000_000_000_000_001)
			}
		},
		"threshold": func(g *Gov, over bool) {
			g.Threshold, g.ExpeditedThreshold = ratio(800_000_000_000_000_000), ratio(900_000_000_000_000_000)
			if over {
				g.Threshold = ratio(800_000_000_000_000_001)
			}
		},
	} {
		at, over := testGov, testGov
		set(&at, false)
		set(&over, true)
		require.NoError(t, at.Validate(), name)
		require.ErrorContains(t, over.Validate(), name+" must be at most", name)
	}
}

func TestSetLeavesTheRestOfTheSlot(t *testing.T) {
	uint32Kind := valueKind{solType: "uint32", bits: 32}
	ss := &subspace{name: "packed", slot: 99, params: []param{
		{key: "a", kind: uint32Kind, at: member{0, 0}},
		{key: "b", kind: uint32Kind, at: member{0, 4}},
		{key: "c", kind: durationKind, at: member{0, 8}},
		{key: "d", kind: decKind, at: member{1, 0}},
	}, check: func(values) error { return nil }}
	s := newStore(newMemState())
	for i, p := range ss.params {
		ss.set(s, p, big.NewInt(int64(i+1)))
	}
	for i, p := range ss.params {
		before := ss.read(s)
		ss.set(s, p, big.NewInt(int64(100+i)))
		after := ss.read(s)
		for _, q := range ss.params {
			if q.key == p.key {
				require.Equal(t, int64(100+i), after[q.key].Int64(), q.key)
			} else {
				require.Equal(t, before[q.key], after[q.key], "setting %s changed %s", p.key, q.key)
			}
		}
	}
}

func TestEveryGovParamWritesOnlyItself(t *testing.T) {
	for _, p := range govSubspace.params {
		state := newGovState(t)
		before := govSubspace.read(newStore(state))
		govSubspace.set(newStore(state), p, big.NewInt(7))
		after := govSubspace.read(newStore(state))
		for _, q := range govSubspace.params {
			if q.key != p.key {
				require.Equal(t, before[q.key], after[q.key], "setting %s changed %s", p.key, q.key)
			}
		}
	}
}

func TestGovValuesRoundTrip(t *testing.T) {
	v := testGov.values()
	require.Len(t, v, len(govSubspace.params), "values() has one entry per declared gov param")
	for _, p := range govSubspace.params {
		require.Contains(t, v, p.key)
	}
	require.Equal(t, testGov, govFrom(v), "Gov, the table, govFrom and values() agree")
}

func TestWriteGovRejectsAValueThatDoesNotFit(t *testing.T) {
	g := testGov
	g.MinDeposit = new(big.Int).Add(new(big.Int).Lsh(big.NewInt(1), 256), testGov.MinDeposit)
	state := newMemState()
	require.ErrorIs(t, WriteGov(state, g), errInvalidValue)
	require.False(t, HasGov(state), "nothing is written")
}

func TestUnknownNamesAreQuotedAndCapped(t *testing.T) {
	long := strings.Repeat("x", 10_000) + "\n"
	_, err := plan(newGovState(t), []Change{{long, "k", word(1)}})
	require.ErrorIs(t, err, errUnknownSubspace)
	require.Less(t, len(err.Error()), 200)
	_, err = plan(newGovState(t), []Change{{"gov", long, word(1)}})
	require.ErrorIs(t, err, errUnknownKey)
	require.Less(t, len(err.Error()), 200)
	_, err = call(t, newGovState(t), ParamMethod, long, long)
	requireReverts(t, err, errUnknownSubspace)
	require.Less(t, len(err.Error()), 200)
}

func TestApplyChecksTheResultAsAWhole(t *testing.T) {
	state := newGovState(t)
	// Lowering the voting period below the expedited one fails alone and
	// passes with the expedited period lowered too.
	shorter := Change{"gov", "votingparams.voting_period", word(600_000_000_000)}
	require.Error(t, Check(state, []Change{shorter}))
	require.NoError(t, Apply(state, []Change{shorter, {"gov", "votingparams.expedited_voting_period", word(300_000_000_000)}}))
	require.Equal(t, uint64(600_000_000_000), ReadGov(state).VotingPeriod)
}

func TestChangesRejectARepeatedParam(t *testing.T) {
	state := newGovState(t)
	oversized := common.BigToHash(new(big.Int).Lsh(big.NewInt(1), 64)).Bytes()
	for name, changes := range map[string][]Change{
		"same value": {
			{"gov", "votingparams.voting_period", word(200_000_000_000_000)},
			{"gov", "votingparams.voting_period", word(200_000_000_000_000)},
		},
		"apart": {
			{"gov", "votingparams.voting_period", word(200_000_000_000_000)},
			{"gov", "depositparams.min_deposit", word(5_000_000_000_000)},
			{"gov", "votingparams.voting_period", word(300_000_000_000_000)},
		},
	} {
		require.ErrorIs(t, CheckChanges(changes), errRepeatedKey, name)
		require.ErrorIs(t, Apply(state, changes), errRepeatedKey, name)
	}
	supersededOversized := []Change{
		{"gov", "votingparams.voting_period", oversized},
		{"gov", "votingparams.voting_period", word(200_000_000_000_000)},
	}
	require.ErrorIs(t, CheckChanges(supersededOversized), errInvalidValue, "each value fits its type")
	require.ErrorIs(t, Apply(state, supersededOversized), errInvalidValue)
	require.Equal(t, testGov, ReadGov(state))
}

func TestChangesKeepTheVotingPeriodFloor(t *testing.T) {
	state := newGovState(t)
	floor := Change{"gov", "votingparams.voting_period", word(MinChangedVotingPeriod)}
	expedited := Change{"gov", "votingparams.expedited_voting_period", word(MinChangedVotingPeriod / 2)}
	below := Change{"gov", "votingparams.voting_period", word(MinChangedVotingPeriod - 1)}
	require.ErrorIs(t, CheckChanges([]Change{below, expedited}), errInvalidValue)
	require.NoError(t, Apply(state, []Change{floor, expedited}))
	require.Equal(t, MinChangedVotingPeriod, ReadGov(state).VotingPeriod)

	short := testGov
	short.VotingPeriod = 30_000_000_000
	short.ExpeditedVotingPeriod = 15_000_000_000
	require.NoError(t, WriteGov(newMemState(), short), "genesis may set a voting period below the floor")
}

func TestWriteGovRefusesOnceWritten(t *testing.T) {
	state := newGovState(t)
	changed := testGov
	changed.VotingPeriod++
	require.ErrorIs(t, WriteGov(state, changed), errGovWritten)
	require.Equal(t, testGov, ReadGov(state))
}

func TestRunRejectsValueAndDelegateCall(t *testing.T) {
	input, err := ABI.Pack(ParamMethod, "gov", "votingparams.voting_period")
	require.NoError(t, err)
	_, err = Precompile{}.Run(&precompiles.Context{State: newMemState(), ApparentValue: big.NewInt(1)}, input)
	require.ErrorIs(t, err, errNonPayable)
	_, err = Precompile{}.Run(&precompiles.Context{State: newMemState(), DelegateCall: true}, input)
	require.ErrorIs(t, err, errDelegateCall)
	_, err = Precompile{}.Run(&precompiles.Context{State: newMemState()}, []byte{1, 2, 3})
	require.ErrorIs(t, err, errUnknownMethod)
}

func TestRetiredParamsMethodReverts(t *testing.T) {
	method := ABI.Methods["params"]
	input, err := method.Inputs.Pack("gov", "votingparams")
	require.NoError(t, err)
	out, err := Precompile{}.Run(&precompiles.Context{Address: Address, State: newGovState(t)}, append(method.ID, input...))
	require.ErrorIs(t, err, vm.ErrExecutionReverted)
	reason, err := abi.UnpackRevert(out)
	require.NoError(t, err)
	require.Equal(t, retiredMethods["params(string,string)"], reason)
}

func TestEveryMethodIsServedOrRetired(t *testing.T) {
	for name, method := range ABI.Methods {
		require.Equal(t, method.RawName, name, "no overload is renamed by go-ethereum")
		if _, retired := retiredMethods[method.Sig]; retired {
			continue
		}
		args := make([]interface{}, len(method.Inputs))
		for i, in := range method.Inputs {
			args[i] = reflect.New(in.Type.GetType()).Elem().Interface()
		}
		input, err := method.Inputs.Pack(args...)
		require.NoError(t, err, name)
		_, err = Precompile{}.Run(&precompiles.Context{Address: Address, State: newGovState(t)}, append(method.ID, input...))
		require.NotErrorIs(t, err, errUnknownMethod, name)
	}
}

func TestHasGov(t *testing.T) {
	require.False(t, HasGov(newMemState()))
	require.True(t, HasGov(newGovState(t)))
}

func TestABIKeepsV2Methods(t *testing.T) {
	bz, err := os.ReadFile("../../../../precompiles/params/abi.json")
	require.NoError(t, err)
	v2, err := abi.JSON(bytes.NewReader(bz))
	require.NoError(t, err)
	require.NotEmpty(t, v2.Methods)
	for _, m := range v2.Methods {
		require.Contains(t, retiredMethods, m.Sig)
		require.Equal(t, m.ID, ABI.Methods[m.Name].ID, m.Sig)
	}
}

// testStaking is x/staking's default params.
var testStaking = Staking{
	UnbondingTime:                      1_814_400_000_000_000,
	MaxValidators:                      35,
	MaxEntries:                         7,
	MaxVotingPowerRatio:                big.NewInt(200_000_000_000_000_000),
	MaxVotingPowerEnforcementThreshold: big.NewInt(1_000_000),
}

func TestStakingValuesRoundTrip(t *testing.T) {
	v := testStaking.values()
	require.Len(t, v, len(stakingSubspace.params), "values() has one entry per declared staking param")
	for _, p := range stakingSubspace.params {
		require.Contains(t, v, p.key)
	}
	require.Equal(t, testStaking, stakingFrom(v), "Staking, the table, stakingFrom and values() agree")
}

func TestWriteStakingRefusesOnceWritten(t *testing.T) {
	state := newMemState()
	require.False(t, HasStaking(state))
	require.NoError(t, WriteStaking(state, testStaking))
	require.True(t, HasStaking(state))
	require.Equal(t, testStaking, ReadStaking(state))
	require.ErrorIs(t, WriteStaking(state, testStaking), errStakingWritten)
}

func TestStakingBounds(t *testing.T) {
	for name, edit := range map[string]func(*Staking){
		"zero unbonding time":      func(s *Staking) { s.UnbondingTime = 0 },
		"unbonding time too long":  func(s *Staking) { s.UnbondingTime = MaxPeriod + 1 },
		"no validators":            func(s *Staking) { s.MaxValidators = 0 },
		"more than a committee":    func(s *Staking) { s.MaxValidators = MaxBondedValidators + 1 },
		"no entries":               func(s *Staking) { s.MaxEntries = 0 },
		"zero voting power ratio":  func(s *Staking) { s.MaxVotingPowerRatio = new(big.Int) },
		"voting power ratio above": func(s *Staking) { s.MaxVotingPowerRatio = new(big.Int).Add(decOne, big.NewInt(1)) },
	} {
		s := testStaking
		edit(&s)
		require.Error(t, s.Validate(), name)
		state := newMemState()
		require.Error(t, WriteStaking(state, s), name)
		require.False(t, HasStaking(state), "%s: nothing is written", name)
	}
	s := testStaking
	s.MaxValidators = MaxBondedValidators
	s.MaxVotingPowerRatio = decOne
	s.MaxVotingPowerEnforcementThreshold = new(big.Int)
	require.NoError(t, s.Validate())
}

func TestApplyChangesAStakingParam(t *testing.T) {
	state := newMemState()
	require.NoError(t, WriteStaking(state, testStaking))
	require.NoError(t, Apply(state, []Change{{"staking", "MaxValidators", word(50)}}))
	want := testStaking
	want.MaxValidators = 50
	require.Equal(t, want, ReadStaking(state))
	require.ErrorIs(t, Apply(state, []Change{{"staking", "MaxValidators", word(uint64(MaxBondedValidators) + 1)}}), errInvalidValue)
	require.Equal(t, want, ReadStaking(state), "a change failing the whole-struct check writes nothing")
}

// testDistribution is x/distribution's default withdrawaddrenabled, with a DAO
// address.
var testDistribution = Distribution{
	WithdrawAddrEnabled: true,
	DAOAddress:          common.HexToAddress("0x00000000000000000000000000000000000da0da"),
}

func TestDistributionValuesRoundTrip(t *testing.T) {
	v := testDistribution.values()
	require.Len(t, v, len(distributionSubspace.params), "values() has one entry per declared distribution param")
	for _, p := range distributionSubspace.params {
		require.Contains(t, v, p.key)
	}
	require.Equal(t, testDistribution, distributionFrom(v), "Distribution, the table, distributionFrom and values() agree")
}

func TestWriteDistributionRefusesOnceWritten(t *testing.T) {
	state := newMemState()
	require.False(t, HasDistribution(state))
	require.NoError(t, WriteDistribution(state, testDistribution))
	require.True(t, HasDistribution(state))
	require.Equal(t, testDistribution, ReadDistribution(state))
	require.ErrorIs(t, WriteDistribution(state, testDistribution), errDistributionWritten)
}

func TestDistributionRequiresADAOAddress(t *testing.T) {
	d := testDistribution
	d.DAOAddress = common.Address{}
	require.Error(t, d.Validate())
	state := newMemState()
	require.Error(t, WriteDistribution(state, d))
	require.False(t, HasDistribution(state), "nothing is written")

	d = testDistribution
	d.WithdrawAddrEnabled = false
	require.NoError(t, d.Validate())
}

func TestApplyChangesDistributionParams(t *testing.T) {
	state := newMemState()
	require.NoError(t, WriteDistribution(state, testDistribution))
	dao := common.HexToAddress("0x1111111111111111111111111111111111111111")
	require.NoError(t, Apply(state, []Change{
		{"distribution", "withdrawaddrenabled", word(0)},
		{"distribution", "daoaddress", common.BytesToHash(dao.Bytes()).Bytes()},
	}))
	want := testDistribution
	want.WithdrawAddrEnabled = false
	want.DAOAddress = dao
	require.Equal(t, want, ReadDistribution(state), "the bool and the address share a slot and keep each other")

	require.ErrorIs(t, Apply(state, []Change{{"distribution", "daoaddress", word(0)}}), errInvalidValue)
	require.ErrorIs(t, Apply(state, []Change{{"distribution", "withdrawaddrenabled", word(2)}}), errInvalidValue)
	tooWide := common.BigToHash(new(big.Int).Lsh(big.NewInt(1), 160)).Bytes()
	require.ErrorIs(t, Apply(state, []Change{{"distribution", "daoaddress", tooWide}}), errInvalidValue)
	require.Equal(t, want, ReadDistribution(state), "a rejected change writes nothing")
}

func TestDistributionParamsChangeOnlyOnceWritten(t *testing.T) {
	state := newMemState()
	dao := common.BytesToHash(testDistribution.DAOAddress.Bytes()).Bytes()
	changes := []Change{{"distribution", "daoaddress", dao}}
	require.ErrorIs(t, Check(state, changes), errNotWritten)
	require.ErrorIs(t, Apply(state, changes), errNotWritten)
	require.False(t, HasDistribution(state), "a param change does not write distribution's params first")

	require.NoError(t, WriteDistribution(state, testDistribution))
	require.NoError(t, Apply(state, changes))
}

func TestApplyTurnsCreateValidatorOnAndOff(t *testing.T) {
	state := newMemState()
	require.NoError(t, WriteStaking(state, testStaking))
	require.False(t, ReadStaking(state).CreateValidatorEnabled)

	require.NoError(t, Apply(state, []Change{{"staking", "CreateValidatorEnabled", word(1)}}))
	want := testStaking
	want.CreateValidatorEnabled = true
	require.Equal(t, want, ReadStaking(state))
	out, err := call(t, state, ParamMethod, "staking", "CreateValidatorEnabled")
	require.NoError(t, err)
	require.Equal(t, word(1), out[0])

	require.ErrorIs(t, Apply(state, []Change{{"staking", "CreateValidatorEnabled", word(2)}}), errInvalidValue)
	require.Equal(t, want, ReadStaking(state), "a bool takes only 0 or 1")

	require.NoError(t, Apply(state, []Change{{"staking", "CreateValidatorEnabled", word(0)}}))
	require.Equal(t, testStaking, ReadStaking(state))
}
