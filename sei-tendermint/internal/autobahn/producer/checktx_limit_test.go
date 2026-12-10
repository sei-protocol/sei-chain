package producer

import (
	"context"
	"errors"
	"fmt"
	"runtime"
	"sync/atomic"
	"testing"
	"testing/synctest"

	abapp "github.com/sei-protocol/sei-chain/sei-tendermint/autobahn/app"

	abevm "github.com/sei-protocol/sei-chain/sei-tendermint/autobahn/evm"
	"github.com/sei-protocol/sei-chain/sei-tendermint/libs/utils"
	"github.com/sei-protocol/sei-chain/sei-tendermint/libs/utils/require"
	"github.com/sei-protocol/sei-chain/sei-tendermint/libs/utils/scope"
)

// waitingApp waits for concurrent callers to block before checking admission state.
type waitingApp struct {
	*testApp
	ongoing atomic.Int64
	check   func(*waitingApp) error
}

func newWaitingApp(app *testApp, check func(*waitingApp) error) *waitingApp {
	return &waitingApp{testApp: app, check: check}
}

func (a *waitingApp) CheckTx(req abevm.EvmTx) (abapp.CheckTxResp, error) {
	a.ongoing.Add(1)
	defer a.ongoing.Add(-1)
	if err := a.check(a); err != nil {
		return abapp.CheckTxResp{}, err
	}
	return a.testApp.CheckTx(req)
}

// With limit N and M>N concurrent inserts, at most N CheckTx calls run at once
// and every tx is still admitted.
func TestInsertTx_BoundsConcurrentCheckTx(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const limit = int64(2)
		rng := utils.TestRng()
		var reachedLimit atomic.Bool
		app := newWaitingApp(newTestApp(), func(app *waitingApp) error {
			utils.SyncTestWait(t)
			ongoing := app.ongoing.Load()
			if ongoing == limit {
				reachedLimit.Store(true)
			}
			if ongoing > limit {
				return fmt.Errorf("ongoing CheckTx calls: got %d, limit %d", ongoing, limit)
			}
			return nil
		})
		cfg := app.Cfg()
		cfg.MaxConcurrentCheckTx = utils.Some(uint64(limit))
		env := newTestEnv(t, rng, cfg, app)
		require.NoError(t, scope.Run(t.Context(), func(ctx context.Context, s scope.Scope) error {
			s.SpawnBg(func() error { return env.Run(ctx) })
			if _, err := env.waitForMempool(ctx); err != nil {
				return err
			}
			const count = 6
			if err := scope.Run(ctx, func(ctx context.Context, s scope.Scope) error {
				for range count {
					addr, nonce := app.NewAccount(rng)
					tx := env.genTx(rng, addr, nonce)
					s.Spawn(func() error { return env.state.InsertTx(ctx, tx) })
				}
				return nil
			}); err != nil {
				return err
			}
			if err := utils.TestDiff(true, reachedLimit.Load()); err != nil {
				return err
			}
			return utils.TestDiff(count, pendingTxCount(env.state))
		}))
	})
}

func TestInsertTx_CancelledCheckTxWaitersExitBeforeHolder(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		rng := utils.TestRng()
		require.NoError(t, scope.Run(t.Context(), func(ctx context.Context, s scope.Scope) error {
			insertCtx, cancel := context.WithCancel(ctx)
			defer cancel()
			const count = 5
			var finished atomic.Int64
			app := newWaitingApp(newTestApp(), func(*waitingApp) error {
				utils.SyncTestWait(t)
				cancel()
				utils.SyncTestWait(t)
				return utils.TestDiff(int64(count-1), finished.Load())
			})
			cfg := app.Cfg()
			cfg.MaxConcurrentCheckTx = utils.Some[uint64](1)
			env := newTestEnv(t, rng, cfg, app)
			s.SpawnBg(func() error { return env.Run(ctx) })
			if _, err := env.waitForMempool(ctx); err != nil {
				return err
			}
			for range count {
				addr, nonce := app.NewAccount(rng)
				tx := env.genTx(rng, addr, nonce)
				s.Spawn(func() error {
					err := env.state.InsertTx(insertCtx, tx)
					finished.Add(1)
					return utils.IgnoreCancel(err)
				})
			}
			return nil
		}))
	})
}

func TestInsertTx_CancelledSenderWaiterReleasesPermit(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		rng := utils.TestRng()
		n := uint64(10)
		var canceledCount atomic.Uint64
		require.NoError(t, scope.Run(t.Context(), func(ctx context.Context, s scope.Scope) error {
			insertCtx, cancel := context.WithCancel(ctx)
			defer cancel()
			baseApp := newTestApp()
			app := newWaitingApp(baseApp, func(app *waitingApp) error {
				utils.SyncTestWait(t)
				cancel()
				utils.SyncTestWait(t)
				return utils.TestDiff(n-1, canceledCount.Load())
			})
			cfg := app.Cfg()
			cfg.MaxConcurrentCheckTx = utils.Some(n)
			env := newTestEnv(t, rng, cfg, app)
			s.SpawnBg(func() error { return env.Run(ctx) })
			if _, err := env.waitForMempool(ctx); err != nil {
				return err
			}
			addr, nonce := baseApp.NewAccount(rng)
			for range n {
				tx := env.genTx(rng, addr, nonce)
				s.Spawn(func() error {
					err := env.state.InsertTx(insertCtx, tx)
					if errors.Is(err, context.Canceled) {
						canceledCount.Add(1)
						return nil
					}
					return err
				})
			}
			return nil
		}))
	})
}

func TestInsertTx_SerializesSameSender(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		rng := utils.TestRng()
		rejection := errors.New("test admission rejection")
		var calls atomic.Int64
		app := newWaitingApp(newTestApp(), func(app *waitingApp) error {
			calls.Add(1)
			utils.SyncTestWait(t)
			if got := app.ongoing.Load(); got != 1 {
				return fmt.Errorf("ongoing CheckTx calls for one sender: got %d, want 1", got)
			}
			return rejection
		})
		cfg := app.Cfg()
		const count = 20
		cfg.MaxConcurrentCheckTx = utils.Some[uint64](count)
		env := newTestEnv(t, rng, cfg, app)
		require.NoError(t, scope.Run(t.Context(), func(ctx context.Context, s scope.Scope) error {
			s.SpawnBg(func() error { return env.Run(ctx) })
			if _, err := env.waitForMempool(ctx); err != nil {
				return err
			}
			addr, nonce := app.NewAccount(rng)
			tx := env.genTx(rng, addr, nonce)
			for range count {
				s.Spawn(func() error {
					// Rejection leaves the nonce slot empty, so every caller reaches CheckTx.
					if err := env.state.InsertTx(ctx, tx); !errors.Is(err, rejection) {
						return fmt.Errorf("InsertTx(): got %v, want %w", err, rejection)
					}
					return nil
				})
			}
			return nil
		}))
		require.Equal(t, int64(count), calls.Load())
		require.Equal(t, int64(0), app.ongoing.Load())
	})
}

func TestConfig_MaxConcurrentCheckTxDefault(t *testing.T) {
	cfg := &Config{}
	require.True(t, cfg.maxConcurrentCheckTx() >= 1)
	require.Equal(t, max(1, runtime.GOMAXPROCS(0)/2), cfg.maxConcurrentCheckTx())
	cfg.MaxConcurrentCheckTx = utils.Some[uint64](0)
	require.Equal(t, max(1, runtime.GOMAXPROCS(0)/2), cfg.maxConcurrentCheckTx())
	cfg.MaxConcurrentCheckTx = utils.Some[uint64](7)
	require.Equal(t, 7, cfg.maxConcurrentCheckTx())
}
