package evmonly

import (
	"crypto/ecdsa"
	"fmt"
	"math/big"
	"testing"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/ethereum/go-ethereum/core/tracing"
	ethtypes "github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/core/vm"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/ethereum/go-ethereum/export"
	"github.com/ethereum/go-ethereum/params"
	"github.com/stretchr/testify/require"

	"github.com/sei-protocol/sei-chain/giga/evmonly/precompiles"
	abevm "github.com/sei-protocol/sei-chain/sei-tendermint/autobahn/evm"
	"github.com/sei-protocol/sei-chain/sei-tendermint/libs/utils"
)

var registeredPrecompileAddress = common.HexToAddress("0x0000000000000000000000000000000000001006")

// echoPrecompile writes its input's first byte into its own storage slot 0 and
// returns the caller address, pinning that a registered Contract actually runs
// (rather than failing closed) and that its writes are visible afterward.
type echoPrecompile struct{}

func (echoPrecompile) RequiredGas([]byte) uint64 { return 1_000 }

func (echoPrecompile) Run(ctx *precompiles.Context, input []byte) ([]byte, error) {
	if len(input) > 0 {
		ctx.State.SetState(ctx.Address, common.Hash{}, common.BytesToHash(input[:1]))
	}
	return ctx.Caller.Bytes(), nil
}

func TestRegisteredCustomPrecompileRuns(t *testing.T) {
	chainID := big.NewInt(testChainID)
	key, err := crypto.HexToECDSA(behaviorAnvilKey0)
	require.NoError(t, err)
	sender := crypto.PubkeyToAddress(key.PublicKey)

	state := NewMemoryState()
	state.SetBalance(sender, big.NewInt(behaviorSenderFunds))
	raw := signLegacyTxWithGasPrice(t, key, chainID, 0, &registeredPrecompileAddress, big.NewInt(0), []byte{0x2a}, 100_000, big.NewInt(1))

	registry := precompiles.NewStaticRegistry(map[common.Address]precompiles.Contract{
		registeredPrecompileAddress: echoPrecompile{},
	})
	result, err := NewExecutor(Config{
		MinGasPrice:       big.NewInt(0),
		CustomPrecompiles: registry,
	}, withTestState(state)).ExecuteBlock(t.Context(), BlockRequest{
		Context: blockContext(chainID),
		Txs:     []abevm.RawTx{raw},
	})
	require.NoError(t, err)
	require.Equal(t, uint64(1), result.Txs[0].Status)
	require.NoError(t, result.Txs[0].Err)
	// Its write sets a new slot, charged at the chain config's SSTORE set cost.
	require.Equal(t, params.TxGas+params.TxDataNonZeroGasEIP2028+1_000+params.ColdSloadCostEIP2929+SstoreSetGas, result.Txs[0].GasUsed)
	state.ApplyChangeSet(result.ChangeSet)
	require.Equal(t, common.BytesToHash([]byte{0x2a}), state.GetState(registeredPrecompileAddress, common.Hash{}))
}

// blockTimeRecorder writes the block time it sees, in Unix nanoseconds, to its storage slot 0.
type blockTimeRecorder struct{}

func (blockTimeRecorder) RequiredGas([]byte) uint64 { return 1_000 }

func (blockTimeRecorder) Run(ctx *precompiles.Context, _ []byte) ([]byte, error) {
	ctx.State.SetState(ctx.Address, common.Hash{}, common.BigToHash(new(big.Int).SetUint64(ctx.Block.Timestamp.UnixNano())))
	return nil, nil
}

func TestRegisteredCustomPrecompileSeesNanosecondBlockTime(t *testing.T) {
	chainID := big.NewInt(testChainID)
	key, err := crypto.HexToECDSA(behaviorAnvilKey0)
	require.NoError(t, err)
	sender := crypto.PubkeyToAddress(key.PublicKey)

	state := NewMemoryState()
	state.SetBalance(sender, big.NewInt(behaviorSenderFunds))
	raw := signLegacyTxWithGasPrice(t, key, chainID, 0, &registeredPrecompileAddress, big.NewInt(0), nil, 100_000, big.NewInt(1))

	block := blockContext(chainID)
	block.Timestamp = 1_700_000_000_123_456_789
	registry := precompiles.NewStaticRegistry(map[common.Address]precompiles.Contract{
		registeredPrecompileAddress: blockTimeRecorder{},
	})
	result, err := NewExecutor(Config{
		MinGasPrice:       big.NewInt(0),
		CustomPrecompiles: registry,
	}, withTestState(state)).ExecuteBlock(t.Context(), BlockRequest{Context: block, Txs: []abevm.RawTx{raw}})
	require.NoError(t, err)
	require.Equal(t, uint64(1), result.Txs[0].Status)
	state.ApplyChangeSet(result.ChangeSet)
	require.Equal(t, big.NewInt(1_700_000_000_123_456_789), state.GetState(registeredPrecompileAddress, common.Hash{}).Big())
}

// blockTimeChecker fails unless the block time it sees, in Unix nanoseconds, is want.
type blockTimeChecker struct{ want abevm.EvmTimestamp }

func (blockTimeChecker) RequiredGas([]byte) uint64 { return 1_000 }

func (c blockTimeChecker) Run(ctx *precompiles.Context, _ []byte) ([]byte, error) {
	if ctx.Block.Timestamp != c.want {
		return nil, fmt.Errorf("block time %d, want %d", ctx.Block.Timestamp, c.want)
	}
	return nil, nil
}

func TestEstimateGasCustomPrecompileSeesNanosecondBlockTime(t *testing.T) {
	chainID := big.NewInt(testChainID)
	sender := testAddress(0xa1)
	state := NewMemoryState()
	state.SetBalance(sender, big.NewInt(behaviorSenderFunds))

	block := blockContext(chainID)
	block.Timestamp = 1_700_000_000_123_456_789
	registry := precompiles.NewStaticRegistry(map[common.Address]precompiles.Contract{
		registeredPrecompileAddress: blockTimeChecker{want: block.Timestamp},
	})
	executor := NewExecutor(Config{MinGasPrice: big.NewInt(0), CustomPrecompiles: registry},
		withTestStores(NewMemoryStore(state), NewMemoryReceiptStore()))

	_, _, err := executor.EstimateGas(t.Context(), block, callMessage(sender, &registeredPrecompileAddress), 0)
	require.NoError(t, err)
}

// A block time override reaches a precompile under eth_call and eth_estimateGas as that whole second,
// in nanoseconds, replacing the block's own sub-second time.
func TestCallOverrideTimeReachesCustomPrecompile(t *testing.T) {
	chainID := big.NewInt(testChainID)
	sender := testAddress(0xa1)
	state := NewMemoryState()
	state.SetBalance(sender, big.NewInt(behaviorSenderFunds))
	store := NewMemoryStore(state)

	block := blockContext(chainID)
	block.Timestamp = 1_700_000_000_123_456_789
	overridden := hexutil.Uint64(1_800_000_000)
	overrides := abevm.CallOverrides{Block: utils.Some(export.BlockOverrides{Time: &overridden})}
	registry := precompiles.NewStaticRegistry(map[common.Address]precompiles.Contract{
		registeredPrecompileAddress: blockTimeChecker{want: abevm.EvmTimestamp(overridden) * abevm.EvmTimestamp(time.Second)},
	})
	executor := NewExecutor(Config{MinGasPrice: big.NewInt(0), CustomPrecompiles: registry},
		withTestStores(store, NewMemoryReceiptStore()))

	t.Run("eth_call", func(t *testing.T) {
		view := store.OpenView()
		defer view.Close()
		result, err := executor.CallAt(t.Context(), view, block, callMessage(sender, &registeredPrecompileAddress), overrides)
		require.NoError(t, err)
		require.NoError(t, result.Err)
	})

	t.Run("eth_estimateGas", func(t *testing.T) {
		view := store.OpenView()
		defer view.Close()
		_, _, err := executor.EstimateGasAt(t.Context(), view, block, callMessage(sender, &registeredPrecompileAddress), 0, overrides)
		require.NoError(t, err)
	})
}

// slotReader reads its storage slots 0 through input[0]-1, then slot 0 again.
type slotReader struct{}

func (slotReader) RequiredGas([]byte) uint64 { return 1_000 }

func (slotReader) Run(ctx *precompiles.Context, input []byte) ([]byte, error) {
	for i := range input[0] {
		ctx.State.GetState(ctx.Address, common.BytesToHash([]byte{i}))
	}
	ctx.State.GetState(ctx.Address, common.Hash{})
	return nil, nil
}

func TestRegisteredCustomPrecompileMetersStorageReads(t *testing.T) {
	chainID := big.NewInt(testChainID)
	key, err := crypto.HexToECDSA(behaviorAnvilKey0)
	require.NoError(t, err)
	registry := precompiles.NewStaticRegistry(map[common.Address]precompiles.Contract{
		registeredPrecompileAddress: slotReader{},
	})
	run := func(slots byte, gasLimit uint64) *TxResult {
		state := NewMemoryState()
		state.SetBalance(crypto.PubkeyToAddress(key.PublicKey), big.NewInt(behaviorSenderFunds))
		raw := signLegacyTxWithGasPrice(t, key, chainID, 0, &registeredPrecompileAddress, big.NewInt(0), []byte{slots}, gasLimit, big.NewInt(1))
		result, err := NewExecutor(Config{
			MinGasPrice:       big.NewInt(0),
			CustomPrecompiles: registry,
		}, withTestState(state)).ExecuteBlock(t.Context(), BlockRequest{
			Context: blockContext(chainID),
			Txs:     []abevm.RawTx{raw},
		})
		require.NoError(t, err)
		return &result.Txs[0]
	}
	base := params.TxGas + params.TxDataNonZeroGasEIP2028 + 1_000

	one := run(1, 100_000)
	require.Equal(t, uint64(1), one.Status)
	require.Equal(t, base+params.ColdSloadCostEIP2929+params.WarmStorageReadCostEIP2929, one.GasUsed, "one cold read, then warm")

	three := run(3, 100_000)
	require.Equal(t, uint64(1), three.Status)
	require.Equal(t, one.GasUsed+2*params.ColdSloadCostEIP2929, three.GasUsed, "each new slot is cold")

	short := run(1, base+params.ColdSloadCostEIP2929)
	require.Equal(t, uint64(0), short.Status, "the warm read is out of gas")
	require.Equal(t, base+params.ColdSloadCostEIP2929, short.GasUsed)
}

// gasRecorder reads storage slot 0 and records the gas Run started with.
type gasRecorder struct{ remaining *uint64 }

func (gasRecorder) RequiredGas([]byte) uint64 { return 1_000 }

func (g gasRecorder) Run(ctx *precompiles.Context, _ []byte) ([]byte, error) {
	*g.remaining = ctx.GasRemaining
	ctx.State.GetState(ctx.Address, common.Hash{})
	return nil, nil
}

func TestRegisteredCustomPrecompileReportsGas(t *testing.T) {
	var remaining uint64
	contract := registeredCustomPrecompile{address: registeredPrecompileAddress, contract: gasRecorder{&remaining}}
	stateDB := newNativeStateDB(NewMemoryState())
	evm := vm.NewEVMWithCustomPrecompiles(EVMBlockContext(blockContext(big.NewInt(testChainID)), stateDB), stateDB, params.AllDevChainProtocolChanges, vm.Config{}, nil)
	stateDB.SetEVM(evm)
	type change struct{ from, to uint64 }
	var changes []change
	hooks := &tracing.Hooks{OnGasChange: func(from, to uint64, _ tracing.GasChangeReason) { changes = append(changes, change{from, to}) }}

	_, left, err := contract.RunAndCalculateGas(evm, common.Address{}, common.Address{}, nil, 10_000, nil, hooks, true, false)
	require.NoError(t, err)
	require.Equal(t, uint64(9_000), remaining, "Run sees the gas left after RequiredGas")
	require.Equal(t, 9_000-params.ColdSloadCostEIP2929, left)
	require.Equal(t, []change{{10_000, 9_000}, {9_000, left}}, changes, "tracers see the storage reads")
}

// gasUser records the block's gas limit and charges its call a thousand gas
// for each unit its input's first byte names.
type gasUser struct{ gasLimit *uint64 }

func (gasUser) RequiredGas([]byte) uint64 { return 1_000 }

func (g gasUser) Run(ctx *precompiles.Context, input []byte) ([]byte, error) {
	*g.gasLimit = ctx.Block.GasLimit
	if !ctx.Gas.UseGas(uint64(input[0]) * 1_000) {
		return nil, vm.ErrOutOfGas
	}
	return nil, nil
}

func TestRegisteredCustomPrecompileChargesTheGasItsContractUses(t *testing.T) {
	var gasLimit uint64
	contract := registeredCustomPrecompile{address: registeredPrecompileAddress, contract: gasUser{&gasLimit}}
	stateDB := newNativeStateDB(NewMemoryState())
	evm := vm.NewEVMWithCustomPrecompiles(EVMBlockContext(blockContext(big.NewInt(testChainID)), stateDB), stateDB, params.AllDevChainProtocolChanges, vm.Config{}, nil)
	stateDB.SetEVM(evm)

	_, left, err := contract.RunAndCalculateGas(evm, common.Address{}, common.Address{}, []byte{5}, 10_000, nil, nil, true, false)
	require.NoError(t, err)
	require.Equal(t, uint64(4_000), left)
	require.NotZero(t, gasLimit)
	require.Equal(t, evm.Context.GasLimit, gasLimit, "Run sees the block's gas limit")

	_, left, err = contract.RunAndCalculateGas(evm, common.Address{}, common.Address{}, []byte{10}, 10_000, nil, nil, true, false)
	require.ErrorIs(t, err, vm.ErrOutOfGas)
	require.Zero(t, left, "a call that cannot pay uses all its gas")
}

func TestRegisteredCustomPrecompileRejectsOversizedInput(t *testing.T) {
	contract := registeredCustomPrecompile{address: registeredPrecompileAddress, contract: echoPrecompile{}}
	stateDB := newNativeStateDB(NewMemoryState())
	evm := vm.NewEVMWithCustomPrecompiles(EVMBlockContext(blockContext(big.NewInt(testChainID)), stateDB), stateDB, params.AllDevChainProtocolChanges, vm.Config{}, nil)
	stateDB.SetEVM(evm)
	input := make([]byte, maxPrecompileInput+1)
	input[0] = 7

	_, left, err := contract.RunAndCalculateGas(evm, common.Address{}, common.Address{}, input, 10_000_000, nil, nil, false, false)
	require.ErrorIs(t, err, errPrecompileInputTooLarge)
	require.Zero(t, left)
	require.Equal(t, common.Hash{}, stateDB.GetState(registeredPrecompileAddress, common.Hash{}), "the contract never runs")

	_, _, err = contract.RunAndCalculateGas(evm, common.Address{}, common.Address{}, input[:maxPrecompileInput], 10_000_000, nil, nil, false, false)
	require.NoError(t, err)
	require.Equal(t, common.BytesToHash([]byte{7}), stateDB.GetState(registeredPrecompileAddress, common.Hash{}))
}

// counterPrecompile adds one to its storage slot 0 on every call.
type counterPrecompile struct{}

func (counterPrecompile) RequiredGas([]byte) uint64 { return 1_000 }

func (counterPrecompile) Run(ctx *precompiles.Context, _ []byte) ([]byte, error) {
	n := ctx.State.GetState(ctx.Address, common.Hash{}).Big()
	ctx.State.SetState(ctx.Address, common.Hash{}, common.BigToHash(n.Add(n, big.NewInt(1))))
	return nil, nil
}

func TestRegisteredCustomPrecompileOCCMatchesSequential(t *testing.T) {
	const senders = 8
	chainID := big.NewInt(testChainID)
	keys := make([]*ecdsa.PrivateKey, senders)
	var txs []abevm.RawTx
	for i := range keys {
		key, err := crypto.GenerateKey()
		require.NoError(t, err)
		keys[i] = key
		txs = append(txs, signLegacyTxWithGasPrice(t, key, chainID, 0, &registeredPrecompileAddress, big.NewInt(0), nil, 100_000, big.NewInt(1)))
	}
	registry := precompiles.NewStaticRegistry(map[common.Address]precompiles.Contract{registeredPrecompileAddress: counterPrecompile{}})
	run := func(workers int) *BlockResult {
		state := NewMemoryState()
		for _, key := range keys {
			state.SetBalance(crypto.PubkeyToAddress(key.PublicKey), big.NewInt(behaviorSenderFunds))
		}
		result, err := NewExecutor(Config{MinGasPrice: big.NewInt(0), OCCWorkers: workers, CustomPrecompiles: registry}, withTestState(state)).
			ExecuteBlock(t.Context(), BlockRequest{Context: blockContext(chainID), Txs: txs})
		require.NoError(t, err)
		return result
	}
	sequential, occ := run(1), run(4)
	require.True(t, occ.OCCStats.Attempted)
	require.False(t, occ.OCCStats.Fallback, occ.OCCStats.FallbackReason)
	require.Positive(t, occ.OCCStats.RerunCount, "every call writes the same slot")
	require.Equal(t, sequential.GasUsed, occ.GasUsed)
	require.Equal(t, sequential.Txs, occ.Txs)
	require.Equal(t, sequential.Receipts, occ.Receipts)
	require.Equal(t, sequential.ChangeSet, occ.ChangeSet)
	state := NewMemoryState()
	state.ApplyChangeSet(occ.ChangeSet)
	require.Equal(t, common.BigToHash(big.NewInt(senders)), state.GetState(registeredPrecompileAddress, common.Hash{}))
}

func TestPrecompileStateMetersStorageWrites(t *testing.T) {
	existing := common.HexToHash("0x01")
	newState := func(gas uint64, metered bool) (*precompileState, *nativeStateDB) {
		source := NewMemoryState()
		source.SetState(registeredPrecompileAddress, existing, common.HexToHash("0x05"))
		db := newNativeStateDB(source)
		return &precompileState{db: db, sstoreSetGas: SstoreSetGas, metered: metered, gas: gas}, db
	}
	one, zero := common.HexToHash("0x01"), common.Hash{}

	s, db := newState(100_000, true)
	s.SetState(registeredPrecompileAddress, zero, one)
	require.Equal(t, 100_000-params.ColdSloadCostEIP2929-SstoreSetGas, s.gas, "cold slot created")
	gas := s.gas
	s.SetState(registeredPrecompileAddress, zero, one)
	require.Equal(t, gas-params.WarmStorageReadCostEIP2929, s.gas, "no-op write")
	gas = s.gas
	s.SetState(registeredPrecompileAddress, zero, zero)
	require.Equal(t, gas-params.WarmStorageReadCostEIP2929, s.gas, "restored to its original")
	require.Equal(t, SstoreSetGas-params.WarmStorageReadCostEIP2929, db.GetRefund())
	require.NoError(t, s.err)

	s, db = newState(100_000, true)
	s.SetState(registeredPrecompileAddress, existing, zero)
	require.Equal(t, 100_000-params.SstoreResetGasEIP2200, s.gas, "cold existing slot cleared")
	require.Equal(t, params.SstoreClearsScheduleRefundEIP3529, db.GetRefund())

	s, db = newState(params.SstoreSentryGasEIP2200, true)
	s.SetState(registeredPrecompileAddress, zero, one)
	require.ErrorIs(t, s.err, errPrecompileSstoreSentry)
	require.Equal(t, zero, db.GetState(registeredPrecompileAddress, zero), "the write is dropped")

	s, db = newState(SstoreSetGas, true)
	s.SetState(registeredPrecompileAddress, zero, one)
	require.ErrorIs(t, s.err, vm.ErrOutOfGas)
	require.Equal(t, zero, db.GetState(registeredPrecompileAddress, zero), "the write is dropped")

	s, db = newState(0, false)
	s.GetState(registeredPrecompileAddress, existing)
	s.SetState(registeredPrecompileAddress, existing, zero)
	require.NoError(t, s.err)
	require.Equal(t, params.ColdSloadCostEIP2929+params.SstoreResetGasEIP2200-params.ColdSloadCostEIP2929, s.spent, "unmetered access is counted")
	require.Zero(t, db.GetRefund(), "unmetered writes earn no refund")
}

func TestPrecompileStateRejectsBalanceOverflow(t *testing.T) {
	source := NewMemoryState()
	maxBalance := new(big.Int).Sub(new(big.Int).Lsh(big.NewInt(1), 256), big.NewInt(1))
	source.SetBalance(registeredPrecompileAddress, maxBalance)
	s := &precompileState{db: newNativeStateDB(source)}
	s.AddBalance(registeredPrecompileAddress, big.NewInt(1))
	require.ErrorIs(t, s.err, errPrecompileBalanceOverflow)
	require.Equal(t, maxBalance, s.GetBalance(registeredPrecompileAddress))
}

func TestPrecompileStateMetersLogs(t *testing.T) {
	log := &ethtypes.Log{Address: registeredPrecompileAddress, Topics: []common.Hash{{1}, {2}}, Data: make([]byte, 10)}
	want := params.LogGas + 2*params.LogTopicGas + 10*params.LogDataGas

	s := &precompileState{db: newNativeStateDB(NewMemoryState()), metered: true, gas: want}
	s.AddLog(log)
	require.NoError(t, s.err)
	require.Zero(t, s.gas)

	db := newNativeStateDB(NewMemoryState())
	s = &precompileState{db: db, metered: true, gas: want - 1}
	s.AddLog(log)
	require.ErrorIs(t, s.err, vm.ErrOutOfGas)
	require.Empty(t, db.logs, "the log is dropped")
}
