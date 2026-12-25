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

	for _, tc := range []struct {
		name  string
		reset func(*state.DBImpl)
	}{
		{name: "CleanupForTracer", reset: (*state.DBImpl).CleanupForTracer},
		{name: "ResetForTracer", reset: (*state.DBImpl).ResetForTracer},
	} {
		t.Run(tc.name, func(t *testing.T) {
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
			tc.reset(statedb)

			require.Empty(t, statedb.GetCode(destroyed))
			require.Zero(t, statedb.GetCodeSize(destroyed))
			require.Equal(t, common.Hash{}, statedb.GetState(destroyed, slot))
			require.Zero(t, statedb.GetNonce(destroyed))

			require.Equal(t, []byte{0x60, 0x00}, statedb.GetCode(reverted))
		})
	}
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

func TestResetForTracerUpdatesCommittedState(t *testing.T) {
	k := &testkeeper.EVMTestApp.EvmKeeper
	baseCtx := testkeeper.EVMTestApp.GetContextForDeliverTx([]byte{}).WithBlockTime(time.Now())
	ctx := baseCtx.WithMultiStore(baseCtx.MultiStore().CacheMultiStore()).WithEventManager(sdk.NewEventManager())

	_, acc := testkeeper.MockAddressPair()
	slot := common.HexToHash("0x01")
	val1 := common.HexToHash("0x01")
	val2 := common.HexToHash("0x02")

	statedb := state.NewDBImpl(ctx, k, true)
	statedb.CreateAccount(acc)
	statedb.SetState(acc, slot, val1)
	statedb.Finalise(params.Rules{})

	// Simulate parallel block tracer advancing to tx 1 without flushing.
	statedb.ResetForTracer()
	require.Equal(t, val1, statedb.GetCommittedState(acc, slot))
	require.Equal(t, val1, statedb.GetState(acc, slot))

	statedb.SetState(acc, slot, val2)
	require.Equal(t, val1, statedb.GetCommittedState(acc, slot))
	require.Equal(t, val2, statedb.GetState(acc, slot))

	// Reverting to snapshot 0 must restore start-of-tx-1 state (val1), not start-of-block (zero).
	statedb.RevertToSnapshot(0)
	require.Equal(t, val1, statedb.GetState(acc, slot))
}

type embeddedCacheMultiStore = sdk.CacheMultiStore

type freezeTrackingMultiStore struct {
	embeddedCacheMultiStore
	frozen bool
}

func (f *freezeTrackingMultiStore) CacheMultiStore() sdk.CacheMultiStore {
	return &freezeTrackingMultiStore{embeddedCacheMultiStore: f.embeddedCacheMultiStore.CacheMultiStore()}
}

func (f *freezeTrackingMultiStore) Freeze() {
	f.frozen = true
	if inner, ok := f.embeddedCacheMultiStore.(interface{ Freeze() }); ok {
		inner.Freeze()
	}
}

func (f *freezeTrackingMultiStore) Unfreeze() {
	f.frozen = false
	if inner, ok := f.embeddedCacheMultiStore.(interface{ Unfreeze() }); ok {
		inner.Unfreeze()
	}
}

func TestResetForTracerFreezesSupersededLayer(t *testing.T) {
	k := &testkeeper.EVMTestApp.EvmKeeper
	baseCtx := testkeeper.EVMTestApp.GetContextForDeliverTx([]byte{}).WithBlockTime(time.Now())
	rootMS := &freezeTrackingMultiStore{embeddedCacheMultiStore: baseCtx.MultiStore().CacheMultiStore()}
	ctx := baseCtx.WithMultiStore(rootMS).WithEventManager(sdk.NewEventManager())

	statedb := state.NewDBImpl(ctx, k, true)
	tx0Layer, ok := statedb.Ctx().MultiStore().(*freezeTrackingMultiStore)
	require.True(t, ok)
	require.False(t, tx0Layer.frozen)

	statedb.ResetForTracer()
	require.True(t, tx0Layer.frozen, "superseded tx0 layer must be frozen on ResetForTracer")

	tx1Layer, ok := statedb.Ctx().MultiStore().(*freezeTrackingMultiStore)
	require.True(t, ok)
	require.False(t, tx1Layer.frozen)

	// After a top-level revert to snapshot 0, tx0Layer is unfrozen as the active layer;
	// the next ResetForTracer must freeze it again.
	statedb.RevertToSnapshot(0)
	require.False(t, tx0Layer.frozen)
	statedb.ResetForTracer()
	require.True(t, tx0Layer.frozen)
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

	// Tx 0 deploys contract and calls Finalise without ResetForTracer/CleanupForTracer
	// (matching traceBlockParallel's state-advancement loop).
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

	for _, tc := range []struct {
		name  string
		reset func(*state.DBImpl)
	}{
		{name: "CleanupForTracer", reset: (*state.DBImpl).CleanupForTracer},
		{name: "ResetForTracer", reset: (*state.DBImpl).ResetForTracer},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := baseCtx.WithMultiStore(baseCtx.MultiStore().CacheMultiStore()).WithEventManager(sdk.NewEventManager())
			statedb := state.NewDBImpl(ctx, k, true)

			statedb.WithErr(errors.New("tx0 bank error"))
			statedb.SetPrecompileError(errors.New("tx0 precompile error"))
			statedb.Finalise(params.Rules{})

			tc.reset(statedb)
			require.NoError(t, statedb.Err())
			require.NoError(t, statedb.GetPrecompileError())

			// Next tx's self-destruct cleanup must still run after the reset.
			_, destroyed := testkeeper.MockAddressPair()
			statedb.CreateAccount(destroyed)
			statedb.SetCode(destroyed, []byte{0x33, 0xff}, tracing.CodeChangeUnspecified)
			statedb.SelfDestruct(destroyed)
			statedb.Finalise(params.Rules{})
			tc.reset(statedb)

			require.Empty(t, statedb.GetCode(destroyed))
		})
	}
}
