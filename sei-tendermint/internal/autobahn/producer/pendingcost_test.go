package producer

import (
	"context"
	"errors"
	"fmt"
	"testing"

	abapp "github.com/sei-protocol/sei-chain/sei-tendermint/autobahn/app"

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

func (a *readHookApp) CheckTx(tx abevm.EvmTx) (abapp.CheckTxResp, error) {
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

// A replacement that costs more than the transaction it replaces raises its sender's pending cost
// by the difference.
func TestInsertTx_CountsACostlierReplacement(t *testing.T) {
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
		spec := func(nonce, gasPrice uint64) *txSpec {
			tx := env.genTxSpec(rng, addr, nonce)
			tx.GasWanted, tx.GasPrice = 21_000, gasPrice
			return tx
		}
		// The balance covers the replacement or the next transaction, but not both.
		app.SetBalance(addr, 2*21_000+21_000-1)

		env.pauseExecution()
		if err := env.insertWant(ctx, spec(nonce, 1), nil); err != nil {
			return err
		}
		if err := env.insertWant(ctx, spec(nonce, 2), nil); err != nil {
			return err
		}
		return env.insertWant(ctx, spec(nonce+1, 1), core.ErrInsufficientFunds)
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

// A transaction pruned while CheckTx reads its sender's state may have executed after the read, so
// the sender's transactions after it may execute too and still count against that balance.
func TestInsertTx_CountsTheTxsAfterOnePrunedDuringCheckTx(t *testing.T) {
	rng := utils.TestRng()
	base := newTestApp()
	app := &readHookApp{testApp: base, afterRead: func() error { return nil }}
	env := newTestEnv(t, rng, base.Cfg(), app)
	env.pauseExecution()
	require.NoError(t, scope.Run(t.Context(), func(ctx context.Context, s scope.Scope) error {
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
		// The balance covers two of the transactions but not all three.
		base.SetBalance(addr, 3*21_000-1)
		var first types.LaneHeight
		for m := range mp.inner.Lock() {
			first = m.first
		}
		for _, n := range []uint64{nonce, nonce + 1} {
			if err := env.insertWant(ctx, spec(n), nil); err != nil {
				return err
			}
			if err := env.sealPendingBlock(ctx, mp); err != nil {
				return err
			}
		}
		app.afterRead = func() error {
			env.state.pruneMempool(mp, first+1)
			return nil
		}
		return env.insertWant(ctx, spec(nonce+2), core.ErrInsufficientFunds)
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
		mp, err := env.waitForMempool(ctx)
		if err != nil {
			return err
		}

		addr, nonce := app.NewAccount(rng)
		spec := func(nonce uint64) *txSpec {
			tx := env.genTxSpec(rng, addr, nonce)
			tx.GasWanted, tx.GasPrice = 21_000, 1
			return tx
		}
		first, second, third := spec(nonce), spec(nonce+1), spec(nonce+2)
		app.SetBalance(addr, 70_000)

		env.pauseExecution()
		for _, tx := range []*txSpec{first, second} {
			if err := env.insertWant(ctx, tx, nil); err != nil {
				return err
			}
		}
		// first executes in the state CheckTx reads, but the mempool has not pruned it yet.
		app.SetNonce(addr, nonce+1)
		app.SetBalance(addr, 70_000-21_000)
		// The balance left covers second and third, but not those and first again.
		if err := env.insertWant(ctx, third, nil); err != nil {
			return err
		}
		// Only first left the sender's pending range, and its cost left the range's total.
		for m := range mp.inner.Lock() {
			if r := m.pendingRanges[addr]; r.first != nonce+1 {
				return fmt.Errorf("pending range starts at %d, want %d", r.first, nonce+1)
			}
			return checkPendingRanges(m)
		}
		return nil
	}))
}

// Transactions whose nonces were used elsewhere can no longer execute, so once their sender's range
// restarts past them, they do not count against any of its later transactions.
func TestInsertTx_DoesNotCountTxsWhoseNoncesWereUsedElsewhere(t *testing.T) {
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
		spec := func(nonce uint64) *txSpec {
			tx := env.genTxSpec(rng, addr, nonce)
			tx.GasWanted, tx.GasPrice = 21_000, 1
			return tx
		}
		app.SetBalance(addr, 2*21_000)

		env.pauseExecution()
		for _, n := range []uint64{nonce, nonce + 1} {
			if err := env.insertWant(ctx, spec(n), nil); err != nil {
				return err
			}
		}
		// Transactions in other lanes use both nonces and the next one.
		app.SetNonce(addr, nonce+3)
		// The balance covers two more transactions, but not those and the two dead ones as well.
		for _, n := range []uint64{nonce + 3, nonce + 4} {
			if err := env.insertWant(ctx, spec(n), nil); err != nil {
				return err
			}
		}
		for m := range mp.inner.Lock() {
			return checkPendingRanges(m)
		}
		return nil
	}))
}

// Transactions left behind a nonce that was pruned unused stop counting against their sender once it
// reuses that nonce, even if that transaction is refused.
func TestInsertTx_DoesNotCountTxsStrandedByAnUnusedNonce(t *testing.T) {
	rng := utils.TestRng()
	app := newTestApp()
	env := newTestEnv(t, rng, app.Cfg(), app)
	env.pauseExecution()
	require.NoError(t, scope.Run(t.Context(), func(ctx context.Context, s scope.Scope) error {
		s.SpawnBg(func() error { return env.Run(ctx) })
		mp, err := env.waitForMempool(ctx)
		if err != nil {
			return err
		}

		addr, nonce := app.NewAccount(rng)
		spec := func(nonce, value uint64) *txSpec {
			tx := env.genTxSpec(rng, addr, nonce)
			tx.GasWanted, tx.GasPrice, tx.Value = 21_000, 1, value
			return tx
		}
		app.SetBalance(addr, 2*21_000)
		var first types.LaneHeight
		for m := range mp.inner.Lock() {
			first = m.first
		}
		for _, n := range []uint64{nonce, nonce + 1} {
			if err := env.insertWant(ctx, spec(n, 0), nil); err != nil {
				return err
			}
			if err := env.sealPendingBlock(ctx, mp); err != nil {
				return err
			}
		}
		// Simulate pruning a transaction that did not use its nonce.
		env.state.pruneMempool(mp, first+1)

		if err := env.insertWant(ctx, spec(nonce, 2*21_000), core.ErrInsufficientFunds); err != nil {
			return err
		}
		for m := range mp.inner.Lock() {
			if len(m.pendingRanges) != 0 || len(m.pendingTxs) != 0 {
				return fmt.Errorf("refused insert left the stranded transaction pending")
			}
		}
		// The balance covers the nonce gap and the transaction after it, but not the stranded one as well.
		for _, n := range []uint64{nonce, nonce + 1} {
			if err := env.insertWant(ctx, spec(n, 0), nil); err != nil {
				return err
			}
		}
		for m := range mp.inner.Lock() {
			return checkPendingRanges(m)
		}
		return nil
	}))
}

// checkPendingRanges checks that every pending range has a pending transaction at each of its nonces
// and their summed maxCost as its cost, and that no pending transaction lies outside its sender's range.
func checkPendingRanges(m *mempoolInner) error {
	inRanges := 0
	for addr, r := range m.pendingRanges {
		var cost uint256.Int
		for nonce := r.first; nonce < r.next; nonce++ {
			p, ok := m.pendingTxs[pendingNonce{addr: addr, nonce: nonce}]
			if !ok {
				return fmt.Errorf("pending range [%d,%d) of %v has no transaction at %d", r.first, r.next, addr, nonce)
			}
			cost.Add(&cost, &p.maxCost)
			inRanges++
		}
		if cost != r.totalMaxCost {
			return fmt.Errorf("pending range [%d,%d) of %v costs %s, its transactions %s", r.first, r.next, addr, r.totalMaxCost.Dec(), cost.Dec())
		}
	}
	if outside := len(m.pendingTxs) - inRanges; outside != 0 {
		return fmt.Errorf("%d pending transactions lie outside their sender's range", outside)
	}
	return nil
}
