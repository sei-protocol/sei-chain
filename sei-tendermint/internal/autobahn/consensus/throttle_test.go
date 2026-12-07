package consensus

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"testing/synctest"
	"time"

	"github.com/sei-protocol/sei-chain/sei-tendermint/autobahn/types"
	"github.com/sei-protocol/sei-chain/sei-tendermint/internal/autobahn/avail"
	"github.com/sei-protocol/sei-chain/sei-tendermint/internal/autobahn/epoch"
	"github.com/sei-protocol/sei-chain/sei-tendermint/libs/utils"
	"github.com/sei-protocol/sei-chain/sei-tendermint/libs/utils/require"
	"github.com/sei-protocol/sei-chain/sei-tendermint/libs/utils/scope"
)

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
			ViewTimeout: hourTimeout,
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

func TestRateSpecLimiterUsesEpochInterval(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		rng := utils.TestRng()
		committee, _ := types.GenCommittee(rng, 1)
		params := types.DefaultEpochParams()
		params = types.NewEpochParams(params.EpochLength(), params.ViewTimeout(), 100*time.Millisecond, params.LaneOverload(), params.LaneBuffer())
		spec := types.ConsensusSpec{Epoch: types.NewEpoch(0, types.OpenRoadRange(), committee, params)}
		limit := NewRateSpecLimiter()
		start := time.Now()
		for range 5 {
			require.NoError(t, limit(t.Context(), spec))
		}
		require.Equal(t, time.Duration(0), time.Since(start))
		require.NoError(t, limit(t.Context(), spec))
		require.Equal(t, 100*time.Millisecond, time.Since(start))
		params = types.NewEpochParams(params.EpochLength(), params.ViewTimeout(), 300*time.Millisecond, params.LaneOverload(), params.LaneBuffer())
		spec.Epoch = types.NewEpoch(1, types.OpenRoadRange(), committee, params)
		start = time.Now()
		require.NoError(t, limit(t.Context(), spec))
		require.Equal(t, 300*time.Millisecond, time.Since(start))
		params = types.NewEpochParams(params.EpochLength(), params.ViewTimeout(), 20*time.Millisecond, params.LaneOverload(), params.LaneBuffer())
		spec.Epoch = types.NewEpoch(2, types.OpenRoadRange(), committee, params)
		start = time.Now()
		require.NoError(t, limit(t.Context(), spec))
		require.Equal(t, 20*time.Millisecond, time.Since(start))
	})
}

func TestViewTimeoutReceivesConsensusSpecAndView(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		rng := utils.TestRng()
		registry, keys := epoch.GenRegistry(rng, 1)
		params := registry.MustEpoch(0).Params()
		params = types.NewEpochParams(params.EpochLength(), 500*time.Millisecond, params.RoadInterval(), params.LaneOverload(), params.LaneBuffer())
		require.NoError(t, registry.TestPushEpochWithParams(0, map[types.PublicKey]uint64{keys[0].Public(): 1}, params))
		type timeoutCall struct {
			spec types.ConsensusSpec
			view types.View
		}
		observed := utils.NewAtomicSend(utils.None[timeoutCall]())
		state := utils.OrPanic1(NewState(&Config{
			SpecLimiter: TestSpecLimiter(),
			Key:         keys[0],
			ViewTimeout: func(ctx context.Context, spec types.ConsensusSpec, view types.View) error {
				observed.Store(utils.Some(timeoutCall{spec: spec, view: view}))
				return utils.Sleep(ctx, spec.Epoch.Params().ViewTimeout())
			},
			PersistentStateDir: utils.None[string](),
		}, newTestDataState(t, registry)))
		defer func() { require.NoError(t, state.Close()) }()
		require.NoError(t, scope.Run(t.Context(), func(ctx context.Context, sc scope.Scope) error {
			sc.SpawnBg(func() error { return utils.IgnoreCancel(state.Run(ctx)) })
			if _, err := observed.Wait(ctx, func(c utils.Option[timeoutCall]) bool { return c.IsPresent() }); err != nil {
				return err
			}
			if err := avail.TestAdvanceToEpoch(ctx, state.Avail(), keys, registry, 2); err != nil {
				return err
			}
			call, err := observed.Wait(ctx, func(c utils.Option[timeoutCall]) bool {
				v, ok := c.Get()
				return ok && v.spec.Epoch.EpochIndex() == 2
			})
			if err != nil {
				return err
			}
			got := call.OrPanic("timeout callback")
			if got.spec.Epoch != registry.MustEpoch(2) {
				return fmt.Errorf("timeout callback did not receive the current epoch")
			}
			if err := utils.TestDiff(params, got.spec.Epoch.Params()); err != nil {
				return err
			}
			if got.view != (types.View{EpochIndex: 2, Height: got.spec.Height()}) {
				return fmt.Errorf("timeout callback view %v does not match its spec", got.view)
			}
			return nil
		}))
	})
}

func TestViewTimeoutBlocksVotingAndPropagatesError(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		rng := utils.TestRng()
		state, _, _ := newTestState(t, rng)
		defer func() { require.NoError(t, state.Close()) }()
		gate := utils.NewAtomicSend(false)
		wantErr := errors.New("timeout stopped")
		called := false
		state.cfg.ViewTimeout = func(ctx context.Context, _ types.ConsensusSpec, _ types.View) error {
			called = true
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
			if !called || done || state.SubscribeTimeoutVote().Load().IsPresent() {
				return fmt.Errorf("timeout voting did not wait for the timeout callback")
			}
			gate.Store(true)
			return nil
		}))
		require.True(t, done)
		require.ErrorIs(t, runErr, wantErr)
		require.False(t, state.SubscribeTimeoutVote().Load().IsPresent())
	})
}
