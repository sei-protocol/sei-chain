package consensus

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"testing/synctest"
	"time"

	"github.com/sei-protocol/sei-chain/sei-tendermint/autobahn/types"
	"github.com/sei-protocol/sei-chain/sei-tendermint/internal/autobahn/epoch"
	"github.com/sei-protocol/sei-chain/sei-tendermint/libs/utils"
	"github.com/sei-protocol/sei-chain/sei-tendermint/libs/utils/require"
	"github.com/sei-protocol/sei-chain/sei-tendermint/libs/utils/scope"
)

func TestNewRateSpecLimiterUpdatesRoadInterval(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		rng := utils.TestRng()
		registry, _ := epoch.GenRegistry(rng, 1)
		ep := registry.MustEpoch(0)
		spec := types.ConsensusSpec{Epoch: ep}
		limiter := NewRateSpecLimiter()

		// Consume permits until the limiter starts pacing calls.
		for {
			start := time.Now()
			require.NoError(t, limiter(t.Context(), spec))
			if elapsed := time.Since(start); elapsed > 0 {
				require.Equal(t, ep.Params().RoadInterval(), elapsed)
				break
			}
		}

		for _, interval := range []time.Duration{25 * time.Millisecond, 400 * time.Millisecond} {
			params := ep.Params().ToBuilder()
			params.RoadInterval = interval
			first := ep.RoadRange().Next
			ep = types.NewEpoch(ep.EpochIndex()+1, first, ep.Committee(), utils.OrPanic1(params.Build()))
			spec = types.ConsensusSpec{Epoch: ep}
			// An epoch change must use the new interval without granting another burst.
			for range 2 {
				start := time.Now()
				require.NoError(t, limiter(t.Context(), spec))
				require.Equal(t, interval, time.Since(start))
			}
		}
	})
}

func TestConsensusSpecLimiter(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		rng := utils.TestRng()
		registry, keys := epoch.GenRegistry(rng, 1)
		first := registry.MustEpoch(0).RoadRange().First
		allowed := utils.NewAtomicSend(first - 1)
		state := utils.OrPanic1(NewState(&Config{
			SpecLimiter: func(ctx context.Context, spec types.ConsensusSpec) error {
				_, err := allowed.Wait(ctx, func(height types.RoadHeight) bool { return spec.Height() <= height })
				return err
			},
			Key:         keys[0],
			ViewTimeout: TestViewTimeout,
		}, newTestDataState(t, registry)))
		defer func() { require.NoError(t, state.Close()) }()

		require.NoError(t, scope.Run(t.Context(), func(ctx context.Context, sc scope.Scope) error {
			sc.SpawnBg(func() error { return utils.IgnoreCancel(state.Data().Run(ctx)) })
			sc.SpawnBg(func() error { return utils.IgnoreCancel(state.Run(ctx)) })
			sc.SpawnBg(func() error { return utils.IgnoreCancel(RunTestNetwork(ctx, []*State{state})) })
			for _, height := range []types.RoadHeight{first - 1, first, first + 2} {
				allowed.Store(height)
				synctest.Wait()
				if got, want := state.Data().NextQC(), height+1; got != want {
					return fmt.Errorf("NextQC = %d, want %d with instances allowed through %d", got, want, height)
				}
			}
			return nil
		}))
	})
}

func TestSpecLimiterGatesInitialInstance(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		rng := utils.TestRng()
		state, _, _ := newTestState(t, rng)
		defer func() { require.NoError(t, state.Close()) }()
		gate := utils.NewAtomicSend(false)
		wantErr := errors.New("limiter stopped")
		var calledSpec types.ConsensusSpec
		state.cfg.SpecLimiter = func(ctx context.Context, spec types.ConsensusSpec) error {
			calledSpec = spec
			if _, err := gate.Wait(ctx, func(open bool) bool { return open }); err != nil {
				return err
			}
			return wantErr
		}
		var runErr error
		done := false
		require.NoError(t, scope.Run(t.Context(), func(ctx context.Context, sc scope.Scope) error {
			sc.Spawn(func() error { runErr = state.Run(ctx); done = true; return nil })
			synctest.Wait()
			if done || state.SubscribeProposal().Load().IsPresent() {
				return fmt.Errorf("initial consensus instance ran before the limiter returned")
			}
			if err := utils.TestDiff(state.Avail().ConsensusSpec().Load(), calledSpec); err != nil {
				return err
			}
			gate.Store(true)
			return nil
		}))
		require.True(t, done)
		require.ErrorIs(t, runErr, wantErr)
	})
}

func TestWaitWhileHeldWaitsUntilExecutionResumes(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		rng := utils.TestRng()
		registry, _ := epoch.GenRegistry(rng, 1)
		spec := types.ConsensusSpec{Epoch: registry.MustEpoch(0)}
		held := utils.NewAtomicSend(true)
		calls := utils.NewAtomicSend(0)
		limiter := WaitWhileHeld(held.Subscribe(), func(context.Context, types.ConsensusSpec) error {
			calls.Store(calls.Load() + 1)
			return nil
		})
		err := scope.Run(t.Context(), func(ctx context.Context, s scope.Scope) error {
			s.Spawn(func() error { return limiter(ctx, spec) })
			synctest.Wait()
			if got := calls.Load(); got != 0 {
				return fmt.Errorf("limiter ran %d times while execution was held", got)
			}
			held.Store(false)
			return nil
		})
		require.NoError(t, err)
		require.Equal(t, 1, calls.Load())
	})
}

func TestWaitWhileHeldReturnsOnCancel(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		rng := utils.TestRng()
		registry, _ := epoch.GenRegistry(rng, 1)
		spec := types.ConsensusSpec{Epoch: registry.MustEpoch(0)}
		held := utils.NewAtomicSend(true)
		limiter := WaitWhileHeld(held.Subscribe(), func(context.Context, types.ConsensusSpec) error {
			return errors.New("limiter ran while execution was held")
		})
		ctx, cancel := context.WithCancel(t.Context())
		err := scope.Run(t.Context(), func(_ context.Context, s scope.Scope) error {
			s.Spawn(func() error {
				if err := limiter(ctx, spec); !errors.Is(err, context.Canceled) {
					return fmt.Errorf("limiter(canceled) = %v, want context.Canceled", err)
				}
				return nil
			})
			synctest.Wait()
			cancel()
			return nil
		})
		require.NoError(t, err)
	})
}

func TestWaitWhileHeldRerunsLimiterWhenHeldDuringWait(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		rng := utils.TestRng()
		registry, _ := epoch.GenRegistry(rng, 1)
		spec := types.ConsensusSpec{Epoch: registry.MustEpoch(0)}
		held := utils.NewAtomicSend(false)
		gate := utils.NewAtomicSend(false)
		calls := utils.NewAtomicSend(0)
		limiter := WaitWhileHeld(held.Subscribe(), func(ctx context.Context, _ types.ConsensusSpec) error {
			calls.Store(calls.Load() + 1)
			_, err := gate.Wait(ctx, func(open bool) bool { return open })
			return err
		})
		done := false
		err := scope.Run(t.Context(), func(ctx context.Context, s scope.Scope) error {
			s.Spawn(func() error {
				err := limiter(ctx, spec)
				done = true
				return err
			})
			synctest.Wait()
			held.Store(true)
			gate.Store(true)
			synctest.Wait()
			if done {
				return fmt.Errorf("limiter returned while execution was held")
			}
			held.Store(false)
			return nil
		})
		require.NoError(t, err)
		require.Equal(t, 2, calls.Load())
	})
}

func TestViewTimeoutWhileHeldWaitsUntilExecutionResumes(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		rng := utils.TestRng()
		registry, _ := epoch.GenRegistry(rng, 1)
		spec := types.ConsensusSpec{Epoch: registry.MustEpoch(0)}
		held := utils.NewAtomicSend(true)
		calls := utils.NewAtomicSend(0)
		timeout := ViewTimeoutWhileHeld(held.Subscribe(), func(ctx context.Context, _ types.ConsensusSpec, _ types.View) error {
			calls.Store(calls.Load() + 1)
			return utils.Sleep(ctx, time.Second)
		})
		done := false
		err := scope.Run(t.Context(), func(ctx context.Context, s scope.Scope) error {
			s.Spawn(func() error {
				err := timeout(ctx, spec, types.View{})
				done = true
				return err
			})
			time.Sleep(time.Hour)
			if got := calls.Load(); got != 0 {
				return fmt.Errorf("view timeout ran %d times while execution was held", got)
			}
			held.Store(false)
			time.Sleep(time.Second / 2)
			// A hold set while the timeout runs keeps it from firing.
			held.Store(true)
			time.Sleep(time.Hour)
			if done {
				return fmt.Errorf("view timeout fired while execution was held")
			}
			held.Store(false)
			return nil
		})
		require.NoError(t, err)
		require.True(t, done)
		require.Equal(t, 2, calls.Load())
	})
}

func TestHeldConsensusCastsNoTimeoutVote(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		rng := utils.TestRng()
		held := utils.NewAtomicSend(true)
		viewTimeout := ViewTimeoutWhileHeld(held.Subscribe(), func(ctx context.Context, _ types.ConsensusSpec, _ types.View) error {
			return utils.Sleep(ctx, time.Second)
		})
		state, _, _ := newTestStateWith(t, rng, utils.None[testKeyPick](), utils.Some(viewTimeout))
		defer func() { require.NoError(t, state.Close()) }()
		err := scope.Run(t.Context(), func(ctx context.Context, s scope.Scope) error {
			s.SpawnBg(func() error { return utils.IgnoreCancel(state.Data().Run(ctx)) })
			s.SpawnBg(func() error { return utils.IgnoreCancel(state.Run(ctx)) })
			time.Sleep(time.Hour)
			if state.SubscribeTimeoutVote().Load().IsPresent() {
				return fmt.Errorf("held validator cast a timeout vote")
			}
			held.Store(false)
			if _, err := state.SubscribeTimeoutVote().Wait(ctx, func(v utils.Option[*types.FullTimeoutVote]) bool { return v.IsPresent() }); err != nil {
				return err
			}
			return nil
		})
		require.NoError(t, err)
	})
}
