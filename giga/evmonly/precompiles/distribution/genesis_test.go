package distribution

import (
	"math/big"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/sei-protocol/sei-chain/giga/evmonly/precompiles"
	chainparams "github.com/sei-protocol/sei-chain/giga/evmonly/precompiles/params"
	"github.com/sei-protocol/sei-chain/giga/evmonly/precompiles/staking"
	"github.com/sei-protocol/sei-chain/sei-tendermint/libs/utils"
)

func TestWriteGenesisWritesParamsAndStartsMinting(t *testing.T) {
	state := newMemState()
	g := Genesis{Params: testParams, ReleaseSchedule: []ReleasePeriod{period(0, 10*day, 1000)}}
	require.NoError(t, WriteGenesis(state, g, 5*day))
	require.Equal(t, testParams, chainparams.ReadDistribution(state))
	requireMints(t, newStore(state), 6*day, 200, "the period's 1000 is released over the 5 days genesis leaves of it")
	require.Error(t, WriteGenesis(state, g, 5*day), "genesis is written once")
}

func TestWriteGenesisWithoutAScheduleMintsNothing(t *testing.T) {
	state := newMemState()
	require.NoError(t, WriteGenesis(state, Genesis{Params: testParams}, 0))
	require.True(t, chainparams.HasDistribution(state))
	requireMints(t, newStore(state), day, 0, "")
}

func TestWriteGenesisRefusesAnInvalidGenesisWritingNothing(t *testing.T) {
	for name, g := range map[string]Genesis{
		"without a DAO":     {ReleaseSchedule: []ReleasePeriod{period(0, day, 1)}},
		"with a bad period": {Params: testParams, ReleaseSchedule: []ReleasePeriod{period(day, day, 1)}},
	} {
		state := newMemState()
		require.Error(t, WriteGenesis(state, g, 0), name)
		require.False(t, chainparams.HasDistribution(state), name)
		require.Zero(t, newStore(state).Uint256(releaseScheduleBase()).Sign(), name)
	}
	require.ErrorIs(t, Genesis{Params: testParams, ReleaseSchedule: []ReleasePeriod{period(day, day, 1)}}.Validate(), errInvalidSchedule)
}

// TestHooksAndCallsWaitForParams runs staking with distribution's hooks on a
// state without distribution's params: staking works as without them, and
// distribution keeps no records and refuses calls.
func TestHooksAndCallsWaitForParams(t *testing.T) {
	state := newMemState()
	p := staking.Precompile{Hooks: Hooks{}}
	block := precompiles.BlockContext{Number: 1, UnixNano: startTime, GasLimit: 100_000_000, Epoch: utils.Some(uint64(0))}
	require.NoError(t, staking.SetParams(state, testStakingParams))
	state.AddBalance(val1, ether(100))
	require.NoError(t, p.AddGenesisValidator(block, state, staking.GenesisValidator{
		Operator:          val1,
		ConsensusPubkey:   [32]byte{1},
		SelfDelegation:    ether(100),
		MinSelfDelegation: ether(1),
	}))
	failures, err := p.EndBlock(block, state)
	require.NoError(t, err)
	require.Empty(t, failures)

	_, bonded := staking.ReadValidatorStake(state, val1)
	require.True(t, bonded)
	s := newStore(state)
	requireCurrent(t, s, val1, 0, new(big.Int), "the hooks keep no records")
	require.Zero(t, s.startingInfo(val1, val1).stake.Sign(), "nor a starting info for the self-delegation")

	input, err := ABI.Pack(ValidatorOutstandingRewardsMethod, val1)
	require.NoError(t, err)
	_, err = Precompile{}.Run(&precompiles.Context{Address: Address, ReadOnly: true, Block: block, State: state, Logs: state}, input)
	require.ErrorIs(t, err, errNotStarted)
}
