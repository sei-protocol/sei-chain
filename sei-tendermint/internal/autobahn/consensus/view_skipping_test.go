package consensus

import (
	"context"
	"fmt"
	"sync/atomic"
	"testing"
	"testing/synctest"

	"github.com/sei-protocol/sei-chain/sei-tendermint/autobahn/types"
	"github.com/sei-protocol/sei-chain/sei-tendermint/internal/autobahn/epoch"
	"github.com/sei-protocol/sei-chain/sei-tendermint/libs/utils"
	"github.com/sei-protocol/sei-chain/sei-tendermint/libs/utils/require"
	"github.com/sei-protocol/sei-chain/sei-tendermint/libs/utils/scope"
)

func TestConsensusSkipsOfflineLeaderViews(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx := t.Context()
		const wantSkipped = 2
		keys := utils.TestRng().GenSliceN(4, types.GenSecretKey)
		weights := make(map[types.PublicKey]uint64, len(keys))
		for _, key := range keys {
			weights[key.Public()] = 1
		}
		committee := utils.OrPanic1(types.NewCommittee(weights))
		registry := utils.OrPanic1(epoch.TestGenesisRegistry(committee, 27, 1000))
		var stop0 atomic.Bool
		var view0Participated atomic.Bool
		var states []*State
		for i, key := range keys {
			state := utils.OrPanic1(NewState(&Config{
				Key: key,
				SpecLimiter: func(ctx context.Context, spec types.ConsensusSpec) error {
					utils.SyncTestWait(t)
					if i == 0 && stop0.Load() {
						<-ctx.Done()
					}
					return ctx.Err()
				},
				ViewTimeout: func(ctx context.Context, spec types.ViewSpec) error {
					if spec.View().Number == 0 {
						view0Participated.Store(true)
					}
					utils.SyncTestWait(t)
					return ctx.Err()
				},
			}, newTestDataState(t, registry)))
			t.Cleanup(func() { require.NoError(t, state.Close()) })
			states = append(states, state)
		}

		require.NoError(t, scope.Run(ctx, func(ctx context.Context, sc scope.Scope) error {
			for _, state := range states {
				sc.SpawnBg(func() error { return utils.IgnoreCancel(state.Data().Run(ctx)) })
				sc.SpawnBg(func() error { return utils.IgnoreCancel(state.Run(ctx)) })
			}
			sc.SpawnBg(func() error { return utils.IgnoreCancel(RunTestNetwork(ctx, states)) })

			state := states[0]
			h := state.Data().NextAppProposal()

			t.Logf("Wait for all validators to produce a block.")
			// All blocks should be finalized in view 0.
			seen := map[types.PublicKey]bool{}
			for ; len(seen) < len(keys); h += 1 {
				b := utils.OrPanic1(state.Data().RoadBlock(ctx, h))
				view := b.QC().QC().View()
				if view.Number != 0 {
					return fmt.Errorf("expected view 0, got %v", view)
				}
				seen[committee.Leader(view)] = true
			}

			t.Logf("Stop validator 0.")
			// Other validators should eventually start skipping validator 0 views.
			stop0.Store(true)
			clear(seen)
			for ; len(seen)+1 < len(keys); h += 1 {
				view0Participated.Store(false)
				b := utils.OrPanic1(state.Data().RoadBlock(ctx, h))
				view := b.QC().QC().View()
				// validator 0 is offline, shouldn't finalize any blocks.
				leader := committee.Leader(view)
				if leader == keys[0].Public() {
					return fmt.Errorf("offline validator finalized block")
				}
				// All timed out views belong to validator 0.
				for i := range view.Number {
					prevView := view
					prevView.Number = i
					if got, want := committee.Leader(prevView), keys[0].Public(); got != want {
						return fmt.Errorf("online validator view timed out")
					}
				}
				if view.Number > 0 && !view0Participated.Load() {
					// Some views were properly skipped.
					seen[leader] = true
				}
			}

			t.Logf("Restart validator 0.")
			stop0.Store(false)
			// Eventually validator 0 should finalize blocks again.
			for ; ; h += 1 {
				b := utils.OrPanic1(state.Data().RoadBlock(ctx, h))
				view := b.QC().QC().View()
				if committee.Leader(view) == keys[0].Public() {
					break
				}
			}
			return nil
		}))
	})
}
