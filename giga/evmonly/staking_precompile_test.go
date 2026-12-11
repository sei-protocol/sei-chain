package evmonly

// Pins the staking precompile running through the executor on real transactions.

import (
	"crypto/ecdsa"
	"math/big"
	"testing"
	"time"

	atypes "github.com/sei-protocol/sei-chain/sei-tendermint/autobahn/types"

	"github.com/ethereum/go-ethereum/common"
	ethtypes "github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/holiman/uint256"
	"github.com/stretchr/testify/require"

	"github.com/sei-protocol/sei-chain/giga/evmonly/precompiles"
	"github.com/sei-protocol/sei-chain/giga/evmonly/precompiles/staking"
	abevm "github.com/sei-protocol/sei-chain/sei-tendermint/autobahn/evm"
	"github.com/sei-protocol/sei-chain/sei-tendermint/libs/utils"
)

var (
	stakingVal1 = common.HexToAddress("0x0000000000000000000000000000000000000a01")
	stakingVal2 = common.HexToAddress("0x0000000000000000000000000000000000000a02")
)

// seiWei returns n SEI in wei.
func seiWei(n int64) *big.Int {
	return new(big.Int).Mul(big.NewInt(n), big.NewInt(1_000_000_000_000_000_000))
}

// stakingGenesis returns a state with staking's params, unbonding over 100
// seconds, and two genesis validators self-delegating 30 and 20 SEI, bonded by
// a genesis block's EndBlock as x/staking's genesis bonds them.
func stakingGenesis(t *testing.T) *MemoryState {
	state := NewMemoryState()
	params := staking.DefaultParams()
	params.UnbondingTime = uint64(100 * time.Second)
	params.MaxVotingPowerRatio = big.NewInt(1_000_000_000_000_000_000)
	require.NoError(t, staking.SetParams(genesisState{state}, params))
	for i, op := range []common.Address{stakingVal1, stakingVal2} {
		self := seiWei(int64(30 - 10*i))
		state.SetBalance(op, self)
		require.NoError(t, staking.Precompile{}.AddGenesisValidator(precompiles.BlockContext{}, genesisState{state}, staking.GenesisValidator{
			Operator:          op,
			ConsensusPubkey:   common.BytesToHash(op[:]),
			SelfDelegation:    self,
			MinSelfDelegation: seiWei(1),
		}))
	}
	genesis := blockContext(big.NewInt(testChainID))
	genesis.Number, genesis.UnixNano = 0, 0
	result, err := NewExecutor(Config{MinGasPrice: big.NewInt(0), CustomPrecompiles: stakingRegistry()}, WithStore(&readOnlyTestStore{MemoryStore: NewMemoryStore(state)})).
		ExecuteBlock(t.Context(), BlockRequest{Context: genesis})
	require.NoError(t, err)
	state.ApplyChangeSet(result.ChangeSet)
	return state
}

func stakingRegistry() precompiles.Registry {
	return precompiles.NewStaticRegistry(map[common.Address]precompiles.Contract{staking.Address: staking.Precompile{}}, staking.Address)
}

// executeStakingBlock runs txs in block on state, requiring each to succeed with
// a staking event as its last log, applies the result, and moves block on to the next.
func executeStakingBlock(t *testing.T, state *MemoryState, cfg Config, block *BlockContext, closing utils.Option[atypes.EpochIndex], txs ...abevm.RawTx) *BlockResult {
	t.Helper()
	block.ClosingEpoch = closing
	result, err := NewExecutor(cfg, withTestState(state)).ExecuteBlock(t.Context(), BlockRequest{Context: *block, Txs: txs})
	require.NoError(t, err)
	for i, tx := range result.Txs {
		require.NoError(t, tx.Err, "tx %d", i)
		require.Equal(t, uint64(1), tx.Status, "tx %d", i)
		logs := result.Receipts[i].Logs
		require.NotEmpty(t, logs, "tx %d logs", i)
		require.Equal(t, staking.Address, logs[len(logs)-1].Address, "tx %d logs its staking event last", i)
	}
	state.ApplyChangeSet(result.ChangeSet)
	block.Number++
	block.UnixNano += abevm.EvmTimestamp(time.Second)
	return result
}

func TestStakingPrecompileThroughExecutor(t *testing.T) {
	chainID := big.NewInt(testChainID)
	key, err := crypto.HexToECDSA(behaviorAnvilKey0)
	require.NoError(t, err)
	sender := crypto.PubkeyToAddress(key.PublicKey)
	state := stakingGenesis(t)
	state.SetBalance(sender, seiWei(100))

	delegate, err := staking.ABI.Pack(staking.DelegateMethod, stakingVal2)
	require.NoError(t, err)
	undelegate, err := staking.ABI.Pack(staking.UndelegateMethod, stakingVal2, seiWei(4))
	require.NoError(t, err)
	redelegate, err := staking.ABI.Pack(staking.RedelegateMethod, stakingVal2, stakingVal1, seiWei(1))
	require.NoError(t, err)
	to := staking.Address
	cfg := Config{MinGasPrice: big.NewInt(0), CustomPrecompiles: stakingRegistry()}
	block := blockContext(chainID)

	result := executeStakingBlock(t, state, cfg, &block, utils.Some[atypes.EpochIndex](0),
		signLegacyTxWithGasPrice(t, key, chainID, 0, &to, seiWei(10), delegate, 2_000_000, big.NewInt(0)))
	// The delegate carries value, so EIP-7708 logs its transfer ahead of the staking event.
	require.Len(t, result.Receipts[0].Logs, 2)
	require.Equal(t, ethtypes.EthTransferLog(sender, to, uint256.MustFromBig(seiWei(10))).Topics, result.Receipts[0].Logs[0].Topics)
	require.Equal(t, seiWei(90), state.GetBalance(sender))
	require.Zero(t, state.GetBalance(staking.Address).Sign())
	require.Equal(t, seiWei(10), state.GetBalance(staking.StagedEscrow), "staged in epoch 0, the delegation waits for the end of epoch 1")
	executeStakingBlock(t, state, cfg, &block, utils.Some[atypes.EpochIndex](1))
	require.Zero(t, state.GetBalance(staking.StagedEscrow).Sign())
	require.Equal(t, seiWei(60), state.GetBalance(staking.BondedEscrow))

	executeStakingBlock(t, state, cfg, &block, utils.None[atypes.EpochIndex](),
		signLegacyTxWithGasPrice(t, key, chainID, 1, &to, big.NewInt(0), undelegate, 2_000_000, big.NewInt(0)),
		signLegacyTxWithGasPrice(t, key, chainID, 2, &to, big.NewInt(0), redelegate, 2_000_000, big.NewInt(0)))
	executeStakingBlock(t, state, cfg, &block, utils.Some[atypes.EpochIndex](2))
	require.Equal(t, seiWei(60), state.GetBalance(staking.BondedEscrow), "staged in epoch 2, they wait for the end of epoch 3")
	executeStakingBlock(t, state, cfg, &block, utils.Some[atypes.EpochIndex](3))
	require.Equal(t, seiWei(56), state.GetBalance(staking.BondedEscrow), "both validators are bonded")
	require.Equal(t, seiWei(4), state.GetBalance(staking.NotBondedEscrow), "the unbonding entry waits")

	block.UnixNano += abevm.EvmTimestamp(100 * time.Second)
	executeStakingBlock(t, state, cfg, &block, utils.None[atypes.EpochIndex]())
	require.Equal(t, seiWei(94), state.GetBalance(sender), "the unbonding entry is paid")
	require.Zero(t, state.GetBalance(staking.NotBondedEscrow).Sign())
}

func TestStakingPrecompileOCCMatchesSequential(t *testing.T) {
	chainID := big.NewInt(testChainID)
	keys := make([]*ecdsa.PrivateKey, len(anvilKeys))
	nonces := make([]uint64, len(anvilKeys))
	for i, hex := range anvilKeys {
		key, err := crypto.HexToECDSA(hex)
		require.NoError(t, err)
		keys[i] = key
	}
	to := staking.Address
	sign := func(i int, value *big.Int, method string, args ...interface{}) abevm.RawTx {
		data, err := staking.ABI.Pack(method, args...)
		require.NoError(t, err)
		tx := signLegacyTxWithGasPrice(t, keys[i], chainID, nonces[i], &to, value, data, 2_000_000, big.NewInt(0))
		nonces[i]++
		return tx
	}
	var delegations []abevm.RawTx
	for i := range keys {
		delegations = append(delegations, sign(i, seiWei(int64(5+i)), staking.DelegateMethod, []common.Address{stakingVal1, stakingVal2}[i%2]))
	}
	txs := []abevm.RawTx{
		sign(0, nil, staking.UndelegateMethod, stakingVal1, seiWei(2)),
		sign(1, nil, staking.RedelegateMethod, stakingVal2, stakingVal1, seiWei(3)),
		sign(2, nil, staking.RedelegateMethod, stakingVal1, stakingVal2, seiWei(7)),
		sign(3, nil, staking.UndelegateMethod, stakingVal2, seiWei(8)),
		sign(4, seiWei(1), staking.DelegateMethod, stakingVal2),
	}

	// run takes the delegations through the ends of epochs 0 and 1, where they
	// take effect, then runs txs with workers.
	run := func(workers int) *BlockResult {
		state := stakingGenesis(t)
		for _, key := range keys {
			state.SetBalance(crypto.PubkeyToAddress(key.PublicKey), seiWei(100))
		}
		block := blockContext(chainID)
		cfg := Config{MinGasPrice: big.NewInt(0), CustomPrecompiles: stakingRegistry()}
		executeStakingBlock(t, state, cfg, &block, utils.Some[atypes.EpochIndex](0), delegations...)
		executeStakingBlock(t, state, cfg, &block, utils.Some[atypes.EpochIndex](1))
		cfg.OCCWorkers = workers
		result, err := NewExecutor(cfg, withTestState(state)).ExecuteBlock(t.Context(), BlockRequest{Context: block, Txs: txs})
		require.NoError(t, err)
		return result
	}
	sequential, occ := run(1), run(4)
	require.True(t, occ.OCCStats.Attempted)
	require.False(t, occ.OCCStats.Fallback, occ.OCCStats.FallbackReason)
	require.Positive(t, occ.OCCStats.RerunCount, "the block's staking txs conflict")
	for i, tx := range sequential.Txs {
		require.Equal(t, uint64(1), tx.Status, "tx %d", i)
	}
	require.Equal(t, sequential.GasUsed, occ.GasUsed)
	require.Equal(t, sequential.Txs, occ.Txs)
	require.Equal(t, sequential.Receipts, occ.Receipts)
	require.Equal(t, sequential.ChangeSet, occ.ChangeSet)
}
