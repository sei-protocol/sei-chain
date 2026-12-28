package node

import (
	"math"
	"math/big"
	"slices"
	"testing"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/holiman/uint256"

	"github.com/sei-protocol/sei-chain/giga/evmonly"
	"github.com/sei-protocol/sei-chain/giga/evmonly/precompiles/distribution"
	"github.com/sei-protocol/sei-chain/giga/evmonly/precompiles/gov"
	chainparams "github.com/sei-protocol/sei-chain/giga/evmonly/precompiles/params"
	"github.com/sei-protocol/sei-chain/giga/evmonly/precompiles/staking"
	"github.com/sei-protocol/sei-chain/giga/evmonly/precompiles/upgrade"
	abevm "github.com/sei-protocol/sei-chain/sei-tendermint/autobahn/evm"
	atypes "github.com/sei-protocol/sei-chain/sei-tendermint/autobahn/types"
	"github.com/sei-protocol/sei-chain/sei-tendermint/libs/utils"
	"github.com/sei-protocol/sei-chain/sei-tendermint/libs/utils/require"
	"github.com/sei-protocol/sei-chain/sei-tendermint/types"
)

func TestEVMOnlyCustomPrecompiles(t *testing.T) {
	rng := utils.TestRng()
	first := atypes.GenSecretKey(rng).Public()
	second := atypes.GenSecretKey(rng).Public()
	validators := abevm.CommitteeWeights{first: 1, second: 1}
	params := types.AutobahnParams{Validators: []types.AutobahnGenesisValidator{
		{ValidatorKey: first, EVMVoter: utils.Some(common.HexToAddress("0xa1"))},
		{ValidatorKey: second, EVMVoter: utils.Some(common.HexToAddress("0xa2"))},
	}}
	genDoc := func(p types.AutobahnParams) *types.GenesisDoc {
		return &types.GenesisDoc{Autobahn: utils.Some(p)}
	}

	none, err := evmOnlyCustomPrecompiles(&types.GenesisDoc{}, validators, nil, nil, nil)
	require.NoError(t, err)
	require.False(t, none.IsPresent(), "no evm_governance, no precompiles")

	params.EVMGovernance = utils.Some(types.EVMGovernance{Params: types.NewEVMGovernanceParams(gov.DefaultParams())})
	registry, err := evmOnlyCustomPrecompiles(genDoc(params), validators, nil, nil, nil)
	require.NoError(t, err)
	r, ok := registry.Get()
	require.True(t, ok)
	_, ok = r.Get(gov.Address)
	require.True(t, ok)
	require.Equal(t, []common.Address{gov.Address}, r.EndBlockers())
	require.Equal(t, []common.Address{upgrade.Address}, r.BeginBlockers())

	_, ok = r.Get(staking.Address)
	require.False(t, ok, "no evm_staking, no staking")

	alloc := map[common.Address]evmonly.GenesisAccount{}
	for i, operator := range []common.Address{common.HexToAddress("0xb1"), common.HexToAddress("0xb2")} {
		params.Validators[i].EVMStake = utils.Some(types.EVMGenesisStake{Operator: operator, SelfDelegation: seiAmount(1), MinSelfDelegation: seiAmount(1)})
		alloc[operator] = evmonly.GenesisAccount{Balance: uint256.MustFromBig(sei(1))}
	}
	params.EVMStaking = utils.Some(types.EVMStaking{})
	registry, err = evmOnlyCustomPrecompiles(genDoc(params), validators, alloc, nil, nil)
	require.NoError(t, err)
	r, ok = registry.Get()
	require.True(t, ok)
	_, ok = r.Get(staking.Address)
	require.True(t, ok)
	require.Equal(t, []common.Address{gov.Address, staking.Address}, r.EndBlockers(), "staking ends each block after gov")
	require.Equal(t, []common.Address{upgrade.Address, staking.Address}, r.BeginBlockers(), "staking begins each block after upgrade")
	_, ok = r.Get(distribution.Address)
	require.False(t, ok, "no evm_distribution, no distribution")

	params.EVMDistribution = utils.Some(types.EVMDistribution{DAOAddress: common.HexToAddress("0xda0")})
	registry, err = evmOnlyCustomPrecompiles(genDoc(params), validators, alloc, nil, nil)
	require.NoError(t, err)
	r, ok = registry.Get()
	require.True(t, ok)
	_, ok = r.Get(distribution.Address)
	require.True(t, ok)
	require.Equal(t, []common.Address{gov.Address, distribution.Address, staking.Address}, r.EndBlockers(), "distribution settles each block before staking ends it")
	require.Equal(t, []common.Address{upgrade.Address, distribution.Address, staking.Address}, r.BeginBlockers(), "distribution writes its genesis before staking writes its own")

	params.EVMDistribution = utils.Some(types.EVMDistribution{})
	_, err = evmOnlyCustomPrecompiles(genDoc(params), validators, alloc, nil, nil)
	require.ErrorContains(t, err, "daoaddress must not be the zero address")

	stakingConfig := params.EVMStaking
	params.EVMStaking = utils.None[types.EVMStaking]()
	params.EVMDistribution = utils.Some(types.EVMDistribution{DAOAddress: common.HexToAddress("0xda0")})
	_, err = evmOnlyCustomPrecompiles(genDoc(params), validators, alloc, nil, nil)
	require.ErrorContains(t, err, "evm_distribution needs evm_staking")
	params.EVMStaking, params.EVMDistribution = stakingConfig, utils.None[types.EVMDistribution]()

	params.Validators[1].EVMStake = utils.None[types.EVMGenesisStake]()
	_, err = evmOnlyCustomPrecompiles(genDoc(params), validators, alloc, nil, nil)
	require.Error(t, err)

	params.EVMStaking = utils.None[types.EVMStaking]()
	params.Validators[1].EVMVoter = utils.None[common.Address]()
	_, err = evmOnlyCustomPrecompiles(genDoc(params), validators, alloc, nil, nil)
	require.Error(t, err)
}

func TestEVMOnlyCommitteeWeights(t *testing.T) {
	rng := utils.TestRng()
	first := atypes.GenSecretKey(rng).Public()
	second := atypes.GenSecretKey(rng).Public()
	genDoc := &types.GenesisDoc{Autobahn: utils.Some(types.AutobahnParams{
		Validators: []types.AutobahnGenesisValidator{{ValidatorKey: first}, {ValidatorKey: second}},
	})}
	weights, err := evmOnlyCommitteeWeights(genDoc)
	require.NoError(t, err)
	require.Equal(t, abevm.CommitteeWeights{first: 1, second: 1}, weights)

	_, err = evmOnlyCommitteeWeights(&types.GenesisDoc{})
	require.ErrorContains(t, err, "sets no validators")

	_, err = evmOnlyCommitteeWeights(&types.GenesisDoc{Autobahn: utils.Some(types.AutobahnParams{
		Validators: []types.AutobahnGenesisValidator{{}},
	})})
	require.ErrorContains(t, err, "validator_key must be set")

	_, err = evmOnlyCommitteeWeights(&types.GenesisDoc{Autobahn: utils.Some(types.AutobahnParams{
		Validators: []types.AutobahnGenesisValidator{{ValidatorKey: first}, {ValidatorKey: first}},
	})})
	require.ErrorContains(t, err, "duplicate public key")
}

func TestEVMOnlyGenesisElectorateUsesCommitteeWeights(t *testing.T) {
	rng := utils.TestRng()
	first := atypes.GenSecretKey(rng).Public()
	second := atypes.GenSecretKey(rng).Public()
	firstVoter := common.HexToAddress("0xa1")
	secondVoter := common.HexToAddress("0xa2")
	weights := abevm.CommitteeWeights{second: 9, first: math.MaxInt64 + 1}
	validators := []types.AutobahnGenesisValidator{
		{ValidatorKey: first, EVMVoter: utils.Some(firstVoter)},
		{ValidatorKey: second, EVMVoter: utils.Some(secondVoter)},
	}
	genDoc := func() *types.GenesisDoc {
		return &types.GenesisDoc{Autobahn: utils.Some(types.AutobahnParams{Validators: validators})}
	}
	want := gov.GenesisElectorate{
		firstVoter:  new(big.Int).SetUint64(math.MaxInt64 + 1),
		secondVoter: big.NewInt(9),
	}
	electorate, err := evmOnlyGenesisElectorate(genDoc(), weights)
	require.NoError(t, err)
	require.Equal(t, want, electorate)
	slices.Reverse(validators)
	electorate, err = evmOnlyGenesisElectorate(genDoc(), weights)
	require.NoError(t, err)
	require.Equal(t, want, electorate)
	delete(weights, first)
	_, err = evmOnlyGenesisElectorate(genDoc(), weights)
	require.Error(t, err)
}

func TestEVMOnlyStakingGenesis(t *testing.T) {
	rng := utils.TestRng()
	first := atypes.GenSecretKey(rng).Public()
	second := atypes.GenSecretKey(rng).Public()
	firstOperator, secondOperator := common.HexToAddress("0xb1"), common.HexToAddress("0xb2")
	staked := func() (*types.AutobahnParams, map[common.Address]evmonly.GenesisAccount) {
		return &types.AutobahnParams{
			Validators: []types.AutobahnGenesisValidator{
				{ValidatorKey: first, EVMStake: utils.Some(types.EVMGenesisStake{Operator: firstOperator, SelfDelegation: seiAmount(30), MinSelfDelegation: seiAmount(1)})},
				{ValidatorKey: second, EVMStake: utils.Some(types.EVMGenesisStake{Operator: secondOperator, SelfDelegation: seiAmount(20), MinSelfDelegation: seiAmount(1)})},
			},
			EVMStaking: utils.Some(types.EVMStaking{}),
		}, map[common.Address]evmonly.GenesisAccount{
			firstOperator:  {Balance: uint256.MustFromBig(sei(30))},
			secondOperator: {Balance: uint256.MustFromBig(sei(20))},
		}
	}
	withParams := func(p *types.AutobahnParams, edit func(*chainparams.Staking)) {
		params := staking.DefaultParams()
		edit(&params)
		p.EVMStaking = utils.Some(types.EVMStaking{Params: utils.Some(types.NewEVMStakingParams(params))})
	}
	setStake := func(p *types.AutobahnParams, i int, edit func(*types.EVMGenesisStake)) {
		stake := p.Validators[i].EVMStake.OrPanic("validator stakes")
		edit(&stake)
		p.Validators[i].EVMStake = utils.Some(stake)
	}

	none, err := evmOnlyStakingGenesis(&types.GenesisDoc{Autobahn: utils.Some(types.AutobahnParams{
		Validators: []types.AutobahnGenesisValidator{{ValidatorKey: first}},
	})}, nil)
	require.NoError(t, err)
	require.False(t, none.IsPresent(), "no evm_staking, no staking genesis")

	p, alloc := staked()
	genesis, err := evmOnlyStakingGenesis(&types.GenesisDoc{Autobahn: utils.Some(*p)}, alloc)
	require.NoError(t, err)
	require.Equal(t, utils.Some(staking.Genesis{Params: staking.DefaultParams(), Validators: []staking.GenesisValidator{
		{Operator: firstOperator, ConsensusPubkey: common.BytesToHash(first.Bytes()), SelfDelegation: sei(30), MinSelfDelegation: sei(1)},
		{Operator: secondOperator, ConsensusPubkey: common.BytesToHash(second.Bytes()), SelfDelegation: sei(20), MinSelfDelegation: sei(1)},
	}}), genesis, "each validator stakes under its validator_key, in genesis order, at the default params")

	p, alloc = staked()
	withParams(p, func(sp *chainparams.Staking) { sp.UnbondingTime, sp.MaxValidators = uint64(time.Hour), 2 })
	genesis, err = evmOnlyStakingGenesis(&types.GenesisDoc{Autobahn: utils.Some(*p)}, alloc)
	require.NoError(t, err, "an alloc that pays every self-delegation")
	require.Equal(t, uint64(time.Hour), genesis.OrPanic("evm_staking is set").Params.UnbondingTime)

	for name, tc := range map[string]struct {
		edit func(*types.AutobahnParams, *map[common.Address]evmonly.GenesisAccount)
		want string
	}{
		"missing stake": {func(p *types.AutobahnParams, _ *map[common.Address]evmonly.GenesisAccount) {
			p.Validators[1].EVMStake = utils.None[types.EVMGenesisStake]()
		}, "missing evm_stake"},
		"shared operator": {func(p *types.AutobahnParams, _ *map[common.Address]evmonly.GenesisAccount) {
			setStake(p, 1, func(s *types.EVMGenesisStake) { s.Operator = firstOperator })
		}, "validator already exists for this operator"},
		"shared validator key": {func(p *types.AutobahnParams, _ *map[common.Address]evmonly.GenesisAccount) {
			p.Validators[1].ValidatorKey = first
		}, "validator already exists for this consensus key"},
		"no consensus power": {func(p *types.AutobahnParams, _ *map[common.Address]evmonly.GenesisAccount) {
			setStake(p, 1, func(s *types.EVMGenesisStake) {
				s.SelfDelegation, s.MinSelfDelegation = hexutil.U256(*uint256.NewInt(1e12)), hexutil.U256(*uint256.NewInt(1e12))
			})
		}, "worth no consensus power"},
		"more validators than bond": {func(p *types.AutobahnParams, _ *map[common.Address]evmonly.GenesisAccount) {
			withParams(p, func(sp *chainparams.Staking) { sp.MaxValidators = 1 })
		}, "more genesis validators than max_validators bonds"},
		"alloc short of a self-delegation": {func(_ *types.AutobahnParams, alloc *map[common.Address]evmonly.GenesisAccount) {
			*alloc = map[common.Address]evmonly.GenesisAccount{
				firstOperator:  {Balance: uint256.MustFromBig(sei(30))},
				secondOperator: {Balance: uint256.MustFromBig(new(big.Int).Sub(sei(20), big.NewInt(1)))},
			}
		}, "less than its self_delegation"},
		"operator missing from alloc": {func(_ *types.AutobahnParams, alloc *map[common.Address]evmonly.GenesisAccount) {
			*alloc = map[common.Address]evmonly.GenesisAccount{firstOperator: {Balance: uint256.MustFromBig(sei(30))}}
		}, "less than its self_delegation"},
	} {
		t.Run(name, func(t *testing.T) {
			p, alloc := staked()
			tc.edit(p, &alloc)
			_, err := evmOnlyStakingGenesis(&types.GenesisDoc{Autobahn: utils.Some(*p)}, alloc)
			require.ErrorContains(t, err, tc.want)
		})
	}
}

func TestEVMOnlyDistributionGenesis(t *testing.T) {
	dao := common.HexToAddress("0xda0")
	year := func(y int) time.Time { return time.Date(y, 1, 1, 0, 0, 0, 0, time.UTC) }
	distributed := func(schedule ...types.EVMReleasePeriod) *types.GenesisDoc {
		return &types.GenesisDoc{Autobahn: utils.Some(types.AutobahnParams{
			EVMStaking:      utils.Some(types.EVMStaking{}),
			EVMDistribution: utils.Some(types.EVMDistribution{DAOAddress: dao, TokenReleaseSchedule: schedule}),
		})}
	}

	none, err := evmOnlyDistributionGenesis(&types.GenesisDoc{Autobahn: utils.Some(types.AutobahnParams{
		EVMStaking: utils.Some(types.EVMStaking{}),
	})})
	require.NoError(t, err)
	require.False(t, none.IsPresent(), "no evm_distribution, no distribution genesis")

	genesis, err := evmOnlyDistributionGenesis(distributed(
		types.EVMReleasePeriod{StartTime: year(2025), EndTime: year(2026), Amount: seiAmount(100)},
		types.EVMReleasePeriod{StartTime: year(2026), EndTime: year(2027), Amount: seiAmount(50)},
	))
	require.NoError(t, err)
	require.Equal(t, utils.Some(distribution.Genesis{
		Params: chainparams.Distribution{WithdrawAddrEnabled: true, DAOAddress: dao},
		ReleaseSchedule: []distribution.ReleasePeriod{
			{StartTime: uint64(year(2025).UnixNano()), EndTime: uint64(year(2026).UnixNano()), Amount: sei(100)},
			{StartTime: uint64(year(2026).UnixNano()), EndTime: uint64(year(2027).UnixNano()), Amount: sei(50)},
		},
	}), genesis, "each period in Unix nanoseconds and wei, in genesis order")

	for name, tc := range map[string]struct {
		genDoc *types.GenesisDoc
		want   string
	}{
		"without staking": {&types.GenesisDoc{Autobahn: utils.Some(types.AutobahnParams{
			EVMDistribution: utils.Some(types.EVMDistribution{DAOAddress: dao}),
		})}, "evm_distribution needs evm_staking"},
		"period ending as it starts": {distributed(
			types.EVMReleasePeriod{StartTime: year(2025), EndTime: year(2025), Amount: seiAmount(1)},
		), "period 0 ends at or before it starts"},
		"overlapping periods": {distributed(
			types.EVMReleasePeriod{StartTime: year(2025), EndTime: year(2027), Amount: seiAmount(1)},
			types.EVMReleasePeriod{StartTime: year(2026), EndTime: year(2028), Amount: seiAmount(1)},
		), "period 1 starts before period 0 ends"},
		"period before 1970": {distributed(
			types.EVMReleasePeriod{StartTime: year(1969), EndTime: year(2025), Amount: seiAmount(1)},
		), "token_release_schedule[0]: start_time"},
	} {
		t.Run(name, func(t *testing.T) {
			_, err := evmOnlyDistributionGenesis(tc.genDoc)
			require.ErrorContains(t, err, tc.want)
		})
	}
}
