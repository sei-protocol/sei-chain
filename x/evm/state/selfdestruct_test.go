package state_test

import (
	"errors"
	"testing"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/tracing"
	"github.com/ethereum/go-ethereum/params"
	"github.com/holiman/uint256"
	sdk "github.com/sei-protocol/sei-chain/sei-cosmos/types"
	banktypes "github.com/sei-protocol/sei-chain/sei-cosmos/x/bank/types"
	testkeeper "github.com/sei-protocol/sei-chain/testutil/keeper"
	"github.com/sei-protocol/sei-chain/x/evm/state"
	"github.com/stretchr/testify/require"
)

// EIP-8246: Finalize clears a self-destructed account's code and leaves its balance in place.
func TestFinalizeKeepsDestructedAccountBalances(t *testing.T) {
	k := &testkeeper.EVMTestApp.EvmKeeper
	baseCtx := testkeeper.EVMTestApp.GetContextForDeliverTx([]byte{}).WithBlockTime(time.Now())

	accts := make([]common.Address, 16)
	residuals := make([]*uint256.Int, len(accts))
	for i := range accts {
		_, accts[i] = testkeeper.MockAddressPair()
	}

	ctx := baseCtx.WithMultiStore(baseCtx.MultiStore().CacheMultiStore()).WithEventManager(sdk.NewEventManager())
	statedb := state.NewDBImpl(ctx, k, false)
	for i, acc := range accts {
		statedb.CreateAccount(acc)
		statedb.SetCode(acc, []byte("code"), tracing.CodeChangeUnspecified)
		require.True(t, statedb.IsNewContract(acc))
		statedb.SelfDestruct(acc)
		residuals[i] = uint256.NewInt(1)
		if i%2 == 1 {
			residuals[i] = uint256.NewInt(999_999_999_999)
		}
		statedb.AddBalance(acc, residuals[i], tracing.BalanceChangeTransfer)
	}
	_, err := statedb.Finalize()
	require.NoError(t, err)

	require.Empty(t, weiSpenders(ctx.EventManager().Events()))
	for i, acc := range accts {
		require.Empty(t, k.GetCode(ctx, acc))
		require.Equal(t, residuals[i].ToBig(), k.GetBalance(ctx, k.GetSeiAddressOrDefault(ctx, acc)))
	}
}

func weiSpenders(events sdk.Events) []string {
	var spenders []string
	for _, e := range events {
		if e.Type != banktypes.EventTypeWeiSpent {
			continue
		}
		for _, attr := range e.Attributes {
			if string(attr.Key) == banktypes.AttributeKeySpender {
				spenders = append(spenders, string(attr.Value))
			}
		}
	}
	return spenders
}

func TestFinaliseClearsDestructedAccountState(t *testing.T) {
	k := &testkeeper.EVMTestApp.EvmKeeper
	baseCtx := testkeeper.EVMTestApp.GetContextForDeliverTx([]byte{}).WithBlockTime(time.Now())
	ctx := baseCtx.WithMultiStore(baseCtx.MultiStore().CacheMultiStore()).WithEventManager(sdk.NewEventManager())
	statedb := state.NewDBImpl(ctx, k, true)

	_, destroyed := testkeeper.MockAddressPair()
	_, reverted := testkeeper.MockAddressPair()
	slot := common.HexToHash("0x01")
	val := common.HexToHash("0xdeadbeef")

	// Create and self-destruct destroyed; create, self-destruct, and revert reverted.
	statedb.CreateAccount(destroyed)
	statedb.SetCode(destroyed, []byte{0x33, 0xff}, tracing.CodeChangeUnspecified)
	statedb.SetState(destroyed, slot, val)
	statedb.SetNonce(destroyed, 1, tracing.NonceChangeUnspecified)
	statedb.SelfDestruct(destroyed)

	statedb.CreateAccount(reverted)
	statedb.SetCode(reverted, []byte{0x60, 0x00}, tracing.CodeChangeUnspecified)
	snap := statedb.Snapshot()
	statedb.SelfDestruct(reverted)
	statedb.RevertToSnapshot(snap)

	statedb.Finalise(params.Rules{})
	statedb.CleanupForTracer()

	require.Empty(t, statedb.GetCode(destroyed))
	require.Zero(t, statedb.GetCodeSize(destroyed))
	require.Equal(t, common.Hash{}, statedb.GetState(destroyed, slot))
	require.Zero(t, statedb.GetNonce(destroyed))

	require.Equal(t, []byte{0x60, 0x00}, statedb.GetCode(reverted))
}

func TestSetTxContextIsolatesCoinbaseBalance(t *testing.T) {
	k := &testkeeper.EVMTestApp.EvmKeeper
	baseCtx := testkeeper.EVMTestApp.GetContextForDeliverTx([]byte{}).WithBlockTime(time.Now())
	ctx := baseCtx.WithMultiStore(baseCtx.MultiStore().CacheMultiStore()).WithEventManager(sdk.NewEventManager())

	feeCollector, err := k.GetFeeCollectorAddress(ctx)
	require.NoError(t, err)

	statedb := state.NewDBImpl(ctx, k, true)
	statedb.SetTxContext(common.HexToHash("0x01"), 0, 1)
	statedb.CleanupForTracer()
	statedb.AddBalance(feeCollector, uint256.NewInt(1_000), tracing.BalanceChangeTransfer)
	require.Equal(t, uint64(1_000), statedb.GetBalance(feeCollector).Uint64())

	// Next tx in the same block must see a fresh temporary coinbase starting at 0
	// and carry the updated tx index on its SDK context for nested CallEVM DBs.
	statedb.SetTxContext(common.HexToHash("0x02"), 1, 2)
	statedb.CleanupForTracer()
	require.Equal(t, 1, statedb.Ctx().TxIndex())
	require.Zero(t, statedb.GetBalance(feeCollector).Uint64())
}

func TestFinaliseClearsTransientAccountMarks(t *testing.T) {
	k := &testkeeper.EVMTestApp.EvmKeeper
	baseCtx := testkeeper.EVMTestApp.GetContextForDeliverTx([]byte{}).WithBlockTime(time.Now())
	ctx := baseCtx.WithMultiStore(baseCtx.MultiStore().CacheMultiStore()).WithEventManager(sdk.NewEventManager())

	statedb := state.NewDBImpl(ctx, k, true)
	_, contract := testkeeper.MockAddressPair()
	code := []byte{0x60, 0x00, 0x33, 0xff}
	slot := common.HexToHash("0x01")
	val := common.HexToHash("0x1234")

	// Tx 0 deploys contract and calls Finalise without CleanupForTracer.
	statedb.CreateAccount(contract)
	statedb.SetCode(contract, code, tracing.CodeChangeUnspecified)
	statedb.SetState(contract, slot, val)
	statedb.SetNonce(contract, 1, tracing.NonceChangeUnspecified)
	statedb.Finalise(params.Rules{})

	require.False(t, statedb.IsNewContract(contract))
	require.False(t, statedb.HasSelfDestructed(contract))

	// Tx 1 executes EIP-6780 SELFDESTRUCT: opSelfdestruct6780 only calls SelfDestruct
	// when IsNewContract(contract) is true, so code/storage/nonce must survive.
	if statedb.IsNewContract(contract) {
		statedb.SelfDestruct(contract)
	}
	statedb.Finalise(params.Rules{})

	require.Equal(t, code, statedb.GetCode(contract))
	require.Equal(t, val, statedb.GetState(contract, slot))
	require.Equal(t, uint64(1), statedb.GetNonce(contract))
}

func TestTracerResetClearsErrors(t *testing.T) {
	k := &testkeeper.EVMTestApp.EvmKeeper
	baseCtx := testkeeper.EVMTestApp.GetContextForDeliverTx([]byte{}).WithBlockTime(time.Now())
	ctx := baseCtx.WithMultiStore(baseCtx.MultiStore().CacheMultiStore()).WithEventManager(sdk.NewEventManager())
	statedb := state.NewDBImpl(ctx, k, true)

	statedb.WithErr(errors.New("tx0 bank error"))
	statedb.SetPrecompileError(errors.New("tx0 precompile error"))
	statedb.Finalise(params.Rules{})

	statedb.CleanupForTracer()
	require.NoError(t, statedb.Err())
	require.NoError(t, statedb.GetPrecompileError())

	// Next tx's self-destruct cleanup must still run after the reset.
	_, destroyed := testkeeper.MockAddressPair()
	statedb.CreateAccount(destroyed)
	statedb.SetCode(destroyed, []byte{0x33, 0xff}, tracing.CodeChangeUnspecified)
	statedb.SelfDestruct(destroyed)
	statedb.Finalise(params.Rules{})
	statedb.CleanupForTracer()

	require.Empty(t, statedb.GetCode(destroyed))
}
