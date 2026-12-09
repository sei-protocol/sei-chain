package evmonly

import (
	abevm "github.com/sei-protocol/sei-chain/sei-tendermint/autobahn/evm"

	"context"
	"fmt"
	"math/big"
	"testing"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/stretchr/testify/require"

	gigatypes "github.com/sei-protocol/sei-chain/sei-db/state_db/giga/types"
)

// TestReplayStateAppliesEachPrefixAsTheBlockDid replays every prefix of a block holding a rejected
// transaction and checks the state each leaves, and that the whole block replays to the state its
// execution committed.
func TestReplayStateAppliesEachPrefixAsTheBlockDid(t *testing.T) {
	chainID := big.NewInt(testChainID)
	key, err := crypto.GenerateKey()
	require.NoError(t, err)
	sender := crypto.PubkeyToAddress(key.PublicKey)
	recipient := testAddress(0xb1)
	txs := []abevm.RawTx{
		signLegacyTx(t, key, chainID, 0, &recipient, big.NewInt(5), nil),
		// A spent nonce: the block rejects it, so it changes nothing.
		signLegacyTx(t, key, chainID, 0, &recipient, big.NewInt(9), nil),
		signLegacyTx(t, key, chainID, 1, &recipient, big.NewInt(6), nil),
	}
	newState := func() *MemoryState {
		state := NewMemoryState()
		state.SetBalance(sender, big.NewInt(testFundedBalanceWei))
		return state
	}
	cfg := Config{}

	for _, tc := range []struct {
		name          string
		prefix        int
		wantRecipient uint64
		wantNonce     uint64
	}{
		{name: "no transactions", prefix: 0, wantRecipient: 0, wantNonce: 0},
		{name: "first transaction", prefix: 1, wantRecipient: 5, wantNonce: 1},
		{name: "rejected transaction changes nothing", prefix: 2, wantRecipient: 5, wantNonce: 1},
		{name: "whole block", prefix: 3, wantRecipient: 11, wantNonce: 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			view := NewMemoryStore(newState()).OpenView()
			defer view.Close()

			replayed, err := NewExecutor(cfg).ReplayState(t.Context(), view, BlockRequest{
				Context:    blockContext(chainID),
				Txs:        txs[:tc.prefix],
				TxsOrdered: true,
			})

			require.NoError(t, err)
			require.Equal(t, tc.wantRecipient, replayed.GetBalance(recipient).Uint64())
			require.Equal(t, tc.wantNonce, replayed.GetNonce(sender))
			// The replay stays in memory: the view still holds the state before the block.
			require.Zero(t, view.GetNonce(sender))
		})
	}

	// Executing the block commits what replaying all of it produces.
	state := newState()
	result, err := NewExecutor(cfg, withTestState(state)).ExecuteBlock(t.Context(), BlockRequest{
		Context:    blockContext(chainID),
		Txs:        txs,
		TxsOrdered: true,
	})
	require.NoError(t, err)
	state.ApplyChangeSet(result.ChangeSet)
	require.Equal(t, big.NewInt(11), state.GetBalance(recipient))
	require.Equal(t, uint64(2), state.GetNonce(sender))
}

func TestReplayStateHonorsTxsOrdered(t *testing.T) {
	for _, ordered := range []bool{false, true} {
		t.Run(fmt.Sprintf("ordered=%t", ordered), func(t *testing.T) {
			chainID := big.NewInt(testChainID)
			key, err := crypto.GenerateKey()
			require.NoError(t, err)
			sender := crypto.PubkeyToAddress(key.PublicKey)
			recipient := testAddress(0xb5)
			state := NewMemoryState()
			state.SetBalance(sender, big.NewInt(testFundedBalanceWei))
			state.SetNonce(sender, 7)
			view := NewMemoryStore(state).OpenView()
			defer view.Close()
			req := BlockRequest{
				Context: blockContext(chainID),
				Txs: []abevm.RawTx{
					signLegacyTx(t, key, chainID, 8, &recipient, big.NewInt(6), nil),
					signLegacyTx(t, key, chainID, 7, &recipient, big.NewInt(5), nil),
				},
				TxsOrdered: ordered,
			}
			cfg := Config{}
			replayed, err := NewExecutor(cfg).ReplayState(t.Context(), view, req)
			require.NoError(t, err)
			wantBalance, wantNonce := uint64(11), uint64(9)
			if ordered {
				wantBalance, wantNonce = 5, 8
			}
			require.Equal(t, wantBalance, replayed.GetBalance(recipient).Uint64())
			require.Equal(t, wantNonce, replayed.GetNonce(sender))
			require.Equal(t, uint64(7), view.GetNonce(sender))
			result, err := NewExecutor(cfg, withTestState(state)).ExecuteBlock(t.Context(), req)
			require.NoError(t, err)
			defer result.Release()
			state.ApplyChangeSet(result.ChangeSet)
			require.Equal(t, replayed.GetBalance(recipient).ToBig(), state.GetBalance(recipient))
			require.Equal(t, replayed.GetNonce(sender), state.GetNonce(sender))
		})
	}
}

// TestReplayStateRefusesAnInvalidBlockContext refuses to replay transactions under a block context
// no block could execute at.
func TestReplayStateRefusesAnInvalidBlockContext(t *testing.T) {
	chainID := big.NewInt(testChainID)
	key, err := crypto.GenerateKey()
	require.NoError(t, err)
	recipient := testAddress(0xb2)
	state := NewMemoryState()
	state.SetBalance(crypto.PubkeyToAddress(key.PublicKey), big.NewInt(testFundedBalanceWei))
	view := NewMemoryStore(state).OpenView()
	defer view.Close()
	blockCtx := blockContext(chainID)
	blockCtx.GasLimit = 0

	_, err = NewExecutor(Config{}).ReplayState(t.Context(), view, BlockRequest{
		Context: blockCtx,
		Txs:     []abevm.RawTx{signLegacyTx(t, key, chainID, 0, &recipient, big.NewInt(1), nil)},
	})

	require.ErrorIs(t, err, errInvalidBlockGasLimit)
}

func TestReplayStateRequiresBaseFeeForAnEmptyPrefix(t *testing.T) {
	view := NewMemoryStore(NewMemoryState()).OpenView()
	defer view.Close()
	block := blockContext(big.NewInt(testChainID))
	block.BaseFee = nil

	state, err := NewExecutor(Config{}).ReplayState(t.Context(), view, BlockRequest{Context: block})

	require.ErrorIs(t, err, abevm.ErrMissingBaseFee)
	require.Nil(t, state)
}

// TestReplayStateStopsATransactionWhenCanceled cancels a replay while a transaction whose gas alone
// would never stop it is running, and checks the replay ends with the cancellation.
func TestReplayStateStopsATransactionWhenCanceled(t *testing.T) {
	chainID := big.NewInt(testChainID)
	key, err := crypto.GenerateKey()
	require.NoError(t, err)
	loop := testAddress(0xb3)
	const gas = 1_000_000_000_000
	state := NewMemoryState()
	state.SetBalance(crypto.PubkeyToAddress(key.PublicKey), new(big.Int).Mul(big.NewInt(gas), big.NewInt(testGasPriceWei)))
	state.SetCode(loop, infiniteLoopCode())
	view := NewMemoryStore(state).OpenView()
	defer view.Close()
	blockCtx := blockContext(chainID)
	blockCtx.GasLimit = gas
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	go func() {
		time.Sleep(5 * time.Millisecond)
		cancel()
	}()

	// Pre-Osaka, so the EIP-7825 gas cap does not refuse the transaction.
	cfg := DefaultChainConfig()
	cfg.OsakaTime = nil
	cfg.SeiAmsterdamTime = nil
	_, err = NewExecutor(Config{ChainConfig: cfg}).ReplayState(ctx, view, BlockRequest{
		Context: blockCtx,
		Txs:     []abevm.RawTx{signLegacyTxWithGas(t, key, chainID, 0, &loop, big.NewInt(0), nil, gas)},
	})

	require.ErrorIs(t, err, context.Canceled)
}

// failingReadView is a view whose account and storage reads panic once failing is set, as a read of
// a height pruned under an open view does.
type failingReadView struct {
	gigatypes.StateView
	failing bool
}

func (v *failingReadView) ReadAccount(addr gigatypes.Address) (gigatypes.Account, bool) {
	if v.failing {
		panic("historical read failed")
	}
	return v.StateView.ReadAccount(addr)
}

func (v *failingReadView) GetStorage(addr gigatypes.Address, key gigatypes.Hash) gigatypes.Hash {
	if v.failing {
		panic("historical read failed")
	}
	return v.StateView.GetStorage(addr, key)
}

// TestReplayStateReportsAFailedReadOfTheStateUnderIt fails a read of the replayed state's view after
// the replay, as a trace reading it lazily would meet, and checks the state reports it even once the
// snapshot around the read is reverted.
func TestReplayStateReportsAFailedReadOfTheStateUnderIt(t *testing.T) {
	view := &failingReadView{StateView: NewMemoryStore(NewMemoryState()).OpenView()}
	defer view.Close()
	replayed, err := NewExecutor(Config{}).ReplayState(t.Context(), view, BlockRequest{Context: blockContext(big.NewInt(testChainID))})
	require.NoError(t, err)
	require.NoError(t, replayed.Error())

	view.failing = true
	snapshot := replayed.Snapshot()
	require.Panics(t, func() { replayed.GetBalance(testAddress(0xb4)) })
	replayed.RevertToSnapshot(snapshot)

	require.Error(t, replayed.Error())
}

// TestReplayStateRunsBeginBlockersFirst replays a block whose begin blocker writes state, and checks
// that every prefix, the empty one included, starts from the state the begin blocker left.
func TestReplayStateRunsBeginBlockersFirst(t *testing.T) {
	tx, sender := beginBlockCall(t)
	state := NewMemoryState()
	state.SetBalance(sender, big.NewInt(behaviorSenderFunds))
	cfg := Config{MinGasPrice: big.NewInt(0), CustomPrecompiles: beginBlockRegistry(beginBlockRecorder{})}
	req := BlockRequest{Context: blockContext(big.NewInt(testChainID)), Txs: []abevm.RawTx{tx}}

	view := NewMemoryStore(state).OpenView()
	defer view.Close()
	before, err := NewExecutor(cfg).ReplayState(t.Context(), view, BlockRequest{Context: req.Context})
	require.NoError(t, err)
	require.Equal(t, common.BigToHash(big.NewInt(1)), before.GetState(beginBlockerAddress, begunSlot))
	require.Equal(t, sharedStart, before.GetState(beginBlockerAddress, sharedSlot))
	require.Equal(t, common.Hash{31: 1}, before.GetState(beginBlockerAddress, replaySlot), "the begin blocker runs as a replay")

	after, err := NewExecutor(cfg).ReplayState(t.Context(), view, req)
	require.NoError(t, err)
	require.Equal(t, common.BigToHash(big.NewInt(1)), after.GetState(beginBlockerAddress, sawSlot))
	require.Equal(t, sharedCall, after.GetState(beginBlockerAddress, sharedSlot))
	// The replay stays in memory: the view still holds the state before the block.
	require.Zero(t, view.GetStorage(beginBlockerAddress, begunSlot))
}

// TestReplayStateFailsWhenABeginBlockerFails refuses to replay a block whose begin blocker fails.
func TestReplayStateFailsWhenABeginBlockerFails(t *testing.T) {
	cfg := Config{CustomPrecompiles: beginBlockRegistry(beginBlockRecorder{fail: true})}
	view := NewMemoryStore(NewMemoryState()).OpenView()
	defer view.Close()

	_, err := NewExecutor(cfg).ReplayState(t.Context(), view, BlockRequest{Context: blockContext(big.NewInt(testChainID))})
	require.ErrorIs(t, err, errRefused)
}

// TestViewStateRunsNoBeginBlockers reads a view through an executor with a begin blocker, and checks
// that the state holds what the view does.
func TestViewStateRunsNoBeginBlockers(t *testing.T) {
	cfg := Config{CustomPrecompiles: beginBlockRegistry(beginBlockRecorder{})}
	state := NewMemoryState()
	state.SetState(beginBlockerAddress, sharedSlot, sharedCall)
	view := NewMemoryStore(state).OpenView()
	defer view.Close()

	committed := NewExecutor(cfg).ViewState(view)
	require.Zero(t, committed.GetState(beginBlockerAddress, begunSlot))
	require.Equal(t, sharedCall, committed.GetState(beginBlockerAddress, sharedSlot))
}
