package avail

import (
	"context"
	"errors"
	"fmt"
	"math/big"
	"slices"
	"testing"
	"testing/synctest"
	"time"

	ethtypes "github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/holiman/uint256"

	abevm "github.com/sei-protocol/sei-chain/sei-tendermint/autobahn/evm"

	"github.com/sei-protocol/sei-chain/sei-tendermint/autobahn/blockstore"
	"github.com/sei-protocol/sei-chain/sei-tendermint/autobahn/types"
	"github.com/sei-protocol/sei-chain/sei-tendermint/internal/autobahn/consensus/persist"
	"github.com/sei-protocol/sei-chain/sei-tendermint/internal/autobahn/data"
	"github.com/sei-protocol/sei-chain/sei-tendermint/internal/autobahn/epoch"
	"github.com/sei-protocol/sei-chain/sei-tendermint/libs/utils"
	"github.com/sei-protocol/sei-chain/sei-tendermint/libs/utils/require"
	"github.com/sei-protocol/sei-chain/sei-tendermint/libs/utils/scope"
)

func pushPeerLaneBlock(state *State, key types.SecretKey, payload *types.Payload) (*types.Signed[*types.LaneProposal], error) {
	lane := state.data.Anchor().Load().Epochs[0].Committee().Lane(key.Public()).OrPanic("lane")
	var b *types.Signed[*types.LaneProposal]
	for inner, ctrl := range state.inner.Lock() {
		ls, ok := inner.lanes[lane]
		if !ok {
			return nil, ErrLaneClosed
		}
		n := ls.blocks.next
		var parent types.LaneBlockHeaderHash
		if ls.blocks.first < ls.blocks.next {
			parent = ls.blocks.q[ls.blocks.next-1].Msg().Block().Header().Hash()
		}
		b = key.Sign(types.NewLaneProposal(types.NewLaneBlock(types.TestChainID, lane, n, parent, payload)))
		ls.blocks.pushBack(b)
		ctrl.Updated()
	}
	return b, nil
}

func persistTestLocalBlocks(t testing.TB, dir string, key types.SecretKey, blocks []*types.LaneBlock) {
	t.Helper()
	bp, _, err := persist.NewBlockPersister(utils.Some(dir))
	require.NoError(t, err)
	for _, block := range blocks {
		lane := block.Header().Lane()
		if lane.Validator == key.Public() {
			require.NoError(t, bp.PruneAndPersist(lane, 0, []*types.Signed[*types.LaneProposal]{key.Sign(types.NewLaneProposal(block))}))
		}
	}
	require.NoError(t, bp.Close())
}

func nextRoad(s *State) types.RoadHeight {
	for inner := range s.inner.Lock() {
		return inner.roads.next
	}
	panic("unreachable")
}

type byLane[T any] map[types.LaneID][]T

func makeAppVotes(keys []types.SecretKey, proposal *types.AppProposal) []*types.Signed[*types.AppVote] {
	vote := types.NewAppVote(proposal)
	var votes []*types.Signed[*types.AppVote]
	for _, k := range keys {
		votes = append(votes, k.Sign(vote))
	}
	return votes
}

func makeLaneVotes(epochIndex types.EpochIndex, keys []types.SecretKey, h *types.LaneBlockHeader) []*types.Signed[*types.LaneVote] {
	var votes []*types.Signed[*types.LaneVote]
	for _, k := range keys {
		votes = append(votes, k.Sign(types.NewLaneVote(epochIndex, h)))
	}
	return votes
}

func pruneToHeader(state *State, keys []types.SecretKey, h *types.LaneBlockHeader) {
	ep := state.ConsensusSpec().Load().Epoch
	qc := types.BuildCommitQC(ep, keys, utils.None[*types.CommitQC](), map[types.LaneID]*types.LaneQC{
		h.Lane(): types.NewLaneQC(makeLaneVotes(ep.EpochIndex(), keys, h)),
	})
	for inner, ctrl := range state.inner.Lock() {
		inner.setAnchor(data.Anchor{First: utils.Some(data.AnchorFirst{
			CommitQC: qc,
			AppQC:    data.TestAppQC(keys, types.NewAppProposal(types.TestChainID, qc.View(), types.AppHash{})),
		}), Epochs: data.TestAnchor(ep).Epochs})
		ctrl.Updated()
	}
}

func qcPayloadHashes(qc *types.FullCommitQC) byLane[types.PayloadHash] {
	x := byLane[types.PayloadHash]{}
	for _, h := range qc.Headers() {
		x[h.Lane()] = append(x[h.Lane()], h.PayloadHash())
	}
	return x
}

func TestState(t *testing.T) {
	rng := utils.TestRng()
	for range 5 {
		testState(t, rng, utils.None[string]())
	}
}

// TestStateWithPersistence runs the same flow as TestState but with disk
// persistence enabled. The persist goroutine and prune (triggered by AppQC)
// run concurrently, exercising the cursor-clamp logic that prevents reading
// pruned map entries.
func TestStateWithPersistence(t *testing.T) {
	rng := utils.TestRng()
	for range 5 {
		testState(t, rng, utils.Some(t.TempDir()))
	}
}

// TestPrune_AnchorEpochDropsClosedLane checks that prune drops closing-lane
// maps when the Anchor epoch IsClosed them.
func TestPrune_AnchorEpochDropsClosedLane(t *testing.T) {
	ctx := t.Context()
	rng := utils.TestRng()
	registry, keys := epoch.GenRegistry(rng, 2)
	a, b := keys[0], keys[1]

	require.NoError(t, scope.Run(ctx, func(ctx context.Context, sc scope.Scope) error {
		ds := newTestDataState(t, &data.Config{App: abevm.TestEpochApp(registry)})
		sc.SpawnBgNamed("data.Run", func() error { return utils.IgnoreCancel(ds.Run(ctx)) })

		ep0 := registry.MustEpoch(0)
		dir := t.TempDir()
		qc0, blocks0 := data.TestCommitQC(rng, ep0, keys, utils.None[*types.CommitQC]())
		if err := ds.PushPartialBlock(ctx, qc0, data.TestBlockMap(blocks0)); err != nil {
			return err
		}
		appHash0 := types.GenAppHash(rng)
		if err := ds.PushAppHash(ctx, qc0.Height(), appHash0); err != nil {
			return err
		}
		if err := ds.PushAppQC(ctx, data.TestAppQC(keys, types.NewAppProposal(types.TestChainID, qc0.QC().View(), appHash0))); err != nil {
			return err
		}
		if _, err := ds.Anchor().Wait(ctx, func(anchor data.Anchor) bool {
			got, ok := anchor.CommitQC().Get()
			return ok && got.Height() == qc0.Height()
		}); err != nil {
			return err
		}

		persistTestLocalBlocks(t, dir, a, blocks0)
		state, err := NewState(&Config{Key: a, PersistentStateDir: utils.Some(dir), Signer: newTestSigner()}, ds)
		if err != nil {
			return fmt.Errorf("NewState: %w", err)
		}

		defer func() { require.NoError(t, state.Close()) }()

		lane0 := state.LocalLane().OrPanic("genesis")
		sub := state.SubscribeLaneProposals(lane0, 0)

		if err := registry.PushEpoch(0, map[types.PublicKey]uint64{b.Public(): 1}); err != nil {
			return err
		}
		epLeave := registry.MustEpoch(2)
		ep1 := registry.MustEpoch(1)
		if err := TestAdvanceToEpoch(ctx, state, keys, registry, epLeave.EpochIndex()); err != nil {
			return err
		}

		for inner := range state.inner.Lock() {
			if _, ok := inner.lanes[lane0]; !ok {
				return fmt.Errorf("epoch advance must not drop closing-lane maps")
			}
		}

		// Construct a leave-epoch Anchor locally: data still holds only qc0, so the
		// first CommitQC of epoch 2 cannot be pushed without filling the road gap.
		prev := tipLink(ep1, keys[0], registry.LastRoad(1))
		qcLeave := types.BuildCommitQC(epLeave, []types.SecretKey{b}, utils.Some(prev), nil)
		anchor := data.Anchor{First: utils.Some(data.AnchorFirst{
			CommitQC: qcLeave,
			AppQC:    data.TestAppQC([]types.SecretKey{b}, types.NewAppProposal(types.TestChainID, qcLeave.View(), types.AppHash{})),
		}), Epochs: data.TestAnchor(epLeave).Epochs}

		for inner, ctrl := range state.inner.Lock() {
			if inner.roads.first < inner.roads.next {
				return fmt.Errorf("roads should still be empty after the certified epoch seal")
			}
			if _, ok := inner.lanes[lane0]; !ok {
				return fmt.Errorf("closing lane maps should still be present before anchor prune")
			}
			inner.setAnchor(anchor)
			if _, ok := inner.lanes[lane0]; ok {
				return fmt.Errorf("prune should have dropped closed lane0")
			}
			ctrl.Updated()
		}
		_, err = sub.Recv(ctx)
		if !errors.Is(err, ErrLaneClosed) {
			return fmt.Errorf("Subscribe Recv: got %v, want ErrLaneClosed", err)
		}
		return nil
	}))
}

func TestAnchorResetsState(t *testing.T) {
	ctx := t.Context()
	rng := utils.TestRng()
	registry, keys := epoch.GenRegistry(rng, 3)
	epoch := registry.MustEpoch(0)
	var stateToClose *State
	require.NoError(t, scope.Run(ctx, func(ctx context.Context, s scope.Scope) error {
		t.Logf("data.Run()")
		ds := newTestDataState(t, &data.Config{App: abevm.TestEpochApp(registry)})
		s.SpawnBgNamed("data.Run", func() error { return utils.IgnoreCancel(ds.Run(ctx)) })

		t.Logf("Push FullCommitQC, blocks, AppHash, AppQC to data")
		qc, blocks := data.TestCommitQC(rng, epoch, keys, utils.None[*types.CommitQC]())
		if err := ds.PushPartialBlock(ctx, qc, data.TestBlockMap(blocks)); err != nil {
			return err
		}
		appHash := types.GenAppHash(rng)
		if err := ds.PushAppHash(ctx, qc.Height(), appHash); err != nil {
			return err
		}
		appQC := data.TestAppQC(keys, types.NewAppProposal(types.TestChainID, qc.QC().View(), appHash))
		if err := ds.PushAppQC(ctx, appQC); err != nil {
			return err
		}

		t.Logf("wait for anchor to be updated")
		if _, err := ds.Anchor().Wait(ctx, func(anchor data.Anchor) bool {
			a, ok := anchor.CommitQC().Get()
			return ok && a.Height() == qc.Height()
		}); err != nil {
			return err
		}

		t.Logf("NewState() should load the anchor")
		dir := t.TempDir()
		persistTestLocalBlocks(t, dir, keys[0], blocks)
		state, err := NewState(&Config{Key: keys[0], PersistentStateDir: utils.Some(dir), Signer: newTestSigner()}, ds)
		if err != nil {
			return fmt.Errorf("NewState(): %w", err)
		}
		stateToClose = state
		if err := utils.TestDiff(utils.Some(qc.QC()), state.ConsensusSpec().Load().CommitQC); err != nil {
			return err
		}
		t.Logf("avail.Run()")
		s.SpawnBgNamed("avail.Run", func() error { return utils.IgnoreCancel(state.Run(ctx)) })

		t.Logf("push next CommitQC to avail")
		qc, _ = data.TestCommitQC(rng, epoch, keys, utils.Some(qc.QC()))
		if err := state.PushCommitQC(ctx, qc.QC()); err != nil {
			return err
		}
		t.Logf("wait for this CommitQC to be persisted in avail")
		_, err = state.ConsensusSpec().Wait(ctx, func(spec types.ConsensusSpec) bool {
			gotQC, ok := spec.CommitQC.Get()
			return ok && gotQC.Height() == qc.Height()
		})
		return err
	}))
	require.NoError(t, stateToClose.Close())
}

func testState(t *testing.T, rng utils.Rng, stateDir utils.Option[string]) {
	t.Helper()
	ctx := t.Context()
	registry, keys := epoch.GenRegistry(rng, 3)
	ep0 := registry.MustEpoch(0)
	committee := ep0.Committee()

	if err := scope.Run(ctx, func(ctx context.Context, s scope.Scope) error {
		ds := newTestDataState(t, &data.Config{App: abevm.TestEpochApp(registry)})
		s.SpawnBgNamed("ds.Run()", func() error { return utils.IgnoreCancel(ds.Run(ctx)) })
		state, err := NewState(&Config{Key: keys[0], PersistentStateDir: stateDir, Signer: newTestSigner()}, ds)
		if err != nil {
			return fmt.Errorf("NewState(): %w", err)
		}
		s.SpawnBgNamed("state.Run()", func() error { return utils.IgnoreCancel(state.Run(ctx)) })

		prev := utils.None[*types.CommitQC]()
		for i := range 3 {
			t.Logf("iteration %v", i)

			t.Logf("Push some blocks.")
			want := byLane[types.PayloadHash]{}
			for range 10 {
				key := keys[rng.Intn(len(keys))]
				lane := committee.Lane(key.Public()).OrPanic("lane")
				p := types.GenPayload(rng)
				want[lane] = append(want[lane], p.Hash())
				b, err := pushPeerLaneBlock(state, key, p)
				if err != nil {
					return fmt.Errorf("pushPeerLaneBlock(): %w", err)
				}
				if err := utils.TestDiff(b.Msg().Block().Payload(), p); err != nil {
					return fmt.Errorf("snapshot: %w", err)
				}
			}

			t.Logf("Push votes for all the blocks.")
			for lane := range committee.Lanes().All() {
				next := state.NextBlock(lane)
				for i := types.LaneRangeOpt(prev, lane).Next(); i < next; i++ {
					b, err := state.Block(ctx, lane, i)
					if err != nil {
						return fmt.Errorf("state.TryBlock(): %w", err)
					}
					for _, vote := range makeLaneVotes(ep0.EpochIndex(), keys, b.Msg().Block().Header()) {
						if err := state.PushVote(ctx, vote); err != nil {
							return fmt.Errorf("state.PushVote(): %w", err)
						}
					}
				}
			}

			t.Logf("Push a commit QC.")
			laneQCs := utils.OrPanic1(state.GetLaneQCs((types.ConsensusSpec{Epoch: ep0, CommitQC: prev}).Height())).OrPanic("current consensus height")
			qc := types.BuildCommitQC(ep0, keys, prev, laneQCs)
			if err := state.PushCommitQC(ctx, qc); err != nil {
				return fmt.Errorf("state.PushCommitQC(): %w", err)
			}
			prev = utils.Some(qc)

			t.Logf("Check that a CommitQC was successfully reconstructed.")
			got, err := state.fullCommitQC(ctx, qc.Height())
			if err != nil {
				return fmt.Errorf("state.fullCommitQC(): %w", err)
			}
			if err := utils.TestDiff(want, qcPayloadHashes(got)); err != nil {
				return fmt.Errorf("snapshot: %w", err)
			}

			t.Logf("Push app votes.")
			appHash := types.GenAppHash(rng)
			appProposal := types.NewAppProposal(types.TestChainID, qc.View(), appHash)
			if err := ds.PushAppHash(ctx, appProposal.Height(), appHash); err != nil {
				return fmt.Errorf("ds.PushAppHash(): %w", err)
			}
			for _, vote := range makeAppVotes(keys, appProposal) {
				if err := state.PushAppVote(ctx, vote); err != nil {
					return fmt.Errorf("state.PushAppVote(): %w", err)
				}
			}

			t.Logf("Executed CommitQC should be eventually evicted")
			for inner, ctrl := range state.inner.Lock() {
				if err := ctrl.WaitUntil(ctx, func() bool { return inner.roads.first == appProposal.Height()+1 }); err != nil {
					return err
				}
			}

			t.Logf("Check that the executed local blocks have been pruned")
			for lane := range committee.Lanes().All() {
				if lr := qc.LaneRange(lane); lr.Next() > 0 {
					if _, err := state.Block(ctx, lane, lr.Next()-1); !errors.Is(err, types.ErrPruned) {
						return fmt.Errorf("state.Block(): %w, want %v", err, types.ErrPruned)
					}
				}
			}

			t.Logf("Check that the blocks were successfully pushed to data state.")
			b, err := ds.Block(ctx, types.LaneBlockPos{Height: got.Height()})
			if err != nil {
				return fmt.Errorf("ds.Block(): %w", err)
			}
			if err := utils.TestDiff(b.Header(), got.Headers()[0]); err != nil {
				return fmt.Errorf("snapshot: %w", err)
			}
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}

func TestRestoreInnerNextEpoch(t *testing.T) {
	t.Run("genesis anchor applies epoch 0", func(t *testing.T) {
		rng := utils.TestRng()
		registry, _ := epoch.GenRegistry(rng, 3)
		ds := newTestDataState(t, &data.Config{App: abevm.TestEpochApp(registry)})
		i, err := newInner(ds.Anchor().Load(), ds.GenesisTimestamp(), &loadedState{})
		require.NoError(t, err)
		require.Equal(t, registry.MustEpoch(0), i.applied())
	})
	for _, idx := range []types.EpochIndex{0, 1} {
		t.Run(fmt.Sprintf("anchor at last road of epoch %d", idx), func(t *testing.T) {
			rng := utils.TestRng()
			registry, keys := epoch.GenRegistryThrough(rng, 3, 2)
			last := registry.LastRoad(idx)
			ds := newTestDataStateAtRoad(t, rng, registry, keys, last)
			i, err := newInner(ds.Anchor().Load(), ds.GenesisTimestamp(), &loadedState{})
			require.NoError(t, err)
			spec := i.consensusSpec.Load()
			cqc, ok := spec.CommitQC.Get()
			require.True(t, ok)
			require.Equal(t, last, cqc.Height(), "must not walk tip back to LastRoad(0)-1")
			require.Equal(t, idx+1, spec.Epoch.EpochIndex())
		})
	}
}

// TestStateRestartFromPersisted runs the state with persistence through 2
// iterations (blocks → votes → commitQC → appQC each), stops, and restarts
// from the same directory. This verifies that what the runtime persist
// goroutine writes can be correctly loaded back by loadPersistedState/newInner.
//
// The restarted state uses a fresh in-memory data.State, so this covers the
// availability persisters themselves: CommitQCs and local blocks are loaded back
// and lane next-block cursors resume where they left off.
func TestStateRestartFromPersisted(t *testing.T) {
	rng := utils.TestRng()
	registry, keys := epoch.GenRegistry(rng, 3)
	ep0 := registry.MustEpoch(0)
	committee := ep0.Committee()
	dir := t.TempDir()

	// Phase 1: Run state with persistence through 2 iterations.
	var wantAppQCHeight types.RoadHeight
	var wantNextBlocks map[types.LaneID]types.LaneHeight
	// Hoisted so phase 1's WALs can be closed after its goroutines have stopped: the lane and
	// commitQC WALs hold an exclusive lock on their directories, which phase 2 reopens.
	var state1 *State

	require.NoError(t, scope.Run(t.Context(), func(ctx context.Context, s scope.Scope) error {
		ds := newTestDataState(t, &data.Config{App: abevm.TestEpochApp(registry)})
		s.SpawnBgNamed("data.Run", func() error {
			return utils.IgnoreCancel(ds.Run(ctx))
		})
		state, err := NewState(&Config{Key: keys[0], PersistentStateDir: utils.Some(dir), Signer: newTestSigner()}, ds)
		if err != nil {
			return err
		}
		state1 = state
		s.SpawnBgNamed("avail.Run", func() error {
			return utils.IgnoreCancel(state.Run(ctx))
		})

		var prev utils.Option[*types.CommitQC]
		for i := range 2 {
			t.Logf("iteration %d", i)

			for range 5 {
				key := keys[rng.Intn(len(keys))]
				if _, err := pushPeerLaneBlock(state, key, types.GenPayload(rng)); err != nil {
					return fmt.Errorf("pushPeerLaneBlock: %w", err)
				}
			}

			for lane := range committee.Lanes().All() {
				next := state.NextBlock(lane)
				for n := types.LaneRangeOpt(prev, lane).Next(); n < next; n++ {
					b, err := state.Block(ctx, lane, n)
					if err != nil {
						return fmt.Errorf("Block(%v,%d): %w", lane, n, err)
					}
					for _, vote := range makeLaneVotes(ep0.EpochIndex(), keys, b.Msg().Block().Header()) {
						if err := state.PushVote(ctx, vote); err != nil {
							return fmt.Errorf("PushVote: %w", err)
						}
					}
				}
			}

			height := (types.ConsensusSpec{Epoch: ep0, CommitQC: prev}).Height()
			spec, err := state.ConsensusSpec().Wait(ctx, func(spec types.ConsensusSpec) bool {
				return spec.Height() == height
			})
			if err != nil {
				return fmt.Errorf("wait for consensus height %d: %w", height, err)
			}
			laneQCs := utils.OrPanic1(state.GetLaneQCs(spec.Height())).OrPanic("current consensus height")
			qc := types.BuildCommitQC(ep0, keys, prev, laneQCs)
			if err := state.PushCommitQC(ctx, qc); err != nil {
				return fmt.Errorf("PushCommitQC: %w", err)
			}

			appProposal := types.NewAppProposal(types.TestChainID, qc.View(), types.GenAppHash(rng))
			for _, vote := range makeAppVotes(keys, appProposal) {
				if err := state.PushAppVote(ctx, vote); err != nil {
					return fmt.Errorf("PushAppVote: %w", err)
				}
			}
			if _, err := state.appQC(ctx, appProposal.Height()); err != nil {
				return fmt.Errorf("WaitForAppQC: %w", err)
			}
			prev = utils.Some(qc)
			wantAppQCHeight = appProposal.Height()
		}

		// Wait for commitQC persistence. markCommitQCsPersisted fires after
		// all commitQCs in the batch are on disk. Block goroutines may still
		// be in flight, but scope.Parallel in runPersist ensures they complete
		// before the next batch, so the data is durable by scope exit.
		if _, err := state.ConsensusSpec().Wait(ctx, func(spec types.ConsensusSpec) bool {
			commitQC, ok := spec.CommitQC.Get()
			return ok && commitQC.Height()+1 > wantAppQCHeight
		}); err != nil {
			return fmt.Errorf("waitForCommitQC: %w", err)
		}

		wantNextBlocks = make(map[types.LaneID]types.LaneHeight, committee.Lanes().Len())
		for lane := range committee.Lanes().All() {
			wantNextBlocks[lane] = state.NextBlock(lane)
		}
		return nil
	}))

	// Phase 2: Restart from the same directory. scope.Run has stopped avail.Run, so nothing is
	// writing to phase 1's WALs and they can be released.
	require.NoError(t, state1.Close())

	ds2 := newTestDataState(t, &data.Config{App: abevm.TestEpochApp(registry)})
	state2, err := NewState(&Config{Key: keys[0], PersistentStateDir: utils.Some(dir), Signer: newTestSigner()}, ds2)
	require.NoError(t, err)

	_, ok := state2.ConsensusSpec().Load().CommitQC.Get()
	require.True(t, ok, "ConsensusSpec should contain a CommitQC after restart")

	for lane := range committee.Lanes().All() {
		require.Equal(t, wantNextBlocks[lane], state2.NextBlock(lane),
			"NextBlock(%v) should match pre-restart value", lane)
	}
}

func TestPushBlockWaitsForPruningOnBadParentHash(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx := t.Context()
		rng := utils.TestRng()
		registry, keys := epoch.GenRegistry(rng, 3)
		state := utils.OrPanic1(NewState(&Config{Key: keys[0], PersistentStateDir: utils.None[string](), Signer: newTestSigner()}, newTestDataState(t, &data.Config{App: abevm.TestEpochApp(registry)})))
		t.Cleanup(func() { require.NoError(t, state.Close()) })
		// Push first block.
		lane := state.LocalLane().OrPanic("local lane")
		first, err := state.ProduceLocalBlock(lane, 0, types.GenEthPayload(rng, types.TestChainID))
		require.NoError(t, err)
		// Generate mismatching 2nd block.
		fakeBlock := types.NewLaneBlock(types.TestChainID, lane, 1, types.GenLaneBlockHeaderHash(rng), types.GenEthPayload(rng, types.TestChainID))
		fakeProp := keys[0].Sign(types.NewLaneProposal(fakeBlock))

		require.NoError(t, scope.Run(ctx, func(ctx context.Context, sc scope.Scope) error {
			// Push 2nd block asynchronously. It should wait.
			sc.Spawn(func() error { return state.PushBlock(ctx, fakeProp) })
			synctest.Wait()
			if state.NextBlock(lane) != fakeProp.Msg().Block().Header().Height() {
				return fmt.Errorf("mismatching parent accepted before pruning")
			}
			// Finalize and prune 1st block. It should let 2nd block through.
			pruneToHeader(state, keys, first.Msg().Block().Header())
			return utils.TestDiff(fakeProp, utils.OrPanic1(state.Block(ctx, lane, 1)))
		}))
	})
}

func TestProduceLocalBlockAfterPruningPreservesParentHash(t *testing.T) {
	ctx := t.Context()
	rng := utils.TestRng()
	registry, keys := epoch.GenRegistry(rng, 3)
	producer := utils.OrPanic1(NewState(&Config{Key: keys[0], PersistentStateDir: utils.None[string](), Signer: newTestSigner()}, newTestDataState(t, &data.Config{App: abevm.TestEpochApp(registry)})))
	t.Cleanup(func() { require.NoError(t, producer.Close()) })
	lane := producer.LocalLane().OrPanic("local lane")
	for range 3 {
		_, err := producer.ProduceLocalBlock(lane, producer.NextBlock(lane), types.GenPayload(rng))
		require.NoError(t, err)
	}
	lastNumber := producer.NextBlock(lane) - 1
	last, err := producer.Block(ctx, lane, lastNumber)
	require.NoError(t, err)

	pruneToHeader(producer, keys, last.Msg().Block().Header())
	qc := producer.ConsensusSpec().Load().CommitQC.OrPanic("finalized lane")
	require.Equal(t, producer.NextBlock(lane), qc.LaneRange(lane).Next())
	for n := range lastNumber + 1 {
		_, err := producer.Block(ctx, lane, n)
		require.ErrorIs(t, err, types.ErrPruned)
	}

	next, err := producer.ProduceLocalBlock(lane, producer.NextBlock(lane), types.GenPayload(rng))
	require.NoError(t, err)
	require.Equal(t, lastNumber+1, next.Msg().Block().Header().Height())
	require.Equal(t, last.Msg().Block().Header().Hash(), next.Msg().Block().Header().ParentHash())
	child, err := producer.ProduceLocalBlock(lane, producer.NextBlock(lane), types.GenPayload(rng))
	require.NoError(t, err)
	require.Equal(t, next.Msg().Block().Header().Hash(), child.Msg().Block().Header().ParentHash())
}

// Test checking that when producer is restarted, it can still produce blocks.
func TestProductionAfterRestart(t *testing.T) {
	ctx := t.Context()
	rng := utils.TestRng()
	registry, keys := epoch.GenRegistry(rng, 3)
	ep := registry.MustEpoch(0)

	var stores [2]*blockstore.Store
	for i := range stores {
		cfg := utils.OrPanic1(blockstore.DefaultConfig(t.TempDir()))
		stores[i] = utils.OrPanic1(blockstore.New(cfg))
		t.Cleanup(func() { _ = stores[i].Close() })
	}
	var availDirs [2]string
	for i := range availDirs {
		availDirs[i] = t.TempDir()
	}
	makeAvail := func(i int) *State {
		data := utils.OrPanic1(data.NewState(&data.Config{App: abevm.TestEpochApp(registry)}, stores[i]))
		return utils.OrPanic1(NewState(&Config{Key: keys[i], PersistentStateDir: utils.Some(availDirs[i]), Signer: newTestSigner()}, data))
	}
	require.NoError(t, scope.Run(ctx, func(ctx context.Context, sc scope.Scope) error {
		peer := makeAvail(1)
		sc.SpawnBg(func() error { return utils.IgnoreCancel(peer.Data().Run(ctx)) })
		sc.SpawnBg(func() error {
			defer func() { utils.OrPanic(peer.Close()) }()
			return utils.IgnoreCancel(peer.Run(ctx))
		})

		var app *types.AppProposal
		// The first producer run executes and prunes while the peer retains its blocks.
		utils.OrPanic(scope.Run(ctx, func(ctx context.Context, sc scope.Scope) error {
			producer := makeAvail(0)
			sc.SpawnBg(func() error { return utils.IgnoreCancel(producer.Data().Run(ctx)) })
			sc.SpawnBg(func() error {
				defer func() { utils.OrPanic(producer.Close()) }()
				return utils.IgnoreCancel(producer.Run(ctx))
			})
			lane := producer.LocalLane().OrPanic("LocalLane")
			// Produce blocks and push them to peer.
			for range 3 {
				proposal := utils.OrPanic1(producer.ProduceLocalBlock(lane, producer.NextBlock(lane), types.GenEthPayload(rng, types.TestChainID)))
				utils.OrPanic(peer.PushBlock(ctx, proposal))
				for _, v := range makeLaneVotes(ep.EpochIndex(), keys, proposal.Msg().Block().Header()) {
					for _, node := range utils.Slice(producer, peer) {
						utils.OrPanic(node.PushVote(ctx, v))
					}
				}
			}
			// Finalize blocks.
			prev := utils.None[*types.CommitQC]()
			laneQCs := utils.OrPanic1(producer.GetLaneQCs((types.ConsensusSpec{Epoch: ep, CommitQC: prev}).Height())).OrPanic("current consensus height")
			commitQC := types.BuildCommitQC(ep, keys, utils.None[*types.CommitQC](), laneQCs)
			app = types.NewAppProposal(types.TestChainID, commitQC.View(), types.GenAppHash(rng))
			for _, node := range utils.Slice(producer, peer) {
				utils.OrPanic(node.PushCommitQC(ctx, commitQC))
				utils.OrPanic(node.Data().PushAppHash(ctx, app.Height(), app.AppHash()))
				for _, v := range makeAppVotes(keys, app) {
					utils.OrPanic(node.PushAppVote(ctx, v))
				}
			}
			// Ensure producer moved the anchor, so that it restarts with empty local lane.
			utils.OrPanic1(producer.Data().Anchor().Wait(ctx, func(a data.Anchor) bool { return a.NextHeight() > commitQC.Height() }))
			return nil
		}))
		// Restart producer.
		producer := makeAvail(0)
		sc.SpawnBg(func() error { return utils.IgnoreCancel(producer.Data().Run(ctx)) })
		sc.SpawnBg(func() error {
			defer func() { utils.OrPanic(producer.Close()) }()
			return utils.IgnoreCancel(producer.Run(ctx))
		})

		// Produce more blocks and push them to peer.
		lane := producer.LocalLane().OrPanic("LocalLane")
		for range 3 {
			proposal := utils.OrPanic1(producer.ProduceLocalBlock(lane, producer.NextBlock(lane), types.GenEthPayload(rng, types.TestChainID)))
			utils.OrPanic(peer.PushBlock(ctx, proposal))
		}
		// Assert that lane advanced on peer.
		return utils.TestDiff(producer.NextBlock(lane), peer.NextBlock(lane))
	}))
}

func TestProduceLocalBlockAfterRestartPreservesParentHash(t *testing.T) {
	ctx := t.Context()
	rng := utils.TestRng()
	registry, keys := epoch.GenRegistry(rng, 3)
	dir := t.TempDir()
	var headers []*types.LaneBlockHeader

	// Retain every block across two restarts without finalizing any of them.
	for range 3 {
		ds := newTestDataState(t, &data.Config{
			App:              abevm.TestEpochApp(registry),
			GenesisTimestamp: testGenesisTimestamp,
		})
		state, err := NewState(&Config{Key: keys[0], PersistentStateDir: utils.Some(dir), Signer: newTestSigner()}, ds)
		require.NoError(t, err)
		require.NoError(t, scope.Run(ctx, func(ctx context.Context, sc scope.Scope) error {
			sc.SpawnBg(func() error { return utils.IgnoreCancel(ds.Run(ctx)) })
			sc.SpawnBg(func() error {
				defer func() { utils.OrPanic(state.Close()) }()
				return utils.IgnoreCancel(state.Run(ctx))
			})
			lane := state.LocalLane().OrPanic("LocalLane")
			for range 3 {
				proposal, err := state.ProduceLocalBlock(lane, state.NextBlock(lane), types.GenPayload(rng))
				if err != nil {
					return err
				}
				headers = append(headers, proposal.Msg().Block().Header())
			}
			// Proposals become available to subscribers only after WAL flush.
			_, err := state.SubscribeLaneProposals(lane, headers[len(headers)-1].Height()).Recv(ctx)
			return err
		}))
	}
	var parent types.LaneBlockHeaderHash
	for n, header := range headers {
		require.Equal(t, types.LaneHeight(n), header.Height())
		require.Equal(t, parent, header.ParentHash())
		parent = header.Hash()
	}
}

func TestSetNextBlockToPersistDoesNotRewind(t *testing.T) {
	rng := utils.TestRng()
	registry, keys := epoch.GenRegistry(rng, 3)
	state := utils.OrPanic1(NewState(&Config{Key: keys[0], PersistentStateDir: utils.None[string](), Signer: newTestSigner()}, newTestDataState(t, &data.Config{App: abevm.TestEpochApp(registry)})))
	lane := registry.MustEpoch(0).Committee().Lane(keys[0].Public()).OrPanic("lane")

	state.setNextBlockToPersist(lane, 5)
	state.setNextBlockToPersist(lane, 3)
	for inner := range state.inner.Lock() {
		require.Equal(t, types.LaneHeight(5), inner.lanes[lane].nextBlockToPersist)
	}
	state.setNextBlockToPersist(lane, 6)
	for inner := range state.inner.Lock() {
		require.Equal(t, types.LaneHeight(6), inner.lanes[lane].nextBlockToPersist)
	}
}

func TestPushBlockRejectsWrongSigner(t *testing.T) {
	ctx := t.Context()
	rng := utils.TestRng()
	registry, keys := epoch.GenRegistry(rng, 3)

	ds := newTestDataState(t, &data.Config{App: abevm.TestEpochApp(registry)})
	state := utils.OrPanic1(NewState(&Config{Key: keys[0], PersistentStateDir: utils.Some(t.TempDir()), Signer: newTestSigner()}, ds))

	lane := registry.MustEpoch(0).Committee().Lane(keys[0].Public()).OrPanic("lane")
	// Create a block on keys[0]'s lane but sign it with keys[1].
	block := types.NewLaneBlock(types.TestChainID, lane, 0, types.GenLaneBlockHeaderHash(rng), types.GenPayload(rng))
	prop := keys[1].Sign(types.NewLaneProposal(block))

	err := state.PushBlock(ctx, prop)
	require.Error(t, err)
}

func TestPushBlockRejectsAPayloadThatDoesNotMatchTheHeader(t *testing.T) {
	ctx := t.Context()
	rng := utils.TestRng()
	registry, keys := epoch.GenRegistry(rng, 3)

	ds := newTestDataState(t, &data.Config{App: abevm.TestEpochApp(registry)})
	state := utils.OrPanic1(NewState(&Config{Key: keys[0], PersistentStateDir: utils.None[string](), Signer: newTestSigner()}, ds))

	lane := registry.MustEpoch(0).Committee().Lane(keys[0].Public()).OrPanic("lane")
	block := types.NewLaneBlock(types.TestChainID, lane, 0, types.GenLaneBlockHeaderHash(rng), types.GenEthPayload(rng, types.TestChainID))
	record := types.LaneBlockConv.Encode(block)
	record.Payload = types.PayloadConv.Encode(types.GenPayload(rng))
	replaced := utils.OrPanic1(types.LaneBlockConv.Decode(record))

	require.Error(t, state.PushBlock(ctx, keys[0].Sign(types.NewLaneProposal(replaced))))
	require.NoError(t, state.PushBlock(ctx, keys[0].Sign(types.NewLaneProposal(block))))
}

// newTestPeerLaneState returns an avail state of one validator that parses with signer, and the key and
// the lane of another validator.
func newTestPeerLaneState(t *testing.T, rng utils.Rng, signer *abevm.Signer) (*State, types.SecretKey, types.LaneID) {
	registry, keys := epoch.GenRegistry(rng, 3)
	ds := newTestDataState(t, &data.Config{App: abevm.TestEpochApp(registry)})
	state := utils.OrPanic1(NewState(&Config{Key: keys[0], PersistentStateDir: utils.None[string](), Signer: signer}, ds))
	return state, keys[1], registry.MustEpoch(0).Committee().Lane(keys[1].Public()).OrPanic("lane")
}

// withTx returns a copy of payload with tx after its transactions.
func withTx(payload *types.Payload, tx []byte) *types.Payload {
	b := payload.ToBuilder()
	b.Txs = append(slices.Clone(b.Txs), tx)
	return utils.OrPanic1(b.Build())
}

// newCountingTestSigner returns a parser of transactions on types.TestChainID that counts its sender
// recoveries.
func newCountingTestSigner() (*abevm.Signer, *abevm.TestCountingSigner) {
	recoverer := &abevm.TestCountingSigner{Signer: ethtypes.LatestSignerForChainID(big.NewInt(int64(types.TestChainID)))}
	return abevm.NewSigner(recoverer, 1024, 1), recoverer
}

func TestPushBlockRejectsABlockWithATransactionThatDoesNotParse(t *testing.T) {
	rng := utils.TestRng()
	txKey := utils.OrPanic1(crypto.ToECDSA(utils.GenBytes(rng, 32)))
	otherChain := ethtypes.LatestSignerForChainID(big.NewInt(int64(types.TestChainID) + 1))
	for _, tc := range []struct {
		name string
		tx   *ethtypes.Transaction
		raw  []byte
	}{
		{name: "malformed", raw: []byte{1}},
		{name: "no replay protection", tx: utils.OrPanic1(ethtypes.SignTx(ethtypes.NewTx(&ethtypes.LegacyTx{}), ethtypes.HomesteadSigner{}, txKey))},
		{name: "blob", tx: ethtypes.NewTx(&ethtypes.BlobTx{ChainID: uint256.NewInt(uint64(types.TestChainID))})},
		{name: "another chain", tx: utils.OrPanic1(ethtypes.SignTx(ethtypes.NewTx(&ethtypes.DynamicFeeTx{ChainID: otherChain.ChainID()}), otherChain, txKey))},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			rng := utils.TestRng()
			state, key, lane := newTestPeerLaneState(t, rng, newTestSigner())
			raw := tc.raw
			if tc.tx != nil {
				raw = utils.OrPanic1(tc.tx.MarshalBinary())
			}
			// The bad transaction follows valid ones, so one transaction rejects the whole block.
			payload := withTx(types.GenEthPayload(rng, types.TestChainID), raw)
			bad := key.Sign(types.NewLaneProposal(types.NewLaneBlock(types.TestChainID, lane, 0, types.LaneBlockHeaderHash{}, payload)))

			require.ErrorIs(t, state.PushBlock(ctx, bad), abevm.ErrTxRejected)
			// The rejected block is not stored.
			require.Equal(t, types.LaneHeight(0), state.NextBlock(lane))
			// A valid block at the same height is still accepted.
			valid := testSignedBlock(key, lane, 0, types.LaneBlockHeaderHash{}, rng)
			require.NoError(t, state.PushBlock(ctx, valid))
			got := utils.OrPanic1(state.Block(ctx, lane, 0))
			require.Equal(t, valid.Msg().Block().Header().Hash(), got.Msg().Block().Header().Hash())
		})
	}
}

func TestPushBlockDropsABlockAtAStoredHeightWithoutParsingIt(t *testing.T) {
	ctx := t.Context()
	rng := utils.TestRng()
	state, key, lane := newTestPeerLaneState(t, rng, newTestSigner())
	require.NoError(t, state.PushBlock(ctx, testSignedBlock(key, lane, 0, types.LaneBlockHeaderHash{}, rng)))

	// A parse of this block fails, so a nil error shows that no parse ran.
	payload := withTx(types.GenEthPayload(rng, types.TestChainID), []byte{1})
	malformed := key.Sign(types.NewLaneProposal(types.NewLaneBlock(types.TestChainID, lane, 0, types.LaneBlockHeaderHash{}, payload)))
	require.NoError(t, state.PushBlock(ctx, malformed))
}

func TestPushBlockStoresOneOfTwoValidBlocksPushedAtOnceAtOneHeight(t *testing.T) {
	ctx := t.Context()
	rng := utils.TestRng()
	state, key, lane := newTestPeerLaneState(t, rng, newTestSigner())
	blocks := []*types.Signed[*types.LaneProposal]{
		testSignedBlock(key, lane, 0, types.LaneBlockHeaderHash{}, rng),
		testSignedBlock(key, lane, 0, types.LaneBlockHeaderHash{}, rng),
	}

	require.NoError(t, scope.Run(ctx, func(ctx context.Context, s scope.Scope) error {
		for _, b := range blocks {
			s.Spawn(func() error { return state.PushBlock(ctx, b) })
		}
		return nil
	}))
	require.Equal(t, types.LaneHeight(1), state.NextBlock(lane))
	got := utils.OrPanic1(state.Block(ctx, lane, 0)).Msg().Block().Header().Hash()
	require.True(t, got == blocks[0].Msg().Block().Header().Hash() || got == blocks[1].Msg().Block().Header().Hash())
}

func TestPushBlockRemembersTheSendersOfAStoredBlock(t *testing.T) {
	ctx := t.Context()
	rng := utils.TestRng()
	signer, recoverer := newCountingTestSigner()
	state, key, lane := newTestPeerLaneState(t, rng, signer)
	block := testSignedBlock(key, lane, 0, types.LaneBlockHeaderHash{}, rng)
	require.NoError(t, state.PushBlock(ctx, block))
	recovered := recoverer.Calls.Load()

	// A later parse of the same transactions finds every sender in the cache.
	_, err := signer.ParseTxs(rawTxs(block.Msg().Block().Payload()))
	require.NoError(t, err)
	require.Equal(t, recovered, recoverer.Calls.Load())
}

func TestPushBlockRemembersNoSenderOfACommittedBlock(t *testing.T) {
	ctx := t.Context()
	rng := utils.TestRng()
	registry, keys := epoch.GenRegistry(rng, 3)
	ep := registry.MustEpoch(0)
	signer, recoverer := newCountingTestSigner()
	ds := newTestDataState(t, &data.Config{App: abevm.TestEpochApp(registry)})
	state := utils.OrPanic1(NewState(&Config{Key: keys[0], PersistentStateDir: utils.None[string](), Signer: signer}, ds))
	lane := ep.Committee().Lane(keys[1].Public()).OrPanic("lane")
	block := testSignedBlock(keys[1], lane, 0, types.LaneBlockHeaderHash{}, rng)
	h := block.Msg().Block().Header()
	// The data state holds a CommitQC of the block before avail receives the block.
	qc := types.BuildCommitQC(ep, keys, utils.None[*types.CommitQC](), map[types.LaneID]*types.LaneQC{lane: data.TestLaneQC(ep.EpochIndex(), keys, h)})
	require.NoError(t, ds.PushPartialBlock(ctx, types.NewFullCommitQC(qc, []*types.LaneBlockHeader{h}), nil))

	require.NoError(t, state.PushBlock(ctx, block))
	// The block is stored.
	require.Equal(t, types.LaneHeight(1), state.NextBlock(lane))
	// A later parse recovers the sender of each transaction again.
	recovered := recoverer.Calls.Load()
	_, err := signer.ParseTxs(rawTxs(block.Msg().Block().Payload()))
	require.NoError(t, err)
	require.Equal(t, recovered+uint64(len(block.Msg().Block().Payload().Txs())), recoverer.Calls.Load())
}

func TestPushBlockRemembersNoSenderOfARejectedBlock(t *testing.T) {
	ctx := t.Context()
	rng := utils.TestRng()
	signer, recoverer := newCountingTestSigner()
	state, key, lane := newTestPeerLaneState(t, rng, signer)
	valid := types.GenEthPayload(rng, types.TestChainID)
	bad := key.Sign(types.NewLaneProposal(types.NewLaneBlock(types.TestChainID, lane, 0, types.LaneBlockHeaderHash{}, withTx(valid, []byte{1}))))
	require.ErrorIs(t, state.PushBlock(ctx, bad), abevm.ErrTxRejected)
	recovered := recoverer.Calls.Load()

	// A later parse recovers the sender of each valid transaction again.
	_, err := signer.ParseTxs(rawTxs(valid))
	require.NoError(t, err)
	require.Equal(t, recovered+uint64(len(valid.Txs())), recoverer.Calls.Load())
}

func TestNewStateRestoresLaneBehindCommit(t *testing.T) {
	for _, tc := range []struct {
		name      string
		persisted int
		local     bool
	}{
		{name: "missing local blocks", local: true},
		{name: "truncated local blocks", persisted: 1, local: true},
		{name: "local blocks cover commit", persisted: 2, local: true},
		{name: "local blocks ahead of commit", persisted: 3, local: true},
		{name: "missing remote blocks"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rng := utils.TestRng()
			registry, keys := epoch.GenRegistry(rng, 2)
			ep := registry.MustEpoch(0)
			lane := ep.Committee().Lane(keys[0].Public()).OrPanic("lane")
			loaded := contiguousBlocks(keys[0], lane, 3, rng)
			blocks := make([]*types.LaneBlock, len(loaded))
			for n, b := range loaded {
				blocks[n] = b.Proposal.Msg().Block()
			}
			qc := types.BuildCommitQC(ep, keys, utils.None[*types.CommitQC](), map[types.LaneID]*types.LaneQC{
				lane: data.TestLaneQC(ep.EpochIndex(), keys, blocks[1].Header()),
			})
			dir := t.TempDir()
			persistTestLocalBlocks(t, dir, keys[0], blocks[:tc.persisted])
			cp, _, err := persist.NewCommitQCPersister(utils.Some(dir))
			require.NoError(t, err)
			require.NoError(t, cp.PruneAndPersist(ep.RoadRange().First, []*types.CommitQC{qc}))
			require.NoError(t, cp.Close())
			key := keys[1]
			if tc.local {
				key = keys[0]
			}
			ds := newTestDataState(t, &data.Config{App: abevm.TestEpochApp(registry)})
			state, err := NewState(&Config{Key: key, PersistentStateDir: utils.Some(dir), Signer: newTestSigner()}, ds)
			require.NoError(t, err)
			require.Equal(t, types.LaneHeight(tc.persisted), state.NextBlock(lane))
			require.Equal(t, utils.Some(qc), state.ConsensusSpec().Load().CommitQC)
			if tc.local {
				proposal, err := state.ProduceLocalBlock(lane, state.NextBlock(lane), types.GenPayload(rng))
				require.NoError(t, err)
				var parent types.LaneBlockHeaderHash
				if tc.persisted > 0 {
					parent = blocks[tc.persisted-1].Header().Hash()
				}
				require.Equal(t, parent, proposal.Msg().Block().Header().ParentHash())
			}
			require.NoError(t, state.Close())
		})
	}
}

func TestNewStateWithPersistence(t *testing.T) {
	rng := utils.TestRng()
	registry, keys := epoch.GenRegistry(rng, 4)
	ep0 := registry.MustEpoch(0)
	t.Run("empty dir loads fresh state", func(t *testing.T) {
		dir := t.TempDir()
		ds := newTestDataState(t, &data.Config{App: abevm.TestEpochApp(registry)})

		state, err := NewState(&Config{Key: keys[0], PersistentStateDir: utils.Some(dir), Signer: newTestSigner()}, ds)
		require.NoError(t, err)

		// Road queues start at the registry's first road.
		require.Equal(t, ep0.RoadRange().First, state.First())
	})

	t.Run("loads persisted blocks", func(t *testing.T) {
		dir := t.TempDir()
		ds := newTestDataState(t, &data.Config{App: abevm.TestEpochApp(registry)})
		lane := ep0.Committee().Lane(keys[0].Public()).OrPanic("lane")

		// Persist blocks using BlockPersister.
		bp, _, err := persist.NewBlockPersister(utils.Some(dir))
		require.NoError(t, err)

		var parent types.LaneBlockHeaderHash
		for n := range types.LaneHeight(3) {
			block := types.NewLaneBlock(types.TestChainID, lane, n, parent, types.GenPayload(rng))
			signed := keys[0].Sign(types.NewLaneProposal(block))
			parent = block.Header().Hash()
			require.NoError(t, bp.PruneAndPersist(
				lane,
				0,
				[]*types.Signed[*types.LaneProposal]{signed},
			))
		}

		// Release the seeding persister's WAL locks before NewState opens the same directory.
		require.NoError(t, bp.Close())

		// Now construct state — it should load the blocks.
		state, err := NewState(&Config{Key: keys[0], PersistentStateDir: utils.Some(dir), Signer: newTestSigner()}, ds)
		require.NoError(t, err)

		require.Equal(t, types.LaneHeight(3), state.NextBlock(lane))
	})

	t.Run("loads persisted commitQCs", func(t *testing.T) {
		dir := t.TempDir()
		ds := newTestDataState(t, &data.Config{App: abevm.TestEpochApp(registry)})

		// Persist CommitQCs to disk.
		cp, _, err := persist.NewCommitQCPersister(utils.Some(dir))
		require.NoError(t, err)

		qcs := make([]*types.CommitQC, 3)
		prev := utils.None[*types.CommitQC]()
		for i := range qcs {
			qcs[i] = types.BuildCommitQC(ep0, keys, prev, nil)
			prev = utils.Some(qcs[i])
			require.NoError(t, cp.PruneAndPersist(ep0.RoadRange().First, []*types.CommitQC{qcs[i]}))
		}

		// Release the seeding persister's WAL locks before NewState opens the same directory.
		require.NoError(t, cp.Close())

		state, err := NewState(&Config{Key: keys[0], PersistentStateDir: utils.Some(dir), Signer: newTestSigner()}, ds)
		require.NoError(t, err)

		// All 3 commitQCs should be loaded (no AppQC to skip past).
		require.Equal(t, ep0.RoadRange().First, state.First())
		// ConsensusSpec should contain the last loaded CommitQC.
		require.NoError(t, utils.TestDiff(utils.Some(qcs[2]), state.ConsensusSpec().Load().CommitQC))
	})

	t.Run("non-contiguous commitQC files return error", func(t *testing.T) {
		dir := t.TempDir()

		// Build 6 sequential CommitQCs from the registry's first road.
		allQCs := make([]*types.CommitQC, 6)
		prev := utils.None[*types.CommitQC]()
		for i := range allQCs {
			allQCs[i] = types.BuildCommitQC(ep0, keys, prev, nil)
			prev = utils.Some(allQCs[i])
		}

		// Persist the first three QCs contiguously, then try to skip to the sixth.
		// Persist enforces strict sequential order, so the gap
		// is caught at write time rather than at load time.
		cp, _, err := persist.NewCommitQCPersister(utils.Some(dir))
		require.NoError(t, err)
		for i := range 3 {
			require.NoError(t, cp.PruneAndPersist(ep0.RoadRange().First, []*types.CommitQC{allQCs[i]}))
		}
		err = cp.PruneAndPersist(ep0.RoadRange().First, []*types.CommitQC{allQCs[5]})
		require.Error(t, err)
		require.Contains(t, err.Error(), "out of sequence")
		require.NoError(t, cp.Close())
	})
}

// TestRestartRestoresCommitQCPastAnchorEpoch verifies that a CommitQC persisted in the epoch after
// the anchor is restored as the consensus tip.
func TestRestartRestoresCommitQCPastAnchorEpoch(t *testing.T) {
	rng := utils.TestRng()
	registry, keys := epoch.GenRegistryThrough(rng, 3, 3)
	proposal, blocks := types.ProposalAtBlocks(registry.MustEpoch(2), types.View{Height: registry.LastRoad(2)}, 1)
	prepare := types.BuildPrepareQC(keys, proposal)
	votes := make([]*types.Signed[*types.CommitVote], len(keys))
	for i, key := range keys {
		votes[i] = key.Sign(types.NewCommitVote(prepare))
	}
	qc := types.NewCommitQC(votes)
	full := types.NewFullCommitQC(qc, []*types.LaneBlockHeader{blocks[0].Header()})
	store := blockstore.NewTestStore(t)
	t.Cleanup(func() { _ = store.Close() })
	require.NoError(t, store.WriteBlock(t.Context(), types.NewRoadBlock(full, blocks)))
	app := types.NewAppProposal(types.TestChainID, qc.View(), types.GenAppHash(rng))
	require.NoError(t, store.WriteAppProposal(app))
	require.NoError(t, store.WriteAppQC(t.Context(), data.TestAppQC(keys, app)))
	require.NoError(t, store.Flush())

	ds, err := data.NewState(&data.Config{App: abevm.TestEpochApp(registry), GenesisTimestamp: testGenesisTimestamp}, store)
	require.NoError(t, err)
	tip := types.BuildCommitQC(registry.MustEpoch(3), keys, utils.Some(qc), nil)
	dir := t.TempDir()
	cp, _, err := persist.NewCommitQCPersister(utils.Some(dir))
	require.NoError(t, err)
	require.NoError(t, cp.PruneAndPersist(tip.Height(), []*types.CommitQC{tip}))
	require.NoError(t, cp.Close())

	state, err := NewState(&Config{Key: keys[0], PersistentStateDir: utils.Some(dir), Signer: newTestSigner()}, ds)
	require.NoError(t, err)
	t.Cleanup(func() { _ = state.Close() })
	spec := state.ConsensusSpec().Load()
	require.Equal(t, types.EpochIndex(3), spec.Epoch.EpochIndex())
	require.Equal(t, utils.Some(tip), spec.CommitQC)
}

func TestFullCommitQCAfterMismatchingLaneQC(t *testing.T) {
	rng := utils.TestRng()
	registry, keys := epoch.GenRegistry(rng, 7)
	epoch := registry.MustEpoch(0)
	ds := newTestDataState(t, &data.Config{App: abevm.TestEpochApp(registry)})
	state := utils.OrPanic1(NewState(&Config{Key: keys[0], PersistentStateDir: utils.None[string](), Signer: newTestSigner()}, ds))
	defer func() { _ = state.Close() }()
	lane := state.LocalLane().OrPanic("lane")
	b1keys := types.TestKeysWithWeight(epoch.Committee(), keys, epoch.Committee().LaneQuorum())
	b2keys := keys
	require.True(t, len(b2keys) > 0, "need at least 1 validator outside of lane quorum for this test")
	// Conflicting blocks.
	b1 := types.NewLaneBlock(types.TestChainID, lane, 0, types.LaneBlockHeaderHash{}, types.GenPayload(rng))
	b2 := types.NewLaneBlock(types.TestChainID, lane, 0, types.LaneBlockHeaderHash{}, types.GenPayload(rng))

	require.NoError(t, scope.Run(t.Context(), func(ctx context.Context, sc scope.Scope) error {
		sc.SpawnBgNamed("data.Run", func() error { return utils.IgnoreCancel(ds.Run(ctx)) })
		sc.SpawnBgNamed("avail.Run", func() error { return utils.IgnoreCancel(state.Run(ctx)) })

		// Collect b1 LaneQC locally.
		for _, vote := range makeLaneVotes(epoch.EpochIndex(), b1keys, b1.Header()) {
			if err := state.PushVote(ctx, vote); err != nil {
				return err
			}
		}
		localQCs := utils.OrPanic1(state.GetLaneQCs(state.ConsensusSpec().Load().Height())).OrPanic("current consensus height")
		if err := utils.TestDiff(b1.Header(), localQCs[lane].Header()); err != nil {
			return err
		}

		// b2 LaneQC gets constructed and finalized remotely. Then pushed to state.
		remoteQC := data.TestLaneQC(epoch.EpochIndex(), b2keys, b2.Header())
		qc := types.BuildCommitQC(epoch, keys, utils.None[*types.CommitQC](), map[types.LaneID]*types.LaneQC{lane: remoteQC})
		if err := qc.Verify(epoch, utils.None[*types.CommitQC]()); err != nil {
			return err
		}
		if err := state.PushCommitQC(ctx, qc); err != nil {
			return err
		}

		// A single LaneVote for the remote LaneQC arrives late.
		if err := state.PushVote(ctx, b2keys[len(b1keys)].Sign(types.NewLaneVote(epoch.EpochIndex(), b2.Header()))); err != nil {
			return err
		}
		// FullCommitQC should be successfully reconstructed from just this 1 vote.
		fullQC, err := state.fullCommitQC(ctx, qc.Height())
		if err != nil {
			return err
		}
		if err := utils.TestDiff(qc.Header(), fullQC.QC().Header()); err != nil {
			return err
		}
		return fullQC.Verify(epoch, utils.None[*types.CommitQC]())
	}))
}

func TestFullCommitQCCollectsPreviousEpochVotes(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx := t.Context()
		rng := utils.TestRng()
		registry, keys := epoch.GenRegistry(rng, 4)
		newKeys := []types.SecretKey{keys[0], keys[1], keys[2], types.GenSecretKey(rng)}
		weights := map[types.PublicKey]uint64{}
		for _, key := range newKeys {
			weights[key.Public()] = 1
		}
		require.NoError(t, registry.PushEpoch(0, weights))
		ep, next := registry.MustEpoch(1), registry.MustEpoch(2)
		ds := newTestDataStateAtRoad(t, rng, registry, keys, registry.LastRoad(1)-1)
		state := utils.OrPanic1(NewState(&Config{Key: keys[0], PersistentStateDir: utils.None[string](), Signer: newTestSigner()}, ds))
		defer func() { require.NoError(t, state.Close()) }()
		prev := state.ConsensusSpec().Load().CommitQC
		lane := state.LocalLane().OrPanic("lane")
		n := types.LaneRangeOpt(prev, lane).Next()
		first := types.NewLaneBlock(types.TestChainID, lane, n, types.LaneBlockHeaderHash{}, types.GenPayload(rng)).Header()
		last := types.NewLaneBlock(types.TestChainID, lane, n+1, first.Hash(), types.GenPayload(rng)).Header()
		qc := types.BuildCommitQC(ep, keys, prev, map[types.LaneID]*types.LaneQC{
			lane: data.TestLaneQC(ep.EpochIndex(), keys, last),
		})
		require.Equal(t, registry.LastRoad(1), qc.Height())
		require.NoError(t, qc.Verify(ep, prev))

		// Retain one header before persistence advances the applied epoch.
		firstVote := keys[0].Sign(types.NewLaneVote(ep.EpochIndex(), first))
		require.NoError(t, state.PushVote(ctx, firstVote))
		require.NoError(t, state.PushCommitQC(ctx, qc))
		state.markCommitQCsPersisted(qc)
		require.Equal(t, next, state.ConsensusSpec().Load().Epoch)

		// Current-epoch votes for conflicting headers occupy separate collections.
		otherFirst := types.NewLaneBlock(types.TestChainID, lane, n, types.LaneBlockHeaderHash{}, types.GenPayload(rng)).Header()
		otherLast := types.NewLaneBlock(types.TestChainID, lane, n+1, otherFirst.Hash(), types.GenPayload(rng)).Header()
		for _, h := range []*types.LaneBlockHeader{otherFirst, otherLast} {
			for _, vote := range makeLaneVotes(next.EpochIndex(), newKeys, h) {
				require.NoError(t, state.PushVote(ctx, vote))
			}
		}
		for inner := range state.inner.Lock() {
			oldVotes := inner.lanes[lane].votes[ep.EpochIndex()]
			require.Equal(t, map[types.PublicKey]struct{}{keys[0].Public(): {}}, oldVotes.q[n].byKey)
			require.Equal(t, map[types.LaneBlockHeaderHash]*voteSet[*types.Signed[*types.LaneVote]]{
				first.Hash(): {
					weight: ep.Committee().Weight(keys[0].Public()),
					votes:  []*types.Signed[*types.LaneVote]{firstVote},
				},
			}, oldVotes.q[n].byHash)
			require.False(t, oldVotes.q[n].qc.IsPresent())
			votes := inner.lanes[lane].votes[next.EpochIndex()]
			require.NoError(t, votes.q[n].qc.OrPanic("current epoch QC").Verify(next))
		}

		var full *types.FullCommitQC
		done := false
		require.NoError(t, scope.Run(ctx, func(ctx context.Context, sc scope.Scope) error {
			sc.Spawn(func() error {
				var err error
				full, err = state.fullCommitQC(ctx, qc.Height())
				done = true
				return err
			})
			synctest.Wait()
			if done {
				return fmt.Errorf("FullCommitQC must wait for the missing previous-epoch header")
			}
			// The departing validator's late vote supplies the missing header.
			if err := state.PushVote(ctx, keys[3].Sign(types.NewLaneVote(ep.EpochIndex(), last))); err != nil {
				return err
			}
			synctest.Wait()
			if !done {
				return fmt.Errorf("FullCommitQC did not complete after the previous-epoch vote")
			}
			return nil
		}))
		require.Equal(t, []*types.LaneBlockHeader{first, last}, full.Headers())
		require.NoError(t, full.Verify(ep, prev))

		// Anchor pruning removes both epochs' collections for the executed blocks.
		for inner, ctrl := range state.inner.Lock() {
			inner.setAnchor(data.Anchor{
				First: utils.Some(data.AnchorFirst{
					CommitQC: qc,
					AppQC:    data.TestAppQC(keys, types.NewAppProposal(types.TestChainID, qc.View(), types.AppHash{})),
				}),
				Epochs: [2]*types.Epoch{ep, next},
			})
			for _, epochIndex := range []types.EpochIndex{ep.EpochIndex(), next.EpochIndex()} {
				require.Empty(t, inner.lanes[lane].votes[epochIndex].q)
			}
			ctrl.Updated()
		}
	})
}

func TestPushCommitQC_MidEpochNoWait(t *testing.T) {
	rng := utils.TestRng()
	registry, keys := epoch.GenRegistry(rng, 4)
	state := utils.OrPanic1(NewState(&Config{Key: keys[0], PersistentStateDir: utils.None[string](), Signer: newTestSigner()}, newTestDataState(t, &data.Config{App: abevm.TestEpochApp(registry)})))
	// Anchor: LastRoad(0). Spec: epoch 1's first road, already in epoch 1.
	require.NoError(t, TestAdvanceToEpoch(t.Context(), state, keys, registry, 1))
	ep := registry.MustEpoch(1)
	// Epoch 2 is missing, but accepting a CommitQC inside epoch 1 must not wait for it.
	prev := testAnchorAt(registry.MustEpoch(0), ep, keys, registry.LastRoad(0)).CommitQC()
	qc := types.BuildCommitQC(ep, keys, prev, nil)
	require.Equal(t, ep.RoadRange().First, qc.Height())
	leader := ep.Committee().Leader(qc.View()).ED25519().Address().String()
	commits := gathered(t, "tendermint_internal_autobahn_consensus_commits", map[string]string{"leader": leader})
	require.NoError(t, state.PushCommitQC(t.Context(), qc))
	require.Equal(t, commits+1, gathered(t, "tendermint_internal_autobahn_consensus_commits", map[string]string{"leader": leader}))
	// Admission advances the road buffer to epoch 1's first road + 1, before persistence.
	require.Equal(t, ep.RoadRange().First+1, nextRoad(state))
}

func TestPushCommitQC_StaleAfterAdvanceSoftDrops(t *testing.T) {
	rng := utils.TestRng()
	registry, keys := epoch.GenRegistry(rng, 4)
	ds := newTestDataState(t, &data.Config{App: abevm.TestEpochApp(registry)})
	state, err := NewState(&Config{Key: keys[0], PersistentStateDir: utils.None[string](), Signer: newTestSigner()}, ds)
	require.NoError(t, err)

	ep1 := registry.MustEpoch(1)
	require.NoError(t, TestAdvanceToEpoch(t.Context(), state, keys, registry, ep1.EpochIndex()))

	ep0 := registry.MustEpoch(0)
	before := nextRoad(state)
	qc0 := types.BuildCommitQC(ep0, keys, utils.None[*types.CommitQC](), nil)
	require.Equal(t, types.EpochIndex(0), qc0.View().EpochIndex)
	require.NoError(t, state.PushCommitQC(t.Context(), qc0))
	require.Equal(t, before, nextRoad(state))
}

func TestAdvanceRequiresAnchorAndSeal(t *testing.T) {
	rng := utils.TestRng()
	registry, keys := epoch.GenRegistry(rng, 3)
	ep0 := types.NewEpoch(0, 1, registry.MustEpoch(0).Committee(), types.TestEpochParams(2))
	ep1 := types.NewEpoch(1, 3, registry.MustEpoch(1).Committee(), types.TestEpochParams(2))
	ep2 := types.NewEpoch(2, 5, registry.MustEpoch(1).Committee(), types.TestEpochParams(2))
	// epochs: [1,3),[3,5),[5,7). qc0 through qc3 cover roads 1 through 4.
	qc0 := types.BuildCommitQC(ep0, keys, utils.None[*types.CommitQC](), nil)
	qc1 := types.BuildCommitQC(ep0, keys, utils.Some(qc0), nil)
	qc2 := types.BuildCommitQC(ep1, keys, utils.Some(qc1), nil)
	qc3 := types.BuildCommitQC(ep1, keys, utils.Some(qc2), nil)
	anchor := data.Anchor{Epochs: [2]*types.Epoch{ep0, ep1}}
	i, err := newInner(anchor, testGenesisTimestamp, &loadedState{commitQCs: []*types.CommitQC{qc0, qc1, qc2, qc3}})
	require.NoError(t, err)
	// Road 4 seals epoch 1, but the spec cannot advance to 5 while epoch 2 is missing.
	require.Equal(t, ep1, i.applied())
	require.Equal(t, utils.Some(qc2), i.consensusSpec.Load().CommitQC)
	// advance should be a noop while epoch 2 is missing.
	spec := i.consensusSpec.Load()
	i.advance()
	require.Equal(t, spec, i.consensusSpec.Load())
	// Moving the anchor to road 3 exposes epoch 2; persisted qc3 now justifies spec 5.
	anchor = data.Anchor{Epochs: [2]*types.Epoch{ep1, ep2}, First: utils.Some(data.AnchorFirst{CommitQC: qc2, AppQC: data.TestAppQC(keys, types.NewAppProposal(types.TestChainID, qc2.View(), nil))})}
	i.setAnchor(anchor)
	require.Equal(t, ep2, i.applied())
	require.Equal(t, utils.Some(qc3), i.consensusSpec.Load().CommitQC)
	// With the same anchor but no persisted qc3, the spec stays at road 4 in epoch 1.
	beforeSeal, err := newInner(anchor, testGenesisTimestamp, &loadedState{})
	require.NoError(t, err)
	require.Equal(t, ep1, beforeSeal.applied())
	require.Equal(t, utils.Some(qc2), beforeSeal.consensusSpec.Load().CommitQC)
}

// deriveEpochs derives epochs through through into registry and returns epochs 0 through through.
// The registry retains only its newest three epochs, so each epoch is captured as it is derived.
func deriveEpochs(t *testing.T, registry *epoch.TestRegistry, keys []types.SecretKey, through types.EpochIndex) []*types.Epoch {
	t.Helper()
	epochs := slices.Clone(registry.Epochs())
	weights := map[types.PublicKey]uint64{}
	for _, key := range keys {
		weights[key.Public()] = 1000
	}
	for idx := types.EpochIndex(2); idx <= through; idx++ {
		require.NoError(t, registry.PushEpoch(idx-2, weights))
		epochs = append(epochs, registry.MustEpoch(idx))
	}
	return epochs
}

// anchorWalk is the Anchor sequence data publishes as it certifies the last
// road of epochs 0 through 2, where epochs[i] is epoch i.
func anchorWalk(t *testing.T, epochs []*types.Epoch, keys []types.SecretKey) []data.Anchor {
	t.Helper()
	var anchors []data.Anchor
	for m := range 3 {
		ep := epochs[m]
		last := ep.RoadRange().Next - 1
		qc := types.BuildCommitQC(ep, keys, utils.Some(tipLink(ep, keys[0], last-1)), nil)
		require.Equal(t, last, qc.Height())
		anchors = append(anchors, data.Anchor{First: utils.Some(data.AnchorFirst{
			CommitQC: qc,
			AppQC:    data.TestAppQC(keys, types.NewAppProposal(types.TestChainID, qc.View(), types.AppHash{})),
		}), Epochs: [2]*types.Epoch{ep, epochs[m+1]}})
	}
	return anchors
}

func pruneToAnchors(state *State, anchors []data.Anchor) *types.CommitQC {
	for _, a := range anchors {
		for inner, ctrl := range state.inner.Lock() {
			inner.setAnchor(a)
			ctrl.Updated()
		}
	}
	return anchors[len(anchors)-1].CommitQC().OrPanic("anchor")
}

func requireSpec(t *testing.T, state *State, qc *types.CommitQC, idx types.EpochIndex) {
	t.Helper()
	spec := state.ConsensusSpec().Load()
	require.Equal(t, qc.Height()+1, spec.Height())
	require.Equal(t, idx, spec.Epoch.EpochIndex())
}

func TestPruneAdvancesConsensusSpec(t *testing.T) {
	for _, withTip := range []bool{false, true} {
		t.Run(fmt.Sprint(withTip), func(t *testing.T) {
			rng := utils.TestRng()
			registry, keys := epoch.GenRegistry(rng, 3)
			state := utils.OrPanic1(NewState(&Config{Key: keys[0], PersistentStateDir: utils.None[string](), Signer: newTestSigner()}, newTestDataState(t, &data.Config{App: abevm.TestEpochApp(registry)})))
			if withTip {
				qc := types.BuildCommitQC(registry.MustEpoch(0), keys, utils.None[*types.CommitQC](), nil)
				require.NoError(t, state.PushCommitQC(t.Context(), qc))
				state.markCommitQCsPersisted(qc)
			}
			anchors := anchorWalk(t, deriveEpochs(t, registry, keys, 3), keys)
			qc := pruneToAnchors(state, anchors[:2])
			requireSpec(t, state, qc, 2)
			qc = pruneToAnchors(state, anchors[2:])
			requireSpec(t, state, qc, 3)
		})
	}
}

func TestMarkCommitQCsPersistedDoesNotRewindSpecAfterPrune(t *testing.T) {
	rng := utils.TestRng()
	registry, keys := epoch.GenRegistry(rng, 2)
	ds := newTestDataState(t, &data.Config{App: abevm.TestEpochApp(registry)})
	state, err := NewState(&Config{Key: keys[0], PersistentStateDir: utils.None[string](), Signer: newTestSigner()}, ds)
	require.NoError(t, err)
	epochs := deriveEpochs(t, registry, keys, 3)
	qc0 := types.BuildCommitQC(epochs[0], keys, utils.None[*types.CommitQC](), nil)
	require.NoError(t, state.PushCommitQC(t.Context(), qc0))
	state.markCommitQCsPersisted(qc0)
	qc := pruneToAnchors(state, anchorWalk(t, epochs, keys))
	spec := state.ConsensusSpec().Load()
	require.Equal(t, utils.Some(qc), spec.CommitQC)
	state.markCommitQCsPersisted(qc0)
	require.Equal(t, spec, state.ConsensusSpec().Load())
}

func TestPushVoteWaitsForAnchorEpoch(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx := t.Context()
		rng := utils.TestRng()
		registry, keys := epoch.GenRegistry(rng, 1)
		joiner := types.GenSecretKey(rng)
		require.NoError(t, registry.PushEpoch(0, map[types.PublicKey]uint64{keys[0].Public(): 1, joiner.Public(): 1}))
		ep := registry.MustEpoch(2)
		state := utils.OrPanic1(NewState(&Config{Key: joiner, PersistentStateDir: utils.None[string](), Signer: newTestSigner()}, newTestDataState(t, &data.Config{App: abevm.TestEpochApp(registry)})))
		defer func() { require.NoError(t, state.Close()) }()
		lane := ep.Committee().Lane(joiner.Public()).OrPanic("joining lane")
		header := types.NewLaneBlock(types.TestChainID, lane, 0, types.LaneBlockHeaderHash{}, types.GenPayload(rng)).Header()
		vote := joiner.Sign(types.NewLaneVote(ep.EpochIndex(), header))
		done := false
		require.NoError(t, scope.Run(ctx, func(ctx context.Context, sc scope.Scope) error {
			sc.Spawn(func() error {
				if err := state.PushVote(ctx, vote); err != nil {
					return err
				}
				done = true
				return nil
			})
			synctest.Wait()
			if done {
				return fmt.Errorf("vote completed before anchor coverage")
			}
			for inner, ctrl := range state.inner.Lock() {
				inner.setAnchor(data.Anchor{Epochs: [2]*types.Epoch{registry.MustEpoch(1), ep}})
				ctrl.Updated()
			}
			synctest.Wait()
			if !done {
				return fmt.Errorf("vote did not complete after anchor coverage")
			}
			return nil
		}))
		require.Equal(t, types.EpochIndex(1), state.ConsensusSpec().Load().Epoch.EpochIndex())
		require.False(t, state.LocalLane().IsPresent())
		for inner := range state.inner.Lock() {
			votes := inner.lanes[lane].votes[ep.EpochIndex()]
			require.Equal(t, map[types.PublicKey]struct{}{joiner.Public(): {}}, votes.q[0].byKey)
			require.NoError(t, votes.q[0].qc.OrPanic("joining epoch QC").Verify(ep))
		}
	})
}

func TestBlockVotes_EpochAdvance(t *testing.T) {
	ctx := t.Context()
	rng := utils.TestRng()
	registry, keys := epoch.GenRegistry(rng, 4)
	newKeys := []types.SecretKey{keys[0], keys[1], keys[2], types.GenSecretKey(rng)}
	weights := map[types.PublicKey]uint64{}
	for _, key := range newKeys {
		weights[key.Public()] = 1
	}
	require.NoError(t, registry.PushEpoch(0, weights))
	state := utils.OrPanic1(NewState(&Config{Key: keys[0], PersistentStateDir: utils.None[string](), Signer: newTestSigner()}, newTestDataState(t, &data.Config{App: abevm.TestEpochApp(registry)})))
	defer func() { require.NoError(t, state.Close()) }()
	lane := state.LocalLane().OrPanic("lane")
	header := types.NewLaneBlock(types.TestChainID, lane, 0, types.LaneBlockHeaderHash{}, types.GenPayload(rng)).Header()

	// Send all old votes and check the QC.
	oldVotes := makeLaneVotes(0, keys, header)
	for _, vote := range oldVotes {
		require.NoError(t, state.PushVote(ctx, vote))
	}
	qcs := utils.OrPanic1(state.GetLaneQCs(state.ConsensusSpec().Load().Height())).OrPanic("current consensus height")
	require.Equal(t, header, qcs[lane].Header())
	require.NoError(t, qcs[lane].Verify(registry.MustEpoch(0)))

	// Advance past epoch 0's retention window. Pruned votes are ignored on reinsert.
	require.NoError(t, TestAdvanceToEpoch(ctx, state, keys, registry, 2))
	for _, vote := range oldVotes {
		require.NoError(t, state.PushVote(ctx, vote))
	}
	for inner := range state.inner.Lock() {
		_, retained := inner.lanes[lane].votes[0]
		require.False(t, retained)
		require.Equal(t, 0, inner.lanes[lane].votes[2].Len())
		require.Empty(t, inner.lanes[lane].votes[2].q)
	}

	// Send all new votes and check the QC.
	for _, vote := range makeLaneVotes(2, newKeys, header) {
		require.NoError(t, state.PushVote(ctx, vote))
	}
	qcs = utils.OrPanic1(state.GetLaneQCs(state.ConsensusSpec().Load().Height())).OrPanic("current consensus height")
	require.Equal(t, header, qcs[lane].Header())
	require.NoError(t, qcs[lane].Verify(registry.MustEpoch(2)))
}

func TestEpochPruningUnblocksVoteAndHeaderWaits(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx := t.Context()
		rng := utils.TestRng()
		registry, keys := epoch.GenRegistryThrough(rng, 1, 2)
		ep := registry.MustEpoch(0)
		state := utils.OrPanic1(NewState(&Config{Key: keys[0], PersistentStateDir: utils.None[string](), Signer: newTestSigner()}, newTestDataState(t, &data.Config{App: abevm.TestEpochApp(registry)})))
		defer func() { require.NoError(t, state.Close()) }()
		lane := state.LocalLane().OrPanic("lane")
		first := types.NewLaneBlock(types.TestChainID, lane, 0, types.LaneBlockHeaderHash{}, types.GenPayload(rng)).Header()
		future := types.NewLaneBlock(types.TestChainID, lane, types.LaneHeight(ep.Params().LaneBufferCap()), types.GenLaneBlockHeaderHash(rng), types.GenPayload(rng)).Header()
		vote := keys[0].Sign(types.NewLaneVote(ep.EpochIndex(), future))
		var oldVotes *queue[types.LaneHeight, *blockVotes]
		for inner := range state.inner.Lock() {
			oldVotes = inner.lanes[lane].votes[ep.EpochIndex()]
		}
		voteDone, headersDone := false, false
		require.NoError(t, scope.Run(ctx, func(ctx context.Context, sc scope.Scope) error {
			sc.Spawn(func() error {
				if err := state.PushVote(ctx, vote); err != nil {
					return err
				}
				voteDone = true
				return nil
			})
			sc.Spawn(func() error {
				_, err := state.headers(ctx, ep.EpochIndex(), types.NewLaneRange(lane, 0, utils.Some(first)))
				if !errors.Is(err, types.ErrPruned) {
					return fmt.Errorf("headers(): got %v, want %v", err, types.ErrPruned)
				}
				headersDone = true
				return nil
			})
			synctest.Wait()
			if voteDone || headersDone {
				return fmt.Errorf("vote and header collection must wait before pruning")
			}
			if err := TestAdvanceToEpoch(ctx, state, keys, registry, 2); err != nil {
				return err
			}
			synctest.Wait()
			if !voteDone || !headersDone {
				return fmt.Errorf("epoch pruning did not unblock vote and header collection")
			}
			return nil
		}))
		require.Empty(t, oldVotes.q)
	})
}

func TestHeadersRejectsUnretainedLane(t *testing.T) {
	rng := utils.TestRng()
	registry, keys := epoch.GenRegistry(rng, 1)
	ep := registry.MustEpoch(0)
	state := utils.OrPanic1(NewState(&Config{Key: keys[0], PersistentStateDir: utils.None[string](), Signer: newTestSigner()}, newTestDataState(t, &data.Config{App: abevm.TestEpochApp(registry)})))
	defer func() { require.NoError(t, state.Close()) }()
	lane := types.GenLaneID(rng)
	header := types.NewLaneBlock(types.TestChainID, lane, 0, types.LaneBlockHeaderHash{}, types.GenPayload(rng)).Header()
	_, err := state.headers(t.Context(), ep.EpochIndex(), types.NewLaneRange(lane, 0, utils.Some(header)))
	require.ErrorIs(t, err, types.ErrPruned)
}

// Road blocks B, C and B', C' finalize the same lane blocks, split differently across the two roads,
// so C and C' end every lane at the same lane block. D, certified after C, is not admitted after C'.
func TestPushCommitQCRejectsARoadFromAnotherHistory(t *testing.T) {
	rng := utils.TestRng()
	registry, keys := epoch.GenRegistry(rng, 4)
	ep := registry.MustEpoch(1)
	a := testAnchorAt(registry.MustEpoch(0), ep, keys, registry.LastRoad(0)).CommitQC()
	lane0, lane1 := ep.Committee().Lanes().At(0), ep.Committee().Lanes().At(1)

	b, _ := data.TestCommitQCOnLane(ep, keys, a, lane0)
	c, _ := data.TestCommitQCOnLane(ep, keys, utils.Some(b.QC()), lane1)
	bFork, _ := data.TestCommitQCOnLane(ep, keys, a, lane1)
	cFork, _ := data.TestCommitQCOnLane(ep, keys, utils.Some(bFork.QC()), lane0)
	d, _ := data.TestCommitQCOnLane(ep, keys, utils.Some(c.QC()), lane0)
	for lane := range ep.Committee().Lanes().All() {
		require.Equal(t, c.Header().LaneRange(lane).Next(), cFork.Header().LaneRange(lane).Next())
	}
	newState := func() *State {
		state := utils.OrPanic1(NewState(&Config{Key: keys[0], PersistentStateDir: utils.None[string](), Signer: newTestSigner()}, newTestDataState(t, &data.Config{App: abevm.TestEpochApp(registry)})))
		require.NoError(t, TestAdvanceToEpoch(t.Context(), state, keys, registry, 1))
		return state
	}

	honest := newState()
	for _, qc := range []*types.FullCommitQC{b, c, d} {
		require.NoError(t, honest.PushCommitQC(t.Context(), qc.QC()))
	}
	require.Equal(t, d.Height()+1, nextRoad(honest))

	fork := newState()
	require.NoError(t, fork.PushCommitQC(t.Context(), bFork.QC()))
	require.NoError(t, fork.PushCommitQC(t.Context(), cFork.QC()))
	require.ErrorIs(t, fork.PushCommitQC(t.Context(), d.QC()), types.ErrParentMismatch)
	require.Equal(t, cFork.Height()+1, nextRoad(fork))
}

// roadWithForgedParent returns the CommitQC of the road after parentHeight, built on a parent
// CommitQC that no honest chain holds at that height.
func roadWithForgedParent(ep *types.Epoch, keys []types.SecretKey, parentHeight types.RoadHeight) *types.CommitQC {
	at := types.NewEpoch(ep.EpochIndex(), parentHeight, ep.Committee(), ep.Params())
	parent := types.BuildCommitQC(at, keys, utils.None[*types.CommitQC](), nil)
	qc, _ := data.TestCommitQCOnLane(ep, keys, utils.Some(parent), ep.Committee().Lanes().At(0))
	return qc.QC()
}

// The first road block of the chain names no parent, so one that names a parent is not admitted.
func TestPushCommitQCRejectsAParentOnTheFirstRoadOfTheChain(t *testing.T) {
	rng := utils.TestRng()
	registry, keys := epoch.GenRegistry(rng, 4)
	ep := registry.MustEpoch(0)
	state := utils.OrPanic1(NewState(&Config{Key: keys[0], PersistentStateDir: utils.None[string](), Signer: newTestSigner()}, newTestDataState(t, &data.Config{App: abevm.TestEpochApp(registry)})))
	bad := roadWithForgedParent(ep, keys, ep.RoadRange().First-1)
	require.Equal(t, ep.RoadRange().First, bad.Height())
	require.ErrorIs(t, state.PushCommitQC(t.Context(), bad), types.ErrParentMismatch)
	require.Equal(t, ep.RoadRange().First, nextRoad(state))
}

// The first road block after the anchor must name the anchor CommitQC as its parent.
func TestPushCommitQCRejectsAWrongParentAfterTheAnchor(t *testing.T) {
	rng := utils.TestRng()
	registry, keys := epoch.GenRegistry(rng, 4)
	ep := registry.MustEpoch(1)
	anchorHeight := registry.LastRoad(0)
	state := utils.OrPanic1(NewState(&Config{Key: keys[0], PersistentStateDir: utils.None[string](), Signer: newTestSigner()}, newTestDataState(t, &data.Config{App: abevm.TestEpochApp(registry)})))
	require.NoError(t, TestAdvanceToEpoch(t.Context(), state, keys, registry, 1))
	bad := roadWithForgedParent(ep, keys, anchorHeight)
	require.Equal(t, anchorHeight+1, bad.Height())
	require.ErrorIs(t, state.PushCommitQC(t.Context(), bad), types.ErrParentMismatch)
	require.Equal(t, anchorHeight+1, nextRoad(state))
}

func TestPushCommitQCRejectsAQCOfAnotherChain(t *testing.T) {
	rng := utils.TestRng()
	registry, keys := epoch.GenRegistry(rng, 4)
	ep := registry.MustEpoch(0)
	other := types.OtherTestChainID
	ds := newTestDataState(t, &data.Config{App: abevm.TestEpochAppOnChain(registry, other)})
	state := utils.OrPanic1(NewState(&Config{Key: keys[0], PersistentStateDir: utils.None[string](), Signer: newTestSigner()}, ds))
	qc := types.CommitQCAt(ep, keys)
	err := state.PushCommitQC(t.Context(), qc)
	require.ErrorIs(t, err, types.ErrWrongChainID{Got: types.TestChainID, Want: other})
	require.Equal(t, ep.RoadRange().First, nextRoad(state))

	ownData := newTestDataState(t, &data.Config{App: abevm.TestEpochApp(registry)})
	own := utils.OrPanic1(NewState(&Config{Key: keys[0], PersistentStateDir: utils.None[string](), Signer: newTestSigner()}, ownData))
	require.NoError(t, own.PushCommitQC(t.Context(), qc))
}

func TestPushRejectsMessagesOfAnotherChain(t *testing.T) {
	ctx := t.Context()
	rng := utils.TestRng()
	registry, keys := epoch.GenRegistry(rng, 4)
	ep := registry.MustEpoch(0)
	other := types.OtherTestChainID
	ds := newTestDataState(t, &data.Config{App: abevm.TestEpochApp(registry)})
	state := utils.OrPanic1(NewState(&Config{Key: keys[0], PersistentStateDir: utils.None[string](), Signer: newTestSigner()}, ds))
	qc := types.CommitQCAt(ep, keys)
	require.NoError(t, state.PushCommitQC(ctx, qc))

	signer := keys[1]
	lane := ep.Committee().Lane(signer.Public()).OrPanic("lane")
	block := types.NewLaneBlock(other, lane, 0, types.LaneBlockHeaderHash{}, types.GenPayload(rng))
	appProposal := types.NewAppProposal(other, qc.View(), types.GenAppHash(rng))
	// Each signature is forged, so only a chain ID check that runs before the signature check
	// returns ErrWrongChainID.
	for name, push := range map[string]func() error{
		"LaneProposal": func() error {
			return state.PushBlock(ctx, types.ForgedForTesting(signer.Sign(types.NewLaneProposal(block))))
		},
		"LaneVote": func() error {
			return state.PushVote(ctx, types.ForgedForTesting(signer.Sign(types.NewLaneVote(ep.EpochIndex(), block.Header()))))
		},
		"AppVote": func() error {
			return state.PushAppVote(ctx, types.ForgedForTesting(signer.Sign(types.NewAppVote(appProposal))))
		},
	} {
		t.Run(name, func(t *testing.T) {
			err := push()
			require.ErrorIs(t, err, types.ErrWrongChainID{Got: other, Want: types.TestChainID})
		})
	}
}

func TestNewStateRejectsAPersistedCommitQCOfAnotherChain(t *testing.T) {
	rng := utils.TestRng()
	registry, keys := epoch.GenRegistry(rng, 4)
	qc := types.CommitQCAt(registry.MustEpoch(0), keys)
	dir := t.TempDir()
	cp, _, err := persist.NewCommitQCPersister(utils.Some(dir))
	require.NoError(t, err)
	require.NoError(t, cp.PruneAndPersist(qc.Height(), []*types.CommitQC{qc}))
	require.NoError(t, cp.Close())

	other := types.OtherTestChainID
	ds := newTestDataState(t, &data.Config{App: abevm.TestEpochAppOnChain(registry, other)})
	_, err = NewState(&Config{Key: keys[0], PersistentStateDir: utils.Some(dir), Signer: newTestSigner()}, ds)
	require.ErrorIs(t, err, types.ErrWrongChainID{Got: types.TestChainID, Want: other})
}

func TestNewStateRejectsAPersistedLaneBlockOfAnotherChain(t *testing.T) {
	rng := utils.TestRng()
	registry, keys := epoch.GenRegistry(rng, 4)
	lane := registry.MustEpoch(0).Committee().Lane(keys[0].Public()).OrPanic("lane")
	other := types.OtherTestChainID
	dir := t.TempDir()
	persistTestLocalBlocks(t, dir, keys[0], []*types.LaneBlock{types.NewLaneBlock(other, lane, 0, types.LaneBlockHeaderHash{}, types.GenPayload(rng))})

	ds := newTestDataState(t, &data.Config{App: abevm.TestEpochApp(registry)})
	_, err := NewState(&Config{Key: keys[0], PersistentStateDir: utils.Some(dir), Signer: newTestSigner()}, ds)
	require.ErrorIs(t, err, types.ErrWrongChainID{Got: other, Want: types.TestChainID})
}

func TestGetLaneQCs(t *testing.T) {
	ctx := t.Context()
	rng := utils.TestRng()
	registry, keys := epoch.GenRegistry(rng, 3)
	ep := registry.MustEpoch(0)
	state := utils.OrPanic1(NewState(&Config{Key: keys[0], PersistentStateDir: utils.None[string](), Signer: newTestSigner()}, newTestDataState(t, &data.Config{App: abevm.TestEpochApp(registry)})))
	defer func() { require.NoError(t, state.Close()) }()
	height := state.ConsensusSpec().Load().Height()
	require.Empty(t, utils.OrPanic1(state.GetLaneQCs(height)).OrPanic("current consensus height"))

	lane := state.LocalLane().OrPanic("local lane")
	header := types.NewLaneBlock(types.TestChainID, lane, 0, types.LaneBlockHeaderHash{}, types.GenPayload(rng)).Header()
	for _, vote := range makeLaneVotes(ep.EpochIndex(), keys, header) {
		require.NoError(t, state.PushVote(ctx, vote))
	}
	qcs := utils.OrPanic1(state.GetLaneQCs(height)).OrPanic("current consensus height")
	require.Len(t, qcs, 1)
	require.Equal(t, header, qcs[lane].Header())
	require.NoError(t, qcs[lane].Verify(ep))
	require.False(t, utils.OrPanic1(state.GetLaneQCs(height-1)).IsPresent())
	future, err := state.GetLaneQCs(height + 1)
	require.Error(t, err)
	require.False(t, future.IsPresent())

	// The spec can advance between loading it and collecting lane QCs.
	spec := state.ConsensusSpec().Load()
	qc := types.BuildCommitQC(ep, keys, spec.CommitQC, nil)
	require.NoError(t, state.PushCommitQC(ctx, qc))
	state.markCommitQCsPersisted(qc)
	require.False(t, utils.OrPanic1(state.GetLaneQCs(spec.Height())).IsPresent())
	spec = state.ConsensusSpec().Load()
	qcs = utils.OrPanic1(state.GetLaneQCs(spec.Height())).OrPanic("current consensus height")
	require.Equal(t, header, qcs[lane].Header())
}

func TestLaneCapacityWaitKeepsEpochParams(t *testing.T) {
	for _, remote := range []bool{false, true} {
		t.Run(fmt.Sprintf("remote=%v", remote), func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				rng := utils.TestRng()
				params := utils.OrPanic1(types.EpochParamsBuilder{
					EpochLength:   108_000,
					ViewTimeout:   1500 * time.Millisecond,
					RoadInterval:  time.Second,
					LaneRangeCap:  2,
					LaneBufferCap: 8,
					MaxGas:        100_000_000,
					MaxGasWanted:  50_000_000,
					MaxTxs:        types.MaxTxsPerLaneBlock,
				}.Build())
				registry, keys := epoch.GenRegistryWithParams(rng, 1, params)
				weights := map[types.PublicKey]uint64{keys[0].Public(): 1}
				paramsBuilder := params.ToBuilder()
				paramsBuilder.LaneBufferCap = 3
				params = utils.OrPanic1(paramsBuilder.Build())
				require.NoError(t, registry.PushEpochWithParams(0, weights, params))
				state := utils.OrPanic1(NewState(&Config{Key: keys[0], PersistentStateDir: utils.None[string](), Signer: newTestSigner()}, newTestDataState(t, &data.Config{App: abevm.TestEpochApp(registry)})))
				defer func() { require.NoError(t, state.Close()) }()
				lane := state.LocalLane().OrPanic("lane")
				var last *types.LaneBlockHeader
				for range 8 {
					block, err := state.ProduceLocalBlock(lane, state.NextBlock(lane), types.GenEthPayload(rng, types.TestChainID))
					require.NoError(t, err)
					last = block.Msg().Block().Header()
				}
				require.NoError(t, TestAdvanceToEpoch(t.Context(), state, keys, registry, 2))
				block := keys[0].Sign(types.NewLaneProposal(types.NewLaneBlock(types.TestChainID, lane, 8, last.Hash(), types.GenEthPayload(rng, types.TestChainID))))
				done := false
				require.NoError(t, scope.Run(t.Context(), func(ctx context.Context, sc scope.Scope) error {
					sc.Spawn(func() error {
						if remote {
							if err := state.PushBlock(ctx, block); err != nil {
								return err
							}
						} else {
							if err := state.WaitForCapacity(ctx, lane, 8); err != nil {
								return err
							}
							if _, err := state.ProduceLocalBlock(lane, 8, block.Msg().Block().Payload()); err != nil {
								return err
							}
						}
						done = true
						return nil
					})
					synctest.Wait()
					if done || state.NextBlock(lane) != 8 {
						return fmt.Errorf("accepted a block above the smaller epoch buffer")
					}
					paramsBuilder := params.ToBuilder()
					paramsBuilder.LaneRangeCap = 10
					paramsBuilder.LaneBufferCap = 10
					params = utils.OrPanic1(paramsBuilder.Build())
					if err := registry.PushEpochWithParams(1, weights, params); err != nil {
						return err
					}
					if err := TestAdvanceToEpoch(ctx, state, keys, registry, 3); err != nil {
						return err
					}
					synctest.Wait()
					if done {
						return fmt.Errorf("capacity wait adopted the newer epoch buffer")
					}
					pruneToHeader(state, keys, last)
					return nil
				}))
				require.True(t, done)
				require.Equal(t, types.LaneHeight(9), state.NextBlock(lane))
			})
		})
	}
}

func TestProduceLocalBlockAllowsCapacityShrinkAfterWait(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		rng := utils.TestRng()
		params := utils.OrPanic1(types.EpochParamsBuilder{
			EpochLength:   108_000,
			ViewTimeout:   1500 * time.Millisecond,
			RoadInterval:  time.Second,
			LaneRangeCap:  1,
			LaneBufferCap: 4,
			MaxGas:        100_000_000,
			MaxGasWanted:  50_000_000,
			MaxTxs:        types.MaxTxsPerLaneBlock,
		}.Build())
		registry, keys := epoch.GenRegistryWithParams(rng, 1, params)
		paramsBuilder := params.ToBuilder()
		paramsBuilder.LaneBufferCap = 2
		params = utils.OrPanic1(paramsBuilder.Build())
		require.NoError(t, registry.PushEpochWithParams(0, map[types.PublicKey]uint64{keys[0].Public(): 1}, params))
		state := utils.OrPanic1(NewState(&Config{Key: keys[0], PersistentStateDir: utils.None[string](), Signer: newTestSigner()}, newTestDataState(t, &data.Config{App: abevm.TestEpochApp(registry)})))
		defer func() { require.NoError(t, state.Close()) }()
		lane := state.LocalLane().OrPanic("lane")
		for range 3 {
			n := state.NextBlock(lane)
			require.NoError(t, state.WaitForCapacity(t.Context(), lane, n))
			_, err := state.ProduceLocalBlock(lane, n, types.GenPayload(rng))
			require.NoError(t, err)
		}

		n := state.NextBlock(lane)
		require.NoError(t, state.WaitForCapacity(t.Context(), lane, n))
		require.NoError(t, TestAdvanceToEpoch(t.Context(), state, keys, registry, 2))
		block, err := state.ProduceLocalBlock(lane, n, types.GenPayload(rng))
		require.NoError(t, err)
		require.Equal(t, n, block.Msg().Block().Header().Height())
		require.Equal(t, n+1, state.NextBlock(lane))
	})
}
