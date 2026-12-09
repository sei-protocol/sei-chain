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
	env := newTestEnv(t, rng, executingCfg(app), app)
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

func (a *readHookApp) CheckTx(tx abevm.EvmTx) (abevm.AdmittedTx, error) {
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
	env := newTestEnv(t, rng, executingCfg(base), app)
	require.NoError(t, scope.Run(ctx, func(ctx context.Context, s scope.Scope) error {
		s.SpawnBg(func() error { return env.Run(ctx) })
		if _, err := env.waitForMempool(ctx); err != nil {
			return err
		}

		large := env.genTxSpec(rng, addr, nonce+1)
		large.GasWanted, large.GasPrice = 900_000, 1
		base.SetBalance(addr, large.GasWanted*large.GasPrice)
		// Before the block, the balance covers the transaction but its nonce is not the next one.
		if err := env.insertWant(ctx, large, errBadNonce); err != nil {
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
	env := newTestEnv(t, rng, executingCfg(base), app)
	require.NoError(t, scope.Run(ctx, func(ctx context.Context, s scope.Scope) error {
		s.SpawnBg(func() error { return env.Run(ctx) })
		mp, err := env.waitForMempool(ctx)
		if err != nil {
			return err
		}

		addr, nonce := base.NewAccount(rng)
		first := env.genTxSpec(rng, addr, nonce)
		other := env.genTxSpec(rng, addr, nonce)
		first.GasPrice, other.GasPrice = 1, 1
		base.SetBalance(addr, first.GasWanted+other.GasWanted)

		env.pauseExecution()
		if err := env.insertWant(ctx, first, nil); err != nil {
			return err
		}
		app.afterRead = func() error {
			env.resumeExecution()
			return waitUntilPruned(ctx, mp, env.parseTx(first.encode()).EvmTx())
		}
		return env.insertWant(ctx, other, errBadNonce)
	}))
}

func TestInsertTx_LimitsADelegatedSender(t *testing.T) {
	ctx := t.Context()
	rng := utils.TestRng()
	app := newTestApp()
	env := newTestEnv(t, rng, executingCfg(app), app)
	require.NoError(t, scope.Run(ctx, func(ctx context.Context, s scope.Scope) error {
		s.SpawnBg(func() error { return env.Run(ctx) })
		mp, err := env.waitForMempool(ctx)
		if err != nil {
			return err
		}

		addr, nonce := app.NewAccount(rng)
		app.SetDelegated(addr)
		tooLarge := env.genTxSpec(rng, addr, nonce)
		tooLarge.PaddingLen = maxDelegatedTxSize
		first := env.genTxSpec(rng, addr, nonce)
		second := env.genTxSpec(rng, addr, nonce+1)

		env.pauseExecution()
		if err := env.insertWant(ctx, tooLarge, errDelegatedTxTooLarge); err != nil {
			return err
		}
		if err := env.insertWant(ctx, first, nil); err != nil {
			return err
		}
		if err := env.insertWant(ctx, second, errInflightTxLimitReached); err != nil {
			return err
		}
		env.resumeExecution()
		if err := waitUntilPruned(ctx, mp, env.parseTx(first.encode()).EvmTx()); err != nil {
			return err
		}
		return env.insertWant(ctx, second, nil)
	}))
}

func TestInsertTx_LimitsAnAccountNamedByAPendingAuthorization(t *testing.T) {
	ctx := t.Context()
	rng := utils.TestRng()
	app := newTestApp()
	env := newTestEnv(t, rng, executingCfg(app), app)
	require.NoError(t, scope.Run(ctx, func(ctx context.Context, s scope.Scope) error {
		s.SpawnBg(func() error { return env.Run(ctx) })
		if _, err := env.waitForMempool(ctx); err != nil {
			return err
		}

		sponsor, sponsorNonce := app.NewAccount(rng)
		authority, authorityNonce := app.NewAccount(rng)
		setCode := env.genTxSpec(rng, sponsor, sponsorNonce)
		setCode.AuthorityKey = app.SigningKey(authority)
		tooLarge := env.genTxSpec(rng, authority, authorityNonce)
		tooLarge.PaddingLen = maxDelegatedTxSize

		env.pauseExecution()
		if err := env.insertWant(ctx, setCode, nil); err != nil {
			return err
		}
		if err := env.insertWant(ctx, tooLarge, errDelegatedTxTooLarge); err != nil {
			return err
		}
		if err := env.insertWant(ctx, env.genTxSpec(rng, authority, authorityNonce), nil); err != nil {
			return err
		}
		return env.insertWant(ctx, env.genTxSpec(rng, authority, authorityNonce+1), errInflightTxLimitReached)
	}))
}

func TestInsertTx_LimitsASenderAuthorizingItself(t *testing.T) {
	ctx := t.Context()
	rng := utils.TestRng()
	app := newTestApp()
	env := newTestEnv(t, rng, executingCfg(app), app)
	require.NoError(t, scope.Run(ctx, func(ctx context.Context, s scope.Scope) error {
		s.SpawnBg(func() error { return env.Run(ctx) })
		if _, err := env.waitForMempool(ctx); err != nil {
			return err
		}

		addr, nonce := app.NewAccount(rng)
		setCode := env.genTxSpec(rng, addr, nonce+1)
		setCode.AuthorityKey = app.SigningKey(addr)

		env.pauseExecution()
		// Its own earlier transaction executes before the delegation, so it does not block it.
		if err := env.insertWant(ctx, env.genTxSpec(rng, addr, nonce), nil); err != nil {
			return err
		}
		if err := env.insertWant(ctx, setCode, nil); err != nil {
			return err
		}
		// A later one executes after it, when another account's transaction can drain the sender.
		return env.insertWant(ctx, env.genTxSpec(rng, addr, nonce+2), errInflightTxLimitReached)
	}))
}

func TestInsertTx_RefusesAnAuthorizationNamingAnAccountWithPendingTxs(t *testing.T) {
	ctx := t.Context()
	rng := utils.TestRng()
	app := newTestApp()
	env := newTestEnv(t, rng, executingCfg(app), app)
	require.NoError(t, scope.Run(ctx, func(ctx context.Context, s scope.Scope) error {
		s.SpawnBg(func() error { return env.Run(ctx) })
		mp, err := env.waitForMempool(ctx)
		if err != nil {
			return err
		}

		sponsor, sponsorNonce := app.NewAccount(rng)
		authority, authorityNonce := app.NewAccount(rng)
		pending := env.genTxSpec(rng, authority, authorityNonce)
		setCode := env.genTxSpec(rng, sponsor, sponsorNonce)
		setCode.AuthorityKey = app.SigningKey(authority)

		env.pauseExecution()
		if err := env.insertWant(ctx, pending, nil); err != nil {
			return err
		}
		if err := env.insertWant(ctx, setCode, errAuthorityReserved); err != nil {
			return err
		}
		env.resumeExecution()
		if err := waitUntilPruned(ctx, mp, env.parseTx(pending.encode()).EvmTx()); err != nil {
			return err
		}
		return env.insertWant(ctx, setCode, nil)
	}))
}

func TestCheckAuthorityShards(t *testing.T) {
	rng := utils.TestRng()
	committee, _ := types.GenCommittee(rng, 4)
	sender := common.Address(utils.GenBytes(rng, common.AddressLength))
	var sameShard, otherShard utils.Option[common.Address]
	for !sameShard.IsPresent() || !otherShard.IsPresent() {
		addr := common.Address(utils.GenBytes(rng, common.AddressLength))
		if committee.EvmShard(addr) == committee.EvmShard(sender) {
			sameShard = utils.Some(addr)
		} else {
			otherShard = utils.Some(addr)
		}
	}
	same, other := sameShard.OrPanic("same"), otherShard.OrPanic("other")

	require.NoError(t, checkAuthorityShards(committee, sender, nil))
	require.NoError(t, checkAuthorityShards(committee, sender, []common.Address{sender, same}))
	err := checkAuthorityShards(committee, sender, []common.Address{same, other})
	require.True(t, errors.Is(err, errAuthorityInOtherShard), "got %v", err)
}

// A transaction pruned between an insert's snapshot and its check may have executed after
// CheckTx read the balance, so it still counts against the sender.
func TestAccountCountsTxsPrunedAfterTheSnapshot(t *testing.T) {
	rng := utils.TestRng()
	app := newTestApp()
	addr, nonce := app.NewAccount(rng)
	signer := newTestSigner(app.EvmChainID(), 0)
	candidateCosting := func(cost uint64) *candidate {
		spec := &txSpec{Address: addr, SigningKey: app.SigningKey(addr), Nonce: nonce}
		return &candidate{tx: utils.OrPanic1(signer.ParseTx(spec.encode())), cost: *uint256.NewInt(cost)}
	}
	mp := newMempool(1, types.GenLaneID(rng), 0)
	pruned := candidateCosting(5)
	for m := range mp.inner.Lock() {
		m.account(addr)
		m.addToAccounts(pruned)
	}

	seen := mp.pinAccount(addr)
	defer mp.unpinAccount(addr)
	for m := range mp.inner.Lock() {
		m.removeFromAccounts(&pendingTx{addr: addr, cost: pruned.cost})
		m.addToAccounts(candidateCosting(7))
		got, overflow := m.accounts[addr].pendingCostSince(seen)
		require.False(t, overflow)
		require.Equal(t, uint64(5+7), got.Uint64())
		require.Equal(t, uint64(7), m.accounts[addr].cost.Uint64())
	}
}
