package producer

import (
	"context"
	"errors"
	"fmt"
	"testing"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core"
	"github.com/holiman/uint256"

	abevm "github.com/sei-protocol/sei-chain/sei-tendermint/autobahn/evm"
	"github.com/sei-protocol/sei-chain/sei-tendermint/autobahn/types"
	"github.com/sei-protocol/sei-chain/sei-tendermint/libs/utils"
	"github.com/sei-protocol/sei-chain/sei-tendermint/libs/utils/require"
	"github.com/sei-protocol/sei-chain/sei-tendermint/libs/utils/scope"
)

// insertWant inserts tx and fails unless the result matches want, nil meaning success.
func (env *testEnv) insertWant(ctx context.Context, tx *txSpec, want error) error {
	err := env.state.InsertTx(ctx, env.parseTx(tx.encode()))
	if (want == nil && err != nil) || (want != nil && !errors.Is(err, want)) {
		return fmt.Errorf("InsertTx(nonce %d from %s): got %v, want %v", tx.Nonce, tx.Address, err, want)
	}
	return nil
}

// A sender that moves its whole balance away cannot queue transactions behind it that the
// balance only covered before the move.
func TestInsertTx_RefusesTxsTheSenderCannotPayForTogether(t *testing.T) {
	ctx := t.Context()
	rng := utils.TestRng()
	app := newTestApp()
	env := newTestEnvWithParams(t, rng, app.Cfg(), app, executingParams())
	require.NoError(t, scope.Run(ctx, func(ctx context.Context, s scope.Scope) error {
		s.SpawnBg(func() error { return env.Run(ctx) })
		mp, err := env.waitForMempool(ctx)
		if err != nil {
			return err
		}

		addr, nonce := app.NewAccount(rng)
		large := env.genTxSpec(rng, addr, nonce+1)
		large.GasWanted, large.GasPrice = 900_000, 1
		balance := large.GasWanted * large.GasPrice
		app.SetBalance(addr, balance)
		drain := env.genTxSpec(rng, addr, nonce)
		drain.GasWanted, drain.GasPrice = 21_000, 1
		drain.Value = balance - drain.GasWanted*drain.GasPrice

		env.pauseExecution()
		if err := env.insertWant(ctx, drain, nil); err != nil {
			return err
		}
		if err := env.insertWant(ctx, large, core.ErrInsufficientFunds); err != nil {
			return err
		}
		// Once the transfer is pruned, its cost is in the balance CheckTx reads, so the mempool no
		// longer counts it. The test app does not debit balances, so the large tx now fits.
		env.resumeExecution()
		if err := waitUntilPruned(ctx, mp, env.parseTx(drain.encode()).EvmTx()); err != nil {
			return err
		}
		return env.insertWant(ctx, large, nil)
	}))
}

// readHookApp is a testApp that runs afterRead once each CheckTx has read the sender's state, before
// the mempool acts on what it read.
type readHookApp struct {
	*testApp
	afterRead func() error
}

func (a *readHookApp) CheckTx(tx abevm.EvmTx) (abevm.CheckTxResp, error) {
	resp, err := a.testApp.CheckTx(tx)
	if err != nil {
		return resp, err
	}
	return resp, a.afterRead()
}

// A transaction checked while a block that moves its sender's whole balance away commits is judged
// against the state before that block or the state after it, never the balance of one and the nonce
// of the other.
func TestInsertTx_ChecksNonceAndBalanceInOneState(t *testing.T) {
	ctx := t.Context()
	rng := utils.TestRng()
	base := newTestApp()
	addr, nonce := base.NewAccount(rng)
	app := &readHookApp{testApp: base, afterRead: func() error {
		base.SetNonce(addr, nonce+1)
		base.SetBalance(addr, 0)
		return nil
	}}
	env := newTestEnvWithParams(t, rng, base.Cfg(), app, executingParams())
	require.NoError(t, scope.Run(ctx, func(ctx context.Context, s scope.Scope) error {
		s.SpawnBg(func() error { return env.Run(ctx) })
		if _, err := env.waitForMempool(ctx); err != nil {
			return err
		}

		large := env.genTxSpec(rng, addr, nonce+1)
		large.GasWanted, large.GasPrice = 900_000, 1
		base.SetBalance(addr, large.GasWanted*large.GasPrice)
		// Before the block, the balance covers the transaction but its nonce is not the next one.
		if err := env.insertWant(ctx, large, errNonceTooHigh); err != nil {
			return err
		}
		// After it, the nonce is the next one but the balance no longer covers the transaction.
		return env.insertWant(ctx, large, core.ErrInsufficientFunds)
	}))
}

// A transaction pruned while CheckTx reads its sender's state still holds its nonce against another
// transaction at that nonce.
func TestInsertTx_HoldsTheNonceOfATxPrunedDuringCheckTx(t *testing.T) {
	ctx := t.Context()
	rng := utils.TestRng()
	base := newTestApp()
	app := &readHookApp{testApp: base, afterRead: func() error { return nil }}
	env := newTestEnvWithParams(t, rng, base.Cfg(), app, executingParams())
	require.NoError(t, scope.Run(ctx, func(ctx context.Context, s scope.Scope) error {
		s.SpawnBg(func() error { return env.Run(ctx) })
		mp, err := env.waitForMempool(ctx)
		if err != nil {
			return err
		}

		addr, nonce := base.NewAccount(rng)
		first := env.genTxSpec(rng, addr, nonce)
		other := env.genTxSpec(rng, addr, nonce)
		// other is priced to replace first, so only first's pruning refuses it.
		first.GasPrice, other.GasPrice = 1, 2

		env.pauseExecution()
		if err := env.insertWant(ctx, first, nil); err != nil {
			return err
		}
		app.afterRead = func() error {
			env.resumeExecution()
			return waitUntilPruned(ctx, mp, env.parseTx(first.encode()).EvmTx())
		}
		return env.insertWant(ctx, other, errNonceTooLow)
	}))
}

// A transaction and the one that replaces it are both in lane blocks and either may execute, so the
// sender's later transactions must fit beside the costlier of the two.
func TestInsertTx_CountsTheCostlierOfAReplacedTx(t *testing.T) {
	ctx := t.Context()
	rng := utils.TestRng()
	app := newTestApp()
	env := newTestEnvWithParams(t, rng, app.Cfg(), app, executingParams())
	require.NoError(t, scope.Run(ctx, func(ctx context.Context, s scope.Scope) error {
		s.SpawnBg(func() error { return env.Run(ctx) })
		if _, err := env.waitForMempool(ctx); err != nil {
			return err
		}

		addr, nonce := app.NewAccount(rng)
		spec := func(nonce, gasPrice, value uint64) *txSpec {
			tx := env.genTxSpec(rng, addr, nonce)
			tx.GasWanted, tx.GasPrice, tx.Value = 21_000, gasPrice, value
			return tx
		}
		original := spec(nonce, 1, 100_000) // costs 121,000
		replacement := spec(nonce, 2, 0)    // costs 42,000
		app.SetBalance(addr, 121_000+50_000)

		env.pauseExecution()
		if err := env.insertWant(ctx, original, nil); err != nil {
			return err
		}
		if err := env.insertWant(ctx, replacement, nil); err != nil {
			return err
		}
		// Raising the cost at the nonce beyond the balance is refused.
		if err := env.insertWant(ctx, spec(nonce, 10, 0), core.ErrInsufficientFunds); err != nil {
			return err
		}
		// The replacement alone leaves room for this one, but the original does not.
		if err := env.insertWant(ctx, spec(nonce+1, 1, 100_000), core.ErrInsufficientFunds); err != nil {
			return err
		}
		return env.insertWant(ctx, spec(nonce+1, 1, 29_000), nil)
	}))
}

// A transaction pruned while CheckTx reads its sender's state may have executed after the read, so
// it still counts against the balance CheckTx read.
func TestInsertTx_CountsATxPrunedDuringCheckTx(t *testing.T) {
	ctx := t.Context()
	rng := utils.TestRng()
	base := newTestApp()
	app := &readHookApp{testApp: base, afterRead: func() error { return nil }}
	env := newTestEnvWithParams(t, rng, base.Cfg(), app, executingParams())
	require.NoError(t, scope.Run(ctx, func(ctx context.Context, s scope.Scope) error {
		s.SpawnBg(func() error { return env.Run(ctx) })
		mp, err := env.waitForMempool(ctx)
		if err != nil {
			return err
		}

		addr, nonce := base.NewAccount(rng)
		spec := func(nonce uint64) *txSpec {
			tx := env.genTxSpec(rng, addr, nonce)
			tx.GasWanted, tx.GasPrice = 21_000, 1
			return tx
		}
		first, next := spec(nonce), spec(nonce+1)
		// The balance covers either transaction but not both.
		base.SetBalance(addr, 21_000+20_000)

		env.pauseExecution()
		if err := env.insertWant(ctx, first, nil); err != nil {
			return err
		}
		app.afterRead = func() error {
			env.resumeExecution()
			return waitUntilPruned(ctx, mp, env.parseTx(first.encode()).EvmTx())
		}
		return env.insertWant(ctx, next, core.ErrInsufficientFunds)
	}))
}

// A transaction below its sender's committed nonce has executed, so while it waits to be pruned its
// cost is already out of the balance CheckTx reads and does not count again.
func TestInsertTx_DoesNotCountATxBelowTheCommittedNonce(t *testing.T) {
	ctx := t.Context()
	rng := utils.TestRng()
	app := newTestApp()
	env := newTestEnvWithParams(t, rng, app.Cfg(), app, executingParams())
	require.NoError(t, scope.Run(ctx, func(ctx context.Context, s scope.Scope) error {
		s.SpawnBg(func() error { return env.Run(ctx) })
		if _, err := env.waitForMempool(ctx); err != nil {
			return err
		}

		addr, nonce := app.NewAccount(rng)
		spec := func(nonce uint64) *txSpec {
			tx := env.genTxSpec(rng, addr, nonce)
			tx.GasWanted, tx.GasPrice = 21_000, 1
			return tx
		}
		first, next := spec(nonce), spec(nonce+1)
		app.SetBalance(addr, 50_000)

		env.pauseExecution()
		if err := env.insertWant(ctx, first, nil); err != nil {
			return err
		}
		// first executes in the state CheckTx reads, but the mempool has not pruned it yet.
		app.SetNonce(addr, nonce+1)
		app.SetBalance(addr, 50_000-21_000)
		// The balance left covers next, but not next and first again.
		return env.insertWant(ctx, next, nil)
	}))
}

// A sender's pending cost is dropped once it reaches zero, and pruning its remaining free
// transactions leaves it dropped.
func TestPendingCostIsDroppedAtZero(t *testing.T) {
	rng := utils.TestRng()
	addr := common.Address(utils.GenBytes(rng, common.AddressLength))
	pendingCosting := func(cost uint64) *pendingTx {
		return &pendingTx{pendingNonce: pendingNonce{addr: addr}, maxCost: *uint256.NewInt(cost)}
	}
	committee, _ := types.GenCommittee(rng, 1)
	mp := newMempool(types.GenEpochWithCommittee(rng, committee), types.GenLaneID(rng), 0)
	for m := range mp.inner.Lock() {
		free, costly := pendingCosting(0), pendingCosting(5)
		m.addToPendingCosts(free)
		m.addToPendingCosts(costly)
		require.Equal(t, utils.Some(*uint256.NewInt(5)), utils.MapAt(m.pendingCosts, addr))
		m.removeFromPendingCosts(costly)
		require.False(t, utils.MapAt(m.pendingCosts, addr).IsPresent())
		m.removeFromPendingCosts(free)
		require.False(t, utils.MapAt(m.pendingCosts, addr).IsPresent())
	}
}
