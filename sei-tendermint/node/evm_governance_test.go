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
	"github.com/sei-protocol/sei-chain/sei-tendermint/config"
	"github.com/sei-protocol/sei-chain/sei-tendermint/libs/utils"
	"github.com/sei-protocol/sei-chain/sei-tendermint/libs/utils/require"
	"github.com/sei-protocol/sei-chain/sei-tendermint/types"
)

func TestEVMOnlyCustomPrecompiles(t *testing.T) {
	rng := utils.TestRng()
	first := atypes.GenSecretKey(rng).Public()
	second := atypes.GenSecretKey(rng).Public()
	validators := abevm.CommitteeWeights{first: 1, second: 1}
	fc := &config.AutobahnFileConfig{Validators: []config.AutobahnValidator{
		{ValidatorKey: first, EVMVoter: utils.Some(common.HexToAddress("0xa1"))},
		{ValidatorKey: second, EVMVoter: utils.Some(common.HexToAddress("0xa2"))},
	}}

	none, err := evmOnlyCustomPrecompiles(&config.AutobahnFileConfig{Validators: make([]config.AutobahnValidator, 2)}, validators, nil, nil, nil)
	require.NoError(t, err)
	require.False(t, none.IsPresent(), "no evm_governance, no precompiles")

	fc.EVMGovernance = utils.Some(config.EVMGovernance{Params: config.NewEVMGovernanceParams(gov.DefaultParams())})
	registry, err := evmOnlyCustomPrecompiles(fc, validators, nil, nil, nil)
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
		fc.Validators[i].EVMStake = utils.Some(config.EVMGenesisStake{Operator: operator, SelfDelegation: seiAmount(1), MinSelfDelegation: seiAmount(1)})
		alloc[operator] = evmonly.GenesisAccount{Balance: uint256.MustFromBig(sei(1))}
	}
	fc.EVMStaking = utils.Some(config.EVMStaking{})
	registry, err = evmOnlyCustomPrecompiles(fc, validators, alloc, nil, nil)
	require.NoError(t, err)
	r, ok = registry.Get()
	require.True(t, ok)
	_, ok = r.Get(staking.Address)
	require.True(t, ok)
	require.Equal(t, []common.Address{gov.Address, staking.Address}, r.EndBlockers(), "staking ends each block after gov")
	require.Equal(t, []common.Address{upgrade.Address, staking.Address}, r.BeginBlockers(), "staking begins each block after upgrade")
	_, ok = r.Get(distribution.Address)
	require.False(t, ok, "no evm_distribution, no distribution")

	fc.EVMDistribution = utils.Some(config.EVMDistribution{DAOAddress: common.HexToAddress("0xda0")})
	registry, err = evmOnlyCustomPrecompiles(fc, validators, alloc, nil, nil)
	require.NoError(t, err)
	r, ok = registry.Get()
	require.True(t, ok)
	_, ok = r.Get(distribution.Address)
	require.True(t, ok)
	require.Equal(t, []common.Address{gov.Address, distribution.Address, staking.Address}, r.EndBlockers(), "distribution settles each block before staking ends it")
	require.Equal(t, []common.Address{upgrade.Address, distribution.Address, staking.Address}, r.BeginBlockers(), "distribution writes its genesis before staking writes its own")

	fc.EVMDistribution = utils.Some(config.EVMDistribution{})
	_, err = evmOnlyCustomPrecompiles(fc, validators, alloc, nil, nil)
	require.ErrorContains(t, err, "daoaddress must not be the zero address")

	stakingConfig := fc.EVMStaking
	fc.EVMStaking = utils.None[config.EVMStaking]()
	fc.EVMDistribution = utils.Some(config.EVMDistribution{DAOAddress: common.HexToAddress("0xda0")})
	_, err = evmOnlyCustomPrecompiles(fc, validators, alloc, nil, nil)
	require.ErrorContains(t, err, "evm_distribution needs evm_staking")
	fc.EVMStaking, fc.EVMDistribution = stakingConfig, utils.None[config.EVMDistribution]()

	fc.Validators[1].EVMStake = utils.None[config.EVMGenesisStake]()
	_, err = evmOnlyCustomPrecompiles(fc, validators, alloc, nil, nil)
	require.Error(t, err)

	fc.EVMStaking = utils.None[config.EVMStaking]()
	fc.Validators[1].EVMVoter = utils.None[common.Address]()
	_, err = evmOnlyCustomPrecompiles(fc, validators, alloc, nil, nil)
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
	third := atypes.GenSecretKey(rng).Public()
	firstVoter := common.HexToAddress("0xa1")
	secondVoter := common.HexToAddress("0xa2")
	weights := abevm.CommitteeWeights{second: 9, first: math.MaxInt64 + 1}
	fc := &config.AutobahnFileConfig{Validators: []config.AutobahnValidator{
		{ValidatorKey: first, EVMVoter: utils.Some(firstVoter)},
		{ValidatorKey: second, EVMVoter: utils.Some(secondVoter)},
	}}
	want := gov.GenesisElectorate{
		firstVoter:  new(big.Int).SetUint64(math.MaxInt64 + 1),
		secondVoter: big.NewInt(9),
	}
	electorate, err := evmOnlyGenesisElectorate(fc, weights)
	require.NoError(t, err)
	require.Equal(t, want, electorate)
	slices.Reverse(fc.Validators)
	electorate, err = evmOnlyGenesisElectorate(fc, weights)
	require.NoError(t, err)
	require.Equal(t, want, electorate)
	weights[third] = 1
	_, err = evmOnlyGenesisElectorate(fc, weights)
	require.ErrorContains(t, err, "missing evm_voter")
	delete(weights, third)
	delete(weights, first)
	_, err = evmOnlyGenesisElectorate(fc, weights)
	require.Error(t, err)
}

func TestEVMOnlyStakingGenesis(t *testing.T) {
	rng := utils.TestRng()
	first := atypes.GenSecretKey(rng).Public()
	second := atypes.GenSecretKey(rng).Public()
	third := atypes.GenSecretKey(rng).Public()
	weights := abevm.CommitteeWeights{first: 1, second: 1}
	firstOperator, secondOperator := common.HexToAddress("0xb1"), common.HexToAddress("0xb2")
	staked := func() (*config.AutobahnFileConfig, map[common.Address]evmonly.GenesisAccount) {
		return &config.AutobahnFileConfig{
			Validators: []config.AutobahnValidator{
				{ValidatorKey: first, EVMStake: utils.Some(config.EVMGenesisStake{Operator: firstOperator, SelfDelegation: seiAmount(30), MinSelfDelegation: seiAmount(1)})},
				{ValidatorKey: second, EVMStake: utils.Some(config.EVMGenesisStake{Operator: secondOperator, SelfDelegation: seiAmount(20), MinSelfDelegation: seiAmount(1)})},
			},
			EVMStaking: utils.Some(config.EVMStaking{}),
		}, map[common.Address]evmonly.GenesisAccount{
			firstOperator:  {Balance: uint256.MustFromBig(sei(30))},
			secondOperator: {Balance: uint256.MustFromBig(sei(20))},
		}
	}
	withParams := func(fc *config.AutobahnFileConfig, edit func(*chainparams.Staking)) {
		params := staking.DefaultParams()
		edit(&params)
		fc.EVMStaking = utils.Some(config.EVMStaking{Params: utils.Some(config.NewEVMStakingParams(params))})
	}
	setStake := func(fc *config.AutobahnFileConfig, i int, edit func(*config.EVMGenesisStake)) {
		stake := fc.Validators[i].EVMStake.OrPanic("validator stakes")
		edit(&stake)
		fc.Validators[i].EVMStake = utils.Some(stake)
	}

	none, err := evmOnlyStakingGenesis(&config.AutobahnFileConfig{Validators: []config.AutobahnValidator{{ValidatorKey: first}}}, weights, nil)
	require.NoError(t, err)
	require.False(t, none.IsPresent(), "no evm_staking, no staking genesis")

	fc, alloc := staked()
	genesis, err := evmOnlyStakingGenesis(fc, weights, alloc)
	require.NoError(t, err)
	require.Equal(t, utils.Some(staking.Genesis{Params: staking.DefaultParams(), Validators: []staking.GenesisValidator{
		{Operator: firstOperator, ConsensusPubkey: common.BytesToHash(first.Bytes()), SelfDelegation: sei(30), MinSelfDelegation: sei(1)},
		{Operator: secondOperator, ConsensusPubkey: common.BytesToHash(second.Bytes()), SelfDelegation: sei(20), MinSelfDelegation: sei(1)},
	}}), genesis, "each validator stakes under its validator_key, in config order, at the default params")

	fc, alloc = staked()
	withParams(fc, func(p *chainparams.Staking) { p.UnbondingTime, p.MaxValidators = uint64(time.Hour), 2 })
	genesis, err = evmOnlyStakingGenesis(fc, weights, alloc)
	require.NoError(t, err, "an alloc that pays every self-delegation")
	require.Equal(t, uint64(time.Hour), genesis.OrPanic("evm_staking is set").Params.UnbondingTime)

	for name, tc := range map[string]struct {
		edit func(*config.AutobahnFileConfig, *map[common.Address]evmonly.GenesisAccount)
		want string
	}{
		"missing stake": {func(fc *config.AutobahnFileConfig, _ *map[common.Address]evmonly.GenesisAccount) {
			fc.Validators[1].EVMStake = utils.None[config.EVMGenesisStake]()
		}, "missing evm_stake"},
		"validator not in genesis committee": {func(fc *config.AutobahnFileConfig, _ *map[common.Address]evmonly.GenesisAccount) {
			fc.Validators[1].ValidatorKey = third
		}, "not in genesis committee"},
		"genesis validator missing from autobahn config": {func(fc *config.AutobahnFileConfig, _ *map[common.Address]evmonly.GenesisAccount) {
			fc.Validators = fc.Validators[:1]
		}, "missing evm_stake"},
		"shared operator": {func(fc *config.AutobahnFileConfig, _ *map[common.Address]evmonly.GenesisAccount) {
			setStake(fc, 1, func(s *config.EVMGenesisStake) { s.Operator = firstOperator })
		}, "validator already exists for this operator"},
		"shared validator key": {func(fc *config.AutobahnFileConfig, _ *map[common.Address]evmonly.GenesisAccount) {
			fc.Validators[1].ValidatorKey = first
		}, "validator already exists for this consensus key"},
		"no consensus power": {func(fc *config.AutobahnFileConfig, _ *map[common.Address]evmonly.GenesisAccount) {
			setStake(fc, 1, func(s *config.EVMGenesisStake) {
				s.SelfDelegation, s.MinSelfDelegation = hexutil.U256(*uint256.NewInt(1e12)), hexutil.U256(*uint256.NewInt(1e12))
			})
		}, "worth no consensus power"},
		"more validators than bond": {func(fc *config.AutobahnFileConfig, _ *map[common.Address]evmonly.GenesisAccount) {
			withParams(fc, func(p *chainparams.Staking) { p.MaxValidators = 1 })
		}, "more genesis validators than max_validators bonds"},
		"alloc short of a self-delegation": {func(_ *config.AutobahnFileConfig, alloc *map[common.Address]evmonly.GenesisAccount) {
			*alloc = map[common.Address]evmonly.GenesisAccount{
				firstOperator:  {Balance: uint256.MustFromBig(sei(30))},
				secondOperator: {Balance: uint256.MustFromBig(new(big.Int).Sub(sei(20), big.NewInt(1)))},
			}
		}, "less than its self_delegation"},
		"operator missing from alloc": {func(_ *config.AutobahnFileConfig, alloc *map[common.Address]evmonly.GenesisAccount) {
			*alloc = map[common.Address]evmonly.GenesisAccount{firstOperator: {Balance: uint256.MustFromBig(sei(30))}}
		}, "less than its self_delegation"},
	} {
		t.Run(name, func(t *testing.T) {
			fc, alloc := staked()
			tc.edit(fc, &alloc)
			_, err := evmOnlyStakingGenesis(fc, weights, alloc)
			require.ErrorContains(t, err, tc.want)
		})
	}
}

func TestEVMOnlyDistributionGenesis(t *testing.T) {
	dao := common.HexToAddress("0xda0")
	year := func(y int) time.Time { return time.Date(y, 1, 1, 0, 0, 0, 0, time.UTC) }
	distributed := func(schedule ...config.EVMReleasePeriod) *config.AutobahnFileConfig {
		return &config.AutobahnFileConfig{
			EVMStaking:      utils.Some(config.EVMStaking{}),
			EVMDistribution: utils.Some(config.EVMDistribution{DAOAddress: dao, TokenReleaseSchedule: schedule}),
		}
	}

	none, err := evmOnlyDistributionGenesis(&config.AutobahnFileConfig{EVMStaking: utils.Some(config.EVMStaking{})})
	require.NoError(t, err)
	require.False(t, none.IsPresent(), "no evm_distribution, no distribution genesis")

	genesis, err := evmOnlyDistributionGenesis(distributed(
		config.EVMReleasePeriod{StartTime: year(2025), EndTime: year(2026), Amount: seiAmount(100)},
		config.EVMReleasePeriod{StartTime: year(2026), EndTime: year(2027), Amount: seiAmount(50)},
	))
	require.NoError(t, err)
	require.Equal(t, utils.Some(distribution.Genesis{
		Params: chainparams.Distribution{WithdrawAddrEnabled: true, DAOAddress: dao},
		ReleaseSchedule: []distribution.ReleasePeriod{
			{StartTime: uint64(year(2025).UnixNano()), EndTime: uint64(year(2026).UnixNano()), Amount: sei(100)},
			{StartTime: uint64(year(2026).UnixNano()), EndTime: uint64(year(2027).UnixNano()), Amount: sei(50)},
		},
	}), genesis, "each period in Unix nanoseconds and wei, in config order")

	for name, tc := range map[string]struct {
		fc   *config.AutobahnFileConfig
		want string
	}{
		"without staking": {&config.AutobahnFileConfig{EVMDistribution: utils.Some(config.EVMDistribution{DAOAddress: dao})}, "evm_distribution needs evm_staking"},
		"period ending as it starts": {distributed(
			config.EVMReleasePeriod{StartTime: year(2025), EndTime: year(2025), Amount: seiAmount(1)},
		), "period 0 ends at or before it starts"},
		"overlapping periods": {distributed(
			config.EVMReleasePeriod{StartTime: year(2025), EndTime: year(2027), Amount: seiAmount(1)},
			config.EVMReleasePeriod{StartTime: year(2026), EndTime: year(2028), Amount: seiAmount(1)},
		), "period 1 starts before period 0 ends"},
		"period before 1970": {distributed(
			config.EVMReleasePeriod{StartTime: year(1969), EndTime: year(2025), Amount: seiAmount(1)},
		), "token_release_schedule[0]: start_time"},
	} {
		t.Run(name, func(t *testing.T) {
			_, err := evmOnlyDistributionGenesis(tc.fc)
			require.ErrorContains(t, err, tc.want)
		})
	}
}
