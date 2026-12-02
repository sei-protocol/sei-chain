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
			Key:             keys[0],
			ViewTimeout:     hourTimeout,
			ProposalTimeout: time.Hour,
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

func TestSpecLimiterGatesAdvancingInstance(t *testing.T) {
	for _, outcome := range []string{"release", "error", "cancel"} {
		t.Run(outcome, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				rng := utils.TestRng()
				state, keys, registry := newTestState(t, rng)
				defer func() { require.NoError(t, state.Close()) }()
				initial := state.innerRecv.Load().spec
				next := advancingSpec(keys, registry)
				gate := utils.NewAtomicSend(false)
				wantErr := errors.New("limiter stopped")
				calls := 0
				state.cfg.SpecLimiter = func(ctx context.Context, spec types.ConsensusSpec) error {
					calls++
					if err := utils.TestDiff(next, spec); err != nil {
						return err
					}
					if _, err := gate.Wait(ctx, func(open bool) bool { return open }); err != nil {
						return err
					}
					if outcome == "error" {
						return wantErr
					}
					return nil
				}
				require.NoError(t, state.pushSpec(t.Context(), initial))
				require.Equal(t, 0, calls)
				var pushErr error
				done := false
				require.NoError(t, scope.Run(t.Context(), func(ctx context.Context, sc scope.Scope) error {
					ctx, cancel := context.WithCancel(ctx)
					defer cancel()
					sc.Spawn(func() error { pushErr = state.pushSpec(ctx, next); done = true; return nil })
					synctest.Wait()
					if done {
						return fmt.Errorf("pushSpec completed before the limiter returned")
					}
					if err := utils.TestDiff(initial, state.innerRecv.Load().spec); err != nil {
						return err
					}
					if outcome == "cancel" {
						cancel()
					} else {
						gate.Store(true)
					}
					synctest.Wait()
					if !done {
						return fmt.Errorf("pushSpec did not complete after releasing or canceling the limiter")
					}
					return nil
				}))
				require.Equal(t, 1, calls)
				switch outcome {
				case "release":
					require.NoError(t, pushErr)
					require.Equal(t, next, state.innerRecv.Load().spec)
					require.NoError(t, state.pushSpec(t.Context(), next))
					require.Equal(t, 1, calls)
				case "error":
					require.ErrorIs(t, pushErr, wantErr)
					require.Equal(t, initial, state.innerRecv.Load().spec)
				case "cancel":
					require.ErrorIs(t, pushErr, context.Canceled)
					require.Equal(t, initial, state.innerRecv.Load().spec)
				}
			})
		})
	}
}
