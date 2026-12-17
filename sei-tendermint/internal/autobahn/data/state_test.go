package data

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"testing"
	"testing/synctest"
	"time"

	abevm "github.com/sei-protocol/sei-chain/sei-tendermint/autobahn/evm"

	"github.com/prometheus/client_golang/prometheus"
	dto "github.com/prometheus/client_model/go"
	"github.com/sei-protocol/sei-chain/sei-tendermint/autobahn/blockstore"
	"github.com/sei-protocol/sei-chain/sei-tendermint/autobahn/types"
	"github.com/sei-protocol/sei-chain/sei-tendermint/internal/autobahn/epoch"
	"github.com/sei-protocol/sei-chain/sei-tendermint/libs/utils"
	tmprometheus "github.com/sei-protocol/sei-chain/sei-tendermint/libs/utils/prometheus"
	"github.com/sei-protocol/sei-chain/sei-tendermint/libs/utils/require"
	"github.com/sei-protocol/sei-chain/sei-tendermint/libs/utils/scope"
)

type Snapshot struct {
	Blocks       map[types.LaneBlockPos]*types.LaneBlock
	QCs          map[types.RoadHeight]*types.FullCommitQC
	AppProposals map[types.RoadHeight]*types.AppProposal
}

func newSnapshot() Snapshot {
	return Snapshot{
		Blocks:       map[types.LaneBlockPos]*types.LaneBlock{},
		QCs:          map[types.RoadHeight]*types.FullCommitQC{},
		AppProposals: map[types.RoadHeight]*types.AppProposal{},
	}
}

func snapshot(s *State) Snapshot {
	for inner := range s.inner.Lock() {
		qcs := make(map[types.RoadHeight]*types.FullCommitQC, len(inner.blocks))
		blocks := make(map[types.LaneBlockPos]*types.LaneBlock)
		for n, e := range inner.blocks {
			qcs[n] = e.qc
			for offset, block := range e.blocks {
				blocks[types.LaneBlockPos{Height: n, Offset: offset}] = block
			}
		}
		return Snapshot{
			QCs:          qcs,
			Blocks:       blocks,
			AppProposals: maps.Clone(inner.appProposals),
		}
	}
	panic("unreachable")
}

// newTestBlockStore opens (or creates) a LittDB-backed BlockStore at dir.
// Retention is set to 1ns so ForceGC reclaims pruned data immediately in tests.
// Errors panic so the helper is safe to call from non-main test goroutines.
func newTestBlockStore(t *testing.T, dir string) *blockstore.Store {
	t.Helper()
	cfg := utils.OrPanic1(blockstore.DefaultConfig(dir))
	cfg.RetentionTime = time.Nanosecond
	store := utils.OrPanic1(blockstore.New(cfg))
	t.Cleanup(func() { _ = store.Close() })
	return store
}

func newTestStore(t testing.TB) *blockstore.Store {
	t.Helper()
	store := blockstore.NewTestStore(t)
	t.Cleanup(func() { _ = store.Close() })
	return store
}

// newTestState constructs a State, replays store, and returns it ready to Run.
// Errors panic so the helper is safe to call from non-main test goroutines.
func newTestState(t testing.TB, cfg *Config, store *blockstore.Store) *State {
	t.Helper()
	return utils.OrPanic1(NewState(cfg, store))
}

// writeToBlockStore writes QC+block pairs sequentially to store and flushes once.
// qcs[i] and blockss[i] must correspond; QCs must be in ascending order.
// Errors panic so the helper is safe to call from non-main test goroutines.
func writeToBlockStore(t *testing.T, store *blockstore.Store, qcs []*types.FullCommitQC, blockss [][]*types.LaneBlock) {
	t.Helper()
	for i, qc := range qcs {
		utils.OrPanic(store.WriteBlock(t.Context(), types.NewRoadBlock(qc, blockss[i])))
	}
	utils.OrPanic(store.Flush())
}

func writeAppDataToBlockStore(t testing.TB, rng utils.Rng, store *blockstore.Store, keys []types.SecretKey, qcs ...*types.FullCommitQC) {
	t.Helper()
	for _, qc := range qcs {
		appProposal := types.NewAppProposal(types.TestChainID, qc.QC().View(), types.GenAppHash(rng))
		utils.OrPanic(store.WriteAppProposal(appProposal))
		utils.OrPanic(store.WriteAppQC(t.Context(), TestAppQC(keys, appProposal)))
	}
	utils.OrPanic(store.Flush())
}

// pushAppHashesRunning runs state.Run under scope.Run long enough to accept
// PushAppHash for [first, next), then cancels Run. Prefers scope.Run over a
// raw goroutine so cleanup is structured.
func pushAppHashesRunning(ctx context.Context, state *State, rng utils.Rng, first, next types.RoadHeight) error {
	return scope.Run(ctx, func(ctx context.Context, s scope.Scope) error {
		s.SpawnBgNamed("state.Run", func() error { return utils.IgnoreCancel(state.Run(ctx)) })
		for n := first; n < next; n++ {
			if err := state.PushAppHash(ctx, n, types.GenAppHash(rng)); err != nil {
				return err
			}
		}
		return nil
	})
}

func pushAppQCForBlock(ctx context.Context, state *State, keys []types.SecretKey, n types.RoadHeight) error {
	vote, err := state.AppVote(ctx, n)
	if err != nil {
		return err
	}
	return state.PushAppQC(ctx, TestAppQC(keys, vote.Proposal()))
}

func commitQCAtRoad(
	ep *types.Epoch,
	keys []types.SecretKey,
	road types.RoadHeight,
) (*types.FullCommitQC, []*types.LaneBlock) {
	proposal := types.ProposalAt(ep, types.View{Height: road, Number: 0})
	block := types.NewLaneBlock(types.TestChainID, ep.Committee().Lanes().At(0), 0, types.LaneBlockHeaderHash{}, &types.Payload{})
	votes := make([]*types.Signed[*types.CommitVote], 0, len(keys))
	prepareQC := types.BuildPrepareQC(keys, proposal)
	for _, k := range keys {
		votes = append(votes, k.Sign(types.NewCommitVote(prepareQC)))
	}
	return types.NewFullCommitQC(types.NewCommitQC(votes), []*types.LaneBlockHeader{block.Header()}), []*types.LaneBlock{block}
}

func TestAnchorEpochs_CommitQCLeavesAnchorUnchanged(t *testing.T) {
	ctx := t.Context()
	rng := utils.TestRng()
	registry, keys := epoch.GenRegistryThrough(rng, 3, 2)
	ep1 := registry.MustEpoch(1)
	qcMid, blocksMid := commitQCAtRoad(ep1, keys, registry.LastRoad(1)-1)
	store := newTestStore(t)
	writeToBlockStore(t, store, []*types.FullCommitQC{qcMid}, [][]*types.LaneBlock{blocksMid})
	state := newTestState(t, &Config{App: abevm.TestEpochApp(registry)}, store)
	require.Equal(t, ep1, state.Anchor().Load().NextHeightEpoch())
	require.NoError(t, pushAppHashesRunning(ctx, state, rng, qcMid.Height(), qcMid.Height()+1))
	qcLast, blocksLast := TestCommitQCOnLane(ep1, keys, utils.Some(qcMid.QC()), ep1.Committee().Lanes().At(0))
	require.NoError(t, state.PushPartialBlock(ctx, qcLast, TestBlockMap(blocksLast)))
	require.Equal(t, [2]*types.Epoch{ep1, registry.MustEpoch(2)}, state.Anchor().Load().Epochs)
	require.False(t, state.Anchor().Load().First.IsPresent())
}

func TestNextHeightEpoch_AfterAppQCActivation(t *testing.T) {
	ctx := t.Context()
	rng := utils.TestRng()
	registry, keys := epoch.GenRegistry(rng, 3)
	qc, blocks := commitQCAtRoad(registry.MustEpoch(0), keys, registry.LastRoad(0))
	store := newTestStore(t)
	writeToBlockStore(t, store, []*types.FullCommitQC{qc}, [][]*types.LaneBlock{blocks})
	state := newTestState(t, &Config{App: abevm.TestEpochApp(registry)}, store)
	require.NoError(t, scope.Run(ctx, func(ctx context.Context, s scope.Scope) error {
		s.SpawnBg(func() error { return utils.IgnoreCancel(state.Run(ctx)) })
		if err := registry.TryPushEpoch(qc.Height(), map[types.PublicKey]uint64{keys[0].Public(): 9}); err != nil {
			return err
		}
		if err := state.PushAppHash(ctx, qc.Height(), types.GenAppHash(rng)); err != nil {
			return err
		}
		return pushAppQCForBlock(ctx, state, keys, qc.Height())
	}))
	require.Equal(t, registry.MustEpoch(1), state.Anchor().Load().NextHeightEpoch())
	require.Equal(t, types.EpochIndex(2), registry.MustEpoch(2).EpochIndex())
}

func TestState(t *testing.T) {
	ctx := t.Context()
	rng := utils.TestRng()
	registry, keys := epoch.GenRegistry(rng, 3)
	if err := scope.Run(ctx, func(ctx context.Context, s scope.Scope) error {
		state := newTestState(t, &Config{App: abevm.TestEpochApp(registry)}, newTestBlockStore(t, t.TempDir()))
		s.SpawnBgNamed("state.Run()", func() error {
			return utils.IgnoreCancel(state.Run(ctx))
		})

		want := newSnapshot()
		prev := utils.None[*types.CommitQC]()
		for i := range 3 {
			t.Logf("iteration %v", i)
			qc, blocks := TestCommitQC(rng, registry.MustEpoch(0), keys, prev)
			prev = utils.Some(qc.QC())
			if err := state.PushPartialBlock(ctx, qc, TestBlockMap(blocks)); err != nil {
				return fmt.Errorf("state.PushPartialBlock(): %w", err)
			}
			want.QCs[qc.Height()] = qc
			for offset, block := range blocks {
				want.Blocks[types.LaneBlockPos{Height: qc.Height(), Offset: uint64(offset)}] = block
			}

			if err := utils.TestDiff(want, snapshot(state)); err != nil {
				return fmt.Errorf("snapshot: %w", err)
			}
		}
		for n, wantB := range want.Blocks {
			gotB, err := state.Block(ctx, n)
			if err != nil {
				return fmt.Errorf("state.Block(%v): %w", n, err)
			}
			if err := utils.TestDiff(wantB, gotB); err != nil {
				return fmt.Errorf("state.Block(%v): %w", n, err)
			}

			gotB, err = state.TryBlock(n)
			if err != nil {
				return fmt.Errorf("state.TryBlock(types.LaneBlockPos{Index: %v}): %w", n, err)
			}
			if err := utils.TestDiff(wantB, gotB); err != nil {
				return fmt.Errorf("state.TryBlock(types.LaneBlockPos{Index: %v}): %w", n, err)
			}

			qc := want.QCs[n.Height]
			blocks := make([]*types.LaneBlock, len(qc.Headers()))
			for offset := range blocks {
				blocks[offset] = want.Blocks[types.LaneBlockPos{Height: n.Height, Offset: uint64(offset)}]
			}
			wantG := types.NewRoadBlock(qc, blocks)
			gotG, err := state.RoadBlock(ctx, n.Height)
			if err != nil {
				return fmt.Errorf("state.RoadBlock(%v): %w", n, err)
			}
			if err := utils.TestDiff(wantG, gotG); err != nil {
				return fmt.Errorf("state.RoadBlock(%v): %w", n, err)
			}
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}

// Scenario:
// * a valid CommitQC is pushed.
// * an invalid CommitQC with the same road height, but more blocks is pushed.
// * data State should verify and reject the CommitQC, in particular:
//   - NOT replace the previous CommitQC
//   - NOT append the extra blocks for this road height.
func TestPushConflictingBadCommitQC(t *testing.T) {
	ctx := t.Context()
	rng := utils.TestRng()
	registry, keys := epoch.GenRegistry(rng, 3)
	ep0 := registry.MustEpoch(0)
	committee := ep0.Committee()
	state := newTestState(t, &Config{App: abevm.TestEpochApp(registry)}, newTestBlockStore(t, t.TempDir()))

	// Push a valid QC to advance inner.nextPartialBlock.
	qc1, blocks1 := TestCommitQC(rng, ep0, keys, utils.None[*types.CommitQC]())
	require.NoError(t, state.PushPartialBlock(ctx, qc1, TestBlockMap(blocks1)))

	// Construct a malicious QC signed by non-committee keys.
	// It starts from block 0 (stale) but extends beyond nextPartialBlock.
	// Keep each lane range within the protocol max; we only need the
	// total finalized span to exceed the previously accepted QC by 1.
	badKeys := make([]types.SecretKey, len(keys))
	for i := range badKeys {
		badKeys[i] = types.GenSecretKey(rng)
	}
	blocks := map[types.LaneID][]*types.LaneBlock{}
	maliciousBlocksTotal := len(blocks1) + 1
	require.LessOrEqual(t, uint64(maliciousBlocksTotal), uint64(committee.Lanes().Len())*types.DefaultEpochParams().LaneRangeCap())
	for i := range maliciousBlocksTotal {
		lane := committee.Lanes().At(i % committee.Lanes().Len())
		var b *types.LaneBlock
		if bs := blocks[lane]; len(bs) > 0 {
			parent := bs[len(bs)-1]
			b = types.NewLaneBlock(types.TestChainID, lane, parent.Header().Next(), parent.Header().Hash(), types.GenPayload(rng))
		} else {
			b = types.NewLaneBlock(types.TestChainID, lane, 0, types.GenLaneBlockHeaderHash(rng), types.GenPayload(rng))
		}
		blocks[lane] = append(blocks[lane], b)
	}
	laneQCs := map[types.LaneID]*types.LaneQC{}
	var headers []*types.LaneBlockHeader
	var malBlocks []*types.LaneBlock
	for lane := range committee.Lanes().All() {
		bs := blocks[lane]
		if len(bs) == 0 {
			continue
		}
		laneQCs[lane] = TestLaneQC(ep0.EpochIndex(), badKeys, bs[len(bs)-1].Header())
		for _, b := range bs {
			headers = append(headers, b.Header())
			malBlocks = append(malBlocks, b)
		}
	}
	viewSpec := types.ViewSpec{ConsensusSpec: types.ConsensusSpec{CommitQC: utils.None[*types.CommitQC](), Epoch: ep0}}
	leader := committee.Leader(viewSpec.View())
	var leaderKey types.SecretKey
	for _, k := range keys {
		if k.Public() == leader {
			leaderKey = k
			break
		}
	}
	proposal := utils.OrPanic1(types.NewProposal(
		leaderKey,
		viewSpec,
		time.Now(),
		laneQCs,
	))
	require.Less(t, proposal.Proposal().Msg().Height(), qc1.Height()+1, "test setup: malicious index must be < nextPartialBlock")
	require.Equal(t, proposal.Proposal().Msg().Height(), qc1.Height())

	votes := make([]*types.Signed[*types.CommitVote], 0, len(badKeys))
	prepareQC := types.BuildPrepareQC(keys, proposal.Proposal().Msg())
	for _, k := range badKeys {
		votes = append(votes, k.Sign(types.NewCommitVote(prepareQC)))
	}
	maliciousQC := types.NewFullCommitQC(types.NewCommitQC(votes), headers)

	// Push the malicious QC with its blocks. Whether it returns an error is an
	// implementation detail — what matters is that the state is unchanged afterward.
	// Passing blocks also checks them against the retained QC headers.
	_ = state.PushPartialBlock(ctx, maliciousQC, TestBlockMap(malBlocks))

	// Verify state was not corrupted: all previously pushed QCs and blocks are intact.
	gotQC, err := state.QC(ctx, qc1.Height())
	require.NoError(t, err)
	require.Equal(t, qc1, gotQC)
	got, err := state.TryBlock(types.LaneBlockPos{Height: qc1.Height()})
	require.NoError(t, err)
	require.Equal(t, blocks1[0], got)

	// Verify nextPartialBlock did not advance beyond the valid range.
	for inner := range state.inner.Lock() {
		require.Equal(t, qc1.Height()+1, inner.nextPartialBlock)
	}

	// Verify state is still functional: the next valid QC is accepted and visible.
	qc2, blocks2 := TestCommitQC(rng, ep0, keys, utils.Some(qc1.QC()))
	require.NoError(t, state.PushPartialBlock(ctx, qc2, TestBlockMap(blocks2)))
	gotQC, err = state.QC(ctx, qc2.Height())
	require.NoError(t, err)
	require.Equal(t, qc2, gotQC)
}

func TestPushPartialBlockIgnoresBlocksMatchingUnverifiedHeaders(t *testing.T) {
	ctx := t.Context()
	rng := utils.TestRng()
	registry, keys := epoch.GenRegistry(rng, 3)
	state := newTestState(t, &Config{App: abevm.TestEpochApp(registry)}, newTestBlockStore(t, t.TempDir()))

	// Push qc1 with NO blocks — only the QC is stored.
	qc1, blocks1 := TestCommitQC(rng, registry.MustEpoch(0), keys, utils.None[*types.CommitQC]())
	require.NoError(t, state.PushPartialBlock(ctx, qc1, nil))

	// Build a tampered FullCommitQC: same CommitQC (same range) but with
	// different block headers (different payloads → different hashes).
	var fakeHeaders []*types.LaneBlockHeader
	var fakeBlocks []*types.LaneBlock
	for _, orig := range qc1.Headers() {
		fb := types.NewLaneBlock(types.TestChainID, orig.Lane(), orig.Height(), orig.ParentHash(), types.GenPayload(rng))
		fakeHeaders = append(fakeHeaders, fb.Header())
		fakeBlocks = append(fakeBlocks, fb)
	}
	tamperedQC := types.NewFullCommitQC(qc1.QC(), fakeHeaders)

	// Push the tampered QC with blocks that match the tampered headers.
	// needQC is false (range already covered), so the tampered QC is not
	// verified. Blocks must be matched against the stored QC's headers.
	_ = state.PushPartialBlock(ctx, tamperedQC, TestBlockMap(fakeBlocks))

	// Verify no fake blocks were inserted.
	_, err := state.TryBlock(types.LaneBlockPos{Height: qc1.Height()})
	require.ErrorIs(t, err, types.ErrNotFound)

	// Push the real blocks (matching qc1's headers) and verify they work.
	require.NoError(t, state.PushPartialBlock(ctx, qc1, TestBlockMap(blocks1)))
	got, err := state.TryBlock(types.LaneBlockPos{Height: qc1.Height()})
	require.NoError(t, err)
	require.Equal(t, blocks1[0], got)
}

func TestExecution(t *testing.T) {
	ctx := t.Context()
	rng := utils.TestRng()
	registry, keys := epoch.GenRegistry(rng, 3)
	if err := scope.Run(ctx, func(ctx context.Context, s scope.Scope) error {
		state := newTestState(t, &Config{App: abevm.TestEpochApp(registry)}, newTestBlockStore(t, t.TempDir()))
		s.SpawnBgNamed("state.Run()", func() error {
			return utils.IgnoreCancel(state.Run(ctx))
		})

		prev := utils.None[*types.CommitQC]()
		for i := range 3 {
			t.Logf("iteration %v", i)
			qc, blocks := TestCommitQC(rng, registry.MustEpoch(0), keys, prev)
			if err := state.PushPartialBlock(ctx, qc, TestBlockMap(blocks)); err != nil {
				return fmt.Errorf("state.PushPartialBlock(): %w", err)
			}
			prev = utils.Some(qc.QC())
			// PushAppHash for a block beyond nextFullBlock should not succeed:
			// it waits for persistence which never happens for unfinalised blocks.
			shortCtx, cancel := context.WithTimeout(ctx, 10*time.Millisecond)
			if err := state.PushAppHash(shortCtx, qc.Height()+1, types.GenAppHash(rng)); err == nil {
				cancel()
				return errors.New("PushAppHash expected to fail on non-finalized blocks")
			}
			cancel()
			if err := state.PushAppHash(ctx, qc.Height(), types.GenAppHash(rng)); err != nil {
				return fmt.Errorf("state.PushAppHash(): %w", err)
			}
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}

func TestPushAppHashRejectsJumpOverCommitQCRange(t *testing.T) {
	ctx := t.Context()
	rng := utils.TestRng()
	registry, keys := epoch.GenRegistry(rng, 3)

	state := newTestState(t, &Config{App: abevm.TestEpochApp(registry)}, newTestBlockStore(t, t.TempDir()))
	require.NoError(t, scope.Run(ctx, func(ctx context.Context, s scope.Scope) error {
		s.SpawnBgNamed("state.Run()", func() error { return utils.IgnoreCancel(state.Run(ctx)) })
		epoch := registry.MustEpoch(0)
		var qcs []*types.CommitQC
		for range 3 {
			var prev utils.Option[*types.CommitQC]
			if len(qcs) > 0 {
				prev = utils.Some(qcs[len(qcs)-1])
			}
			qc, blocks := TestCommitQC(rng, epoch, keys, prev)
			if err := state.PushPartialBlock(ctx, qc, TestBlockMap(blocks)); err != nil {
				return fmt.Errorf("PushPartialBlock(): %w", err)
			}
			qcs = append(qcs, qc.QC())
		}
		if err := state.PushAppHash(ctx, qcs[0].Height(), types.GenAppHash(rng)); err != nil {
			return fmt.Errorf("PushAppHash(qc1): %w", err)
		}

		if err := state.PushAppHash(ctx, qcs[2].Height(), types.GenAppHash(rng)); !errors.Is(err, ErrOutOfOrder) {
			return fmt.Errorf("PushAppHash(qc3 before qc2) error = %w, want %w", err, ErrOutOfOrder)
		}

		if err := state.PushAppHash(ctx, qcs[1].Height(), types.GenAppHash(rng)); err != nil {
			return fmt.Errorf("PushAppHash(qc2): %w", err)
		}
		if err := state.PushAppHash(ctx, qcs[2].Height(), types.GenAppHash(rng)); err != nil {
			return fmt.Errorf("PushAppHash(qc3): %w", err)
		}
		// Inserting old stuff should be a noop.
		if err := state.PushAppHash(ctx, qcs[1].Height(), types.GenAppHash(rng)); err != nil {
			return fmt.Errorf("PushAppHash(qc2): %w", err)
		}
		if err := state.PushAppHash(ctx, qcs[2].Height()-1, types.GenAppHash(rng)); err != nil {
			return fmt.Errorf("PushAppHash(qc2): %w", err)
		}
		return nil
	}))
}

func TestCommitteeFill_DerivedBeforeAppQC(t *testing.T) {
	ctx := t.Context()
	rng := utils.TestRng()
	registry, keys := epoch.GenRegistry(rng, 3)
	ep1 := registry.MustEpoch(1)
	keeper := keys[0].Public()
	ep := registry.MustEpoch(0)
	qc, blocks := commitQCAtRoad(ep, keys, registry.LastRoad(0))
	store := newTestStore(t)
	writeToBlockStore(t, store, []*types.FullCommitQC{qc}, [][]*types.LaneBlock{blocks})
	state := newTestState(t, &Config{App: abevm.TestEpochApp(registry)}, store)
	require.NoError(t, scope.Run(ctx, func(ctx context.Context, s scope.Scope) error {
		s.SpawnBgNamed("state.Run()", func() error { return utils.IgnoreCancel(state.Run(ctx)) })

		if err := state.PushPartialBlock(ctx, qc, TestBlockMap(blocks)); err != nil {
			return err
		}
		n := qc.Height()
		if err := registry.TryPushEpoch(n, map[types.PublicKey]uint64{keeper: 9}); err != nil {
			return err
		}
		if err := state.PushAppHash(ctx, n, types.GenAppHash(rng)); err != nil {
			return err
		}
		if _, err := registry.EpochAt(ep1.RoadRange().Next); err != nil {
			return err
		}
		if state.Anchor().Load().First.IsPresent() {
			return errors.New("anchor certified before AppQC")
		}

		if err := pushAppQCForBlock(ctx, state, keys, n); err != nil {
			return err
		}
		filled, err := registry.EpochAt(ep1.RoadRange().Next)
		if err != nil {
			return fmt.Errorf("epoch 2 after AppQC: %w", err)
		}
		if filled.EpochIndex() != 2 {
			return fmt.Errorf("EpochIndex = %d, want 2", filled.EpochIndex())
		}
		if got := filled.Committee().Weight(keeper); got != 9 {
			return fmt.Errorf("Weight = %d, want 9", got)
		}
		if filled.Committee().Lanes().Len() != 1 {
			return fmt.Errorf("lanes = %d, want 1", filled.Committee().Lanes().Len())
		}
		return nil
	}))
}

func TestCommitteeFill_DivergentLastRoadKeepsExecutionDerivedEpoch(t *testing.T) {
	ctx := t.Context()
	rng := utils.TestRng()
	registry, keys := epoch.GenRegistry(rng, 3)
	keeper := keys[0].Public()
	ep0 := registry.MustEpoch(0)
	ep1 := registry.MustEpoch(1)
	qc0, blocks0 := commitQCAtRoad(ep0, keys, registry.LastRoad(0))
	store := newTestStore(t)
	writeToBlockStore(t, store, []*types.FullCommitQC{qc0}, [][]*types.LaneBlock{blocks0})
	state := newTestState(t, &Config{App: abevm.TestEpochApp(registry)}, store)
	qc1, blocks1 := TestCommitQCOnLane(ep1, keys, utils.Some(qc0.QC()), ep1.Committee().Lanes().At(0))

	require.NoError(t, scope.Run(ctx, func(ctx context.Context, s scope.Scope) error {
		s.SpawnBgNamed("state.Run()", func() error { return utils.IgnoreCancel(state.Run(ctx)) })
		if err := state.PushPartialBlock(ctx, qc0, TestBlockMap(blocks0)); err != nil {
			return err
		}
		if err := registry.TryPushEpoch(qc0.Height(), map[types.PublicKey]uint64{keeper: 9}); err != nil {
			return err
		}
		if err := state.PushAppHash(ctx, qc0.Height(), types.GenAppHash(rng)); err != nil {
			return err
		}
		if err := state.PushPartialBlock(ctx, qc1, TestBlockMap(blocks1)); err != nil {
			return err
		}
		return state.PushAppHash(ctx, qc1.Height(), types.GenAppHash(rng))
	}))

	divergent := types.NewAppProposal(types.TestChainID, qc0.QC().View(), types.GenAppHash(rng))
	require.NoError(t, state.PushAppQC(ctx, TestAppQC(keys, divergent)))
	vote1, err := state.AppVote(ctx, qc1.Height())
	require.NoError(t, err)
	require.NoError(t, state.PushAppQC(ctx, TestAppQC(keys, vote1.Proposal())))

	_, err = registry.EpochAt(ep1.RoadRange().Next)
	require.NoError(t, err)
	require.Equal(t, types.EpochIndex(2), registry.MustEpoch(2).EpochIndex())
}

func TestRunPersist_HaltsBeforePersistingDivergentAppQC(t *testing.T) {
	ctx := t.Context()
	rng := utils.TestRng()
	registry, keys := epoch.GenRegistry(rng, 3)
	store := newTestBlockStore(t, t.TempDir())
	state := newTestState(t, &Config{App: abevm.TestEpochApp(registry)}, store)
	ep := registry.MustEpoch(0)
	qc, blocks := commitQCAtRoad(ep, keys, ep.RoadRange().First)
	n := qc.Height()

	require.NoError(t, scope.Run(ctx, func(ctx context.Context, s scope.Scope) error {
		s.SpawnBgNamed("state.Run()", func() error { return utils.IgnoreCancel(state.Run(ctx)) })
		if err := state.PushPartialBlock(ctx, qc, TestBlockMap(blocks)); err != nil {
			return err
		}
		return state.PushAppHash(ctx, n, types.GenAppHash(rng))
	}))
	before := store.Status().OrPanic("status after AppHash")

	divergent := types.NewAppProposal(types.TestChainID, qc.QC().View(), types.GenAppHash(rng))
	require.NoError(t, state.PushAppQC(ctx, TestAppQC(keys, divergent)))

	require.ErrorIs(t, state.runPersist(ctx, state.blockStore.WriteAppProposal), ErrAppHashDivergence)
	after := store.Status().OrPanic("status after divergence")
	require.Equal(t, before.NextAppQC, after.NextAppQC, "divergent AppQC must not be persisted")
	require.Equal(t, before.First, after.First, "eviction floor must not advance past it")
}

func TestPushBlockAcceptsBlockWithQC(t *testing.T) {
	ctx := t.Context()
	rng := utils.TestRng()
	registry, keys := epoch.GenRegistry(rng, 3)

	state := newTestState(t, &Config{App: abevm.TestEpochApp(registry)}, newTestBlockStore(t, t.TempDir()))

	// Push QC without blocks.
	qc, blocks := TestCommitQC(rng, registry.MustEpoch(0), keys, utils.None[*types.CommitQC]())
	require.NoError(t, state.PushPartialBlock(ctx, qc, nil))

	// PushBlock for a block whose QC is already present succeeds immediately.
	require.NoError(t, state.PushBlock(ctx, types.LaneBlockPos{Height: qc.Height()}, blocks[0]))
	require.False(t, state.NeedBlock(types.LaneBlockPos{Height: qc.Height()}))
	for offset, block := range blocks[1:] {
		require.NoError(t, state.PushBlock(ctx, types.LaneBlockPos{Height: qc.Height(), Offset: uint64(offset + 1)}, block))
	}
	got, err := state.TryBlock(types.LaneBlockPos{Height: qc.Height()})
	require.NoError(t, err)
	require.Equal(t, blocks[0], got)
}

func TestPushBlockRejectsMismatchedHeader(t *testing.T) {
	ctx := t.Context()
	rng := utils.TestRng()
	registry, keys := epoch.GenRegistry(rng, 3)
	state := newTestState(t, &Config{App: abevm.TestEpochApp(registry)}, newTestStore(t))
	qc, blocks := TestCommitQC(rng, registry.MustEpoch(0), keys, utils.None[*types.CommitQC]())
	require.NoError(t, state.PushPartialBlock(ctx, qc, nil))

	// PushBlock with wrong hash.
	pos := types.LaneBlockPos{Height: qc.Height()}
	header := blocks[0].Header()
	wrongBlock := types.NewLaneBlock(types.TestChainID, header.Lane(), header.Height(), header.ParentHash(), types.GenPayload(rng))
	require.NoError(t, wrongBlock.Verify())
	require.NotEqual(t, qc.Headers()[pos.Offset].Hash(), wrongBlock.Header().Hash())
	require.Error(t, state.PushBlock(ctx, pos, wrongBlock))

	// PushBlock with wrong LaneBlockPos.
	wrongPos := types.LaneBlockPos{Height: qc.Height(), Offset: 1}
	require.NoError(t, blocks[0].Verify())
	require.NotEqual(t, qc.Headers()[wrongPos.Offset].Hash(), blocks[0].Header().Hash())
	require.Error(t, state.PushBlock(ctx, wrongPos, blocks[0]))

	// Verify that no block was accepted despite the error.
	for offset := range blocks {
		missing := types.LaneBlockPos{Height: qc.Height(), Offset: uint64(offset)}
		_, err := state.TryBlock(missing)
		require.ErrorIs(t, err, types.ErrNotFound)
		require.True(t, state.NeedBlock(missing))
	}

	// Check that all blocks still can be inserted.
	for offset, block := range blocks {
		pos := types.LaneBlockPos{Height: qc.Height(), Offset: uint64(offset)}
		require.NoError(t, state.PushBlock(ctx, pos, block))
		require.False(t, state.NeedBlock(pos))
		got, err := state.TryBlock(pos)
		require.NoError(t, err)
		require.Equal(t, block, got)
	}
}

func TestInsertAppProposalRequiresCommitQC(t *testing.T) {
	rng := utils.TestRng()
	registry, keys := epoch.GenRegistry(rng, 3)
	state := newTestState(t, &Config{App: abevm.TestEpochApp(registry)}, newTestStore(t))
	previous := utils.None[*types.CommitQC]()

	for range 2 {
		qc, blocks := TestCommitQC(rng, registry.MustEpoch(0), keys, previous)
		proposal := types.NewAppProposal(types.TestChainID, qc.QC().View(), types.GenAppHash(rng))
		for inner := range state.inner.Lock() {
			require.Equal(t, proposal.Height(), inner.nextPartialBlock)
			require.Equal(t, proposal.Height(), inner.nextAppProposal)
			require.Error(t, inner.insertAppProposal(proposal))
			require.Equal(t, proposal.Height(), inner.nextAppProposal)
			_, inserted := inner.appProposals[proposal.Height()]
			require.False(t, inserted)
		}

		require.NoError(t, state.PushPartialBlock(t.Context(), qc, TestBlockMap(blocks)))
		for inner := range state.inner.Lock() {
			require.NoError(t, inner.insertAppProposal(proposal))
			require.Equal(t, proposal.Height()+1, inner.nextAppProposal)
		}
		previous = utils.Some(qc.QC())
	}
}

func TestPushEmptyQC(t *testing.T) {
	rng := utils.TestRng()
	registry, keys := epoch.GenRegistry(rng, 3)
	ep := registry.MustEpoch(0)
	previous, blocks := TestCommitQC(rng, ep, keys, utils.None[*types.CommitQC]())
	vs := types.ViewSpec{ConsensusSpec: types.ConsensusSpec{CommitQC: utils.Some(previous.QC()), Epoch: ep}}
	leader := keys[0]
	for _, key := range keys {
		if key.Public() == ep.Committee().Leader(vs.View()) {
			leader = key
			break
		}
	}
	proposal, err := types.NewProposal(leader, vs, vs.NextTimestamp(), nil)
	require.NoError(t, err)
	votes := make([]*types.Signed[*types.CommitVote], len(keys))
	prepareQC := types.BuildPrepareQC(keys, proposal.Proposal().Msg())
	for i, key := range keys {
		votes[i] = key.Sign(types.NewCommitVote(prepareQC))
	}
	qc := types.NewFullCommitQC(types.NewCommitQC(votes), nil)
	state := newTestState(t, &Config{App: abevm.TestEpochApp(registry)}, newTestStore(t))
	require.NoError(t, state.PushPartialBlock(t.Context(), previous, TestBlockMap(blocks)))
	require.NoError(t, state.PushPartialBlock(t.Context(), qc, nil))
	want := types.NewRoadBlock(qc, nil)
	byHash, err := state.RoadBlockByHash(want.Header().Hash())
	require.NoError(t, err)
	require.True(t, byHash.IsPresent())
	require.Equal(t, qc.Height()+1, state.NextQC())
	got, err := state.RoadBlock(t.Context(), qc.Height())
	require.NoError(t, err)
	require.Equal(t, want.Header().Height(), got.Header().Height())
	require.Empty(t, got.Txs())
}

func TestRoadBlockByHashDoesNotServeGaps(t *testing.T) {
	ctx := t.Context()
	rng := utils.TestRng()
	registry, keys := epoch.GenRegistry(rng, 3)
	state := newTestState(t, &Config{App: abevm.TestEpochApp(registry)}, newTestStore(t))
	ep := registry.MustEpoch(0)
	qc1, blocks1 := TestCommitQC(rng, ep, keys, utils.None[*types.CommitQC]())
	qc2, blocks2 := TestCommitQC(rng, ep, keys, utils.Some(qc1.QC()))
	require.NoError(t, state.PushPartialBlock(ctx, qc1, nil))
	require.NoError(t, state.PushPartialBlock(ctx, qc2, TestBlockMap(blocks2)))

	for _, qc := range []*types.FullCommitQC{qc1, qc2} {
		hash := qc.Header().Hash()
		for inner := range state.inner.Lock() {
			n, indexed := inner.byHash[hash]
			require.True(t, indexed, "CommitQC must be indexed before the contiguous prefix advances")
			require.Equal(t, qc.Height(), n)
		}
		got, err := state.RoadBlockByHash(hash)
		require.NoError(t, err)
		require.False(t, got.IsPresent(), "hash lookups must not serve incomplete blocks or skip gaps")
	}

	require.NoError(t, state.PushPartialBlock(ctx, qc1, TestBlockMap(blocks1)))
	for _, qc := range []*types.FullCommitQC{qc1, qc2} {
		got, err := state.RoadBlockByHash(qc.Header().Hash())
		require.NoError(t, err)
		block, ok := got.Get()
		require.True(t, ok)
		require.Equal(t, qc.Height(), block.Header().Height())
		require.Equal(t, qc.Header().Hash(), block.Header().Hash())
	}
}

func TestRoadBlockByHash(t *testing.T) {
	ctx := t.Context()
	rng := utils.TestRng()
	registry, keys := epoch.GenRegistry(rng, 3)

	state := newTestState(t, &Config{App: abevm.TestEpochApp(registry)}, newTestBlockStore(t, t.TempDir()))

	qc, blocks := TestCommitQC(rng, registry.MustEpoch(0), keys, utils.None[*types.CommitQC]())
	require.NoError(t, state.PushPartialBlock(ctx, qc, TestBlockMap(blocks)))
	n := qc.Height()
	wantBlock := types.NewRoadBlock(qc, blocks)
	wantHash := wantBlock.Header().Hash()
	gotOpt, err := state.RoadBlockByHash(wantHash)
	require.NoError(t, err)
	gotGB, ok := gotOpt.Get()
	require.True(t, ok)
	require.Equal(t, n, gotGB.Header().Height())
	require.Equal(t, wantBlock.Txs(), gotGB.Txs())
	require.Equal(t, wantBlock.LaneBlocks(), gotGB.LaneBlocks())

	// Zero hash → None.
	zeroOpt, err := state.RoadBlockByHash(types.RoadBlockHeaderHash{})
	require.NoError(t, err)
	_, ok = zeroOpt.Get()
	require.False(t, ok, "RoadBlockByHash(zero) returned Some")

	// Random unknown hash → None.
	var randHash types.RoadBlockHeaderHash
	rng.Read(randHash[:])
	randOpt, err := state.RoadBlockByHash(randHash)
	require.NoError(t, err)
	_, ok = randOpt.Get()
	require.False(t, ok, "RoadBlockByHash(random) returned Some")
}

// TestPushPartialBlockBeforeRunPersistsToBlockStore seeds in-memory QCs/blocks before Run
// (mirroring inbound PushPartialBlock after transport start) and asserts runPersist still
// writes them — Status seeding, not inner.nextPartialBlock/nextFullBlock.
func TestPushPartialBlockBeforeRunPersistsToBlockStore(t *testing.T) {
	ctx := t.Context()
	rng := utils.TestRng()
	registry, keys := epoch.GenRegistry(rng, 3)
	dir := t.TempDir()

	qc1, blocks1 := TestCommitQC(rng, registry.MustEpoch(0), keys, utils.None[*types.CommitQC]())

	db := newTestBlockStore(t, dir)
	state := newTestState(t, &Config{App: abevm.TestEpochApp(registry)}, db)

	// Transport-race window: PushPartialBlock before data.Run / runPersist starts.
	require.NoError(t, state.PushPartialBlock(ctx, qc1, TestBlockMap(blocks1)))
	require.False(t, db.Status().IsPresent(), "PushPartialBlock must not write BlockDB before Run")

	require.NoError(t, scope.Run(ctx, func(ctx context.Context, s scope.Scope) error {
		s.SpawnBgNamed("state.Run", func() error { return utils.IgnoreCancel(state.Run(ctx)) })
		// PushAppHash waits on persisted.NextBlock, so success implies Flush.
		if err := state.PushAppHash(ctx, qc1.Height(), types.GenAppHash(rng)); err != nil {
			return fmt.Errorf("PushAppHash(%d): %w", qc1.Height(), err)
		}
		return nil
	}))

	tips := db.Status().OrPanic("non-empty BlockDB status")
	require.Equal(t, qc1.Height()+1, tips.NextBlock)

	require.NoError(t, db.Close())
	db2 := newTestBlockStore(t, dir)
	state2 := newTestState(t, &Config{App: abevm.TestEpochApp(registry)}, db2)
	require.Equal(t, qc1.Height()+1, state2.NextQC())
	got, err := state2.TryBlock(types.LaneBlockPos{Height: qc1.Height()})
	require.NoError(t, err, "block %d", qc1.Height())
	require.NotNil(t, got)
}

// TestRunPersistWaitsForCompleteQC verifies that a pending QC's partial blocks
// stay out of storage until its final block arrives.
func TestRunPersistWaitsForCompleteQC(t *testing.T) {
	ctx := t.Context()
	rng := utils.TestRng()
	registry, keys := epoch.GenRegistry(rng, 3)
	ep0 := registry.MustEpoch(0)
	qc1, blocks1 := TestCommitQC(rng, ep0, keys, utils.None[*types.CommitQC]())
	qc2, blocks2 := TestCommitQC(rng, ep0, keys, utils.Some(qc1.QC()))
	store := newTestBlockStore(t, t.TempDir())
	state := newTestState(t, &Config{App: abevm.TestEpochApp(registry)}, store)
	require.NoError(t, state.PushPartialBlock(ctx, qc1, TestBlockMap(blocks1)))
	require.NoError(t, state.PushPartialBlock(ctx, qc2, TestBlockMap(blocks2[:len(blocks2)-1])))
	require.NoError(t, scope.Run(ctx, func(ctx context.Context, s scope.Scope) error {
		s.SpawnBgNamed("state.Run", func() error { return utils.IgnoreCancel(state.Run(ctx)) })
		for inner, ctrl := range state.inner.Lock() {
			if err := ctrl.WaitUntil(ctx, func() bool { return inner.persisted.NextBlock == qc1.Height()+1 }); err != nil {
				return err
			}
		}
		if got := store.Status().OrPanic("persisted QC"); got.NextBlock != qc1.Height()+1 {
			return fmt.Errorf("incomplete QC was persisted: %v", got)
		}
		for range blocks2 {
			got, err := store.ReadBlockByHash(qc2.Header().Hash())
			if err != nil {
				return err
			}
			if got.IsPresent() {
				return fmt.Errorf("partial QC block was persisted")
			}
		}
		if err := state.PushBlock(ctx, types.LaneBlockPos{Height: qc2.Height(), Offset: uint64(len(blocks2) - 1)}, blocks2[len(blocks2)-1]); err != nil {
			return err
		}
		for inner, ctrl := range state.inner.Lock() {
			return ctrl.WaitUntil(ctx, func() bool { return inner.persisted.NextBlock == qc2.Height()+1 })
		}
		panic("unreachable")
	}))
	require.Equal(t, qc2.Height()+1, store.Status().OrPanic("complete QCs").NextBlock)
}

type epochTestApplication struct {
	abevm.Application
	fetch func() (*types.EpochRegistry, error)
}

func (a *epochTestApplication) EpochRegistry() (*types.EpochRegistry, error) { return a.fetch() }

func (a *epochTestApplication) EvmChainID() uint64 { return uint64(types.TestChainID) }

func TestPersistFetchesEpochRegistryAtTransition(t *testing.T) {
	fetchFailure := errors.New("fetch failed")
	for _, tc := range []struct {
		name     string
		ready    bool
		fetchErr error
		wantErr  error
	}{
		{name: "ready", ready: true},
		{name: "not ready", wantErr: types.ErrNotFound},
		{name: "fetch error", fetchErr: fetchFailure, wantErr: fetchFailure},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rng := utils.TestRng()
			key := types.GenSecretKey(rng)
			keys := []types.SecretKey{key}
			weights := map[types.PublicKey]uint64{key.Public(): 1}
			committee := utils.OrPanic1(types.NewCommittee(types.TestChainID, weights))
			registry := utils.OrPanic1(epoch.TestGenesisRegistry(committee, 0, 3))
			var fetches int
			app := abevm.NewProxy(&epochTestApplication{fetch: func() (*types.EpochRegistry, error) {
				fetches++
				if fetches > 2 && tc.fetchErr != nil {
					return nil, tc.fetchErr
				}
				return registry.Snapshot(), nil
			}})
			state := newTestState(t, &Config{App: app}, newTestBlockStore(t, t.TempDir()))
			require.Equal(t, 1, fetches)
			err := scope.Run(t.Context(), func(ctx context.Context, s scope.Scope) error {
				s.SpawnBgNamed("state.Run", func() error { return utils.IgnoreCancel(state.Run(ctx)) })
				prev := utils.None[*types.CommitQC]()
				lastRoad := types.RoadHeight(3)
				if tc.ready {
					lastRoad = 6
				}
				for road := types.RoadHeight(0); road <= lastRoad; road++ {
					ep, err := registry.EpochAt(road)
					if err != nil {
						return err
					}
					qc, blocks := TestCommitQC(rng, ep, keys, prev)
					if err := state.PushPartialBlock(ctx, qc, TestBlockMap(blocks)); err != nil {
						return err
					}
					if err := state.PushAppHash(ctx, qc.Height(), types.GenAppHash(rng)); err != nil {
						return err
					}
					if err := pushAppQCForBlock(ctx, state, keys, qc.Height()); err != nil {
						return err
					}
					// Wait for each anchor update so the transition is exercised independently
					// of persistence batching. A failed fetch cancels this wait through scope.
					if _, err := state.Anchor().Wait(ctx, func(a Anchor) bool {
						first, ok := a.First.Get()
						return ok && first.AppQC.Proposal().Height() >= road
					}); err != nil {
						return err
					}
					if (road == 2 || road == 5) && tc.ready {
						if err := registry.PushEpoch(types.EpochIndex(road/3), weights); err != nil {
							return err
						}
					}
					prev = utils.Some(qc.QC())
				}
				return nil
			})
			if tc.wantErr != nil {
				require.ErrorIs(t, err, tc.wantErr)
				require.Equal(t, types.EpochIndex(0), state.Anchor().Load().Epochs[0].EpochIndex())
			} else {
				require.NoError(t, err)
				require.Equal(t, types.EpochIndex(2), state.Anchor().Load().Epochs[0].EpochIndex())
				require.Equal(t, types.EpochIndex(3), state.Anchor().Load().Epochs[1].EpochIndex())
			}
			wantFetches := 3
			if tc.ready {
				wantFetches = 4
			}
			require.Equal(t, wantFetches, fetches)
		})
	}
}

func TestNewStateRejectsUnavailableEpochRegistry(t *testing.T) {
	fetchFailure := errors.New("fetch failed")
	for _, tc := range []struct {
		name     string
		fetchErr error
	}{
		{name: "fetch error", fetchErr: fetchFailure},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := NewState(&Config{App: abevm.NewProxy(&epochTestApplication{fetch: func() (*types.EpochRegistry, error) {
				return nil, tc.fetchErr
			}})}, newTestStore(t))
			require.Error(t, err)
			if tc.fetchErr != nil {
				require.ErrorIs(t, err, tc.fetchErr)
			}
		})
	}
}

// TestEvictionWaitsForAppQC checks that setPersisted does not drop
// AppProposals until AppQC is persisted, and that once it is, heights below
// persisted.First are evicted.
func TestEvictionWaitsForAppQC(t *testing.T) {
	ctx := t.Context()
	rng := utils.TestRng()
	registry, keys := epoch.GenRegistry(rng, 3)
	ep0 := registry.MustEpoch(0)

	qc1, blocks1 := TestCommitQC(rng, ep0, keys, utils.None[*types.CommitQC]())
	qc2, blocks2 := TestCommitQC(rng, ep0, keys, utils.Some(qc1.QC()))

	state := newTestState(t, &Config{App: abevm.TestEpochApp(registry)}, newTestBlockStore(t, t.TempDir()))
	require.NoError(t, scope.Run(ctx, func(ctx context.Context, s scope.Scope) error {
		s.SpawnBgNamed("state.Run", func() error { return utils.IgnoreCancel(state.Run(ctx)) })

		if err := state.PushPartialBlock(ctx, qc1, TestBlockMap(blocks1)); err != nil {
			return fmt.Errorf("PushPartialBlock(qc1): %w", err)
		}
		if err := state.PushAppHash(ctx, qc1.Height(), types.GenAppHash(rng)); err != nil {
			return fmt.Errorf("PushAppHash(%d): %w", qc1.Height(), err)
		}

		// No AppQC yet -> eviction must not strip AppProposals; first stays put.
		for inner := range state.inner.Lock() {
			if inner.first != qc1.Height() {
				return fmt.Errorf("no certified App: first = %d, want %d", inner.first, qc1.Height())
			}
			_, ok := inner.appProposals[qc1.Height()]
			if !ok {
				return fmt.Errorf("AppProposal %d missing before AppQC", qc1.Height())
			}
		}

		if err := pushAppQCForBlock(ctx, state, keys, qc1.Height()); err != nil {
			return fmt.Errorf("pushAppQCForBlock(%d): %w", qc1.Height(), err)
		}
		if _, err := state.Anchor().Wait(ctx, func(anchor Anchor) bool {
			if anchor, ok := anchor.First.Get(); ok {
				return anchor.AppQC.Proposal().Height() >= qc1.Height()
			}
			return false
		}); err != nil {
			return fmt.Errorf("state.Anchor.Wait(): %w", err)
		}

		if err := state.PushPartialBlock(ctx, qc2, TestBlockMap(blocks2)); err != nil {
			return fmt.Errorf("PushPartialBlock(qc2): %w", err)
		}
		if err := state.PushAppHash(ctx, qc2.Height(), types.GenAppHash(rng)); err != nil {
			return fmt.Errorf("PushAppHash(%d): %w", qc2.Height(), err)
		}

		for inner := range state.inner.Lock() {
			evictionBound := inner.persisted.First
			if inner.first != evictionBound {
				return fmt.Errorf("after catching up, first = %d, want eviction bound %d", inner.first, evictionBound)
			}
			if anchor, ok := inner.anchor.Load().First.Get(); !ok || anchor.AppQC != inner.appQCs[inner.first] || anchor.CommitQC != inner.blocks[inner.first].qc.QC() {
				return fmt.Errorf("anchor must cover inner.first %d", inner.first)
			}
			for n := qc1.Height(); n < inner.first; n++ {
				_, ok := inner.appProposals[n]
				if ok {
					return fmt.Errorf("AppProposal %d present below first %d", n, inner.first)
				}
			}
			// Heights at/above exclusive floor stay until executed further.
			for n := inner.first; n < inner.nextAppProposal; n++ {
				_, ok := inner.appProposals[n]
				if !ok {
					return fmt.Errorf("AppProposal %d missing at/above first %d", n, inner.first)
				}
			}
			// Tip QC (nextPartialBlock-1) stays; nextToExecute uses maps at/above first.
			if inner.nextPartialBlock-1 < inner.first {
				return fmt.Errorf("tip QC height %d below first %d", inner.nextPartialBlock-1, inner.first)
			}
			_, ok := inner.blocks[inner.nextPartialBlock-1]
			if !ok {
				return fmt.Errorf("tip QC %d missing from maps", inner.nextPartialBlock-1)
			}
		}
		return nil
	}))
}

func TestEvictionWaitsForPersistedAppQC(t *testing.T) {
	ctx := t.Context()
	rng := utils.TestRng()
	registry, keys := epoch.GenRegistry(rng, 3)

	qc1, blocks1 := TestCommitQC(rng, registry.MustEpoch(0), keys, utils.None[*types.CommitQC]())

	state := newTestState(t, &Config{App: abevm.TestEpochApp(registry)}, newTestBlockStore(t, t.TempDir()))
	require.NoError(t, state.PushPartialBlock(ctx, qc1, TestBlockMap(blocks1)))
	require.NoError(t, pushAppHashesRunning(ctx, state, rng, qc1.Height(), qc1.Height()+1))
	require.NoError(t, pushAppQCForBlock(ctx, state, keys, qc1.Height()))

	for inner := range state.inner.Lock() {
		require.Equal(t, qc1.Height()+1, inner.nextAppQC)
		require.Equal(t, qc1.Height(), inner.persisted.NextAppQC)
		require.Equal(t, qc1.Height(), inner.first, "accepted but unpersisted AppQC must not advance eviction")
		_, ok := inner.appProposals[qc1.Height()]
		require.True(t, ok, "AppProposal %d must survive until AppQC is persisted", qc1.Height())
	}
}

func TestPushAppHashBelowAnchorSucceeds(t *testing.T) {
	ctx := t.Context()
	rng := utils.TestRng()
	registry, keys := epoch.GenRegistry(rng, 3)
	epoch := registry.MustEpoch(0)

	require.NoError(t, scope.Run(ctx, func(ctx context.Context, s scope.Scope) error {
		state := newTestState(t, &Config{App: abevm.TestEpochApp(registry)}, newTestBlockStore(t, t.TempDir()))
		s.SpawnBgNamed("state.Run", func() error { return utils.IgnoreCancel(state.Run(ctx)) })

		prev := utils.None[*types.CommitQC]()
		for range 2 {
			qc, blocks := TestCommitQC(rng, epoch, keys, prev)
			prev = utils.Some(qc.QC())
			if err := state.PushPartialBlock(ctx, qc, TestBlockMap(blocks)); err != nil {
				return fmt.Errorf("PushPartialBlock: %w", err)
			}
			if err := state.PushAppHash(ctx, qc.Height(), types.GenAppHash(rng)); err != nil {
				return fmt.Errorf("PushAppHash(tip): %w", err)
			}
			if err := pushAppQCForBlock(ctx, state, keys, qc.Height()); err != nil {
				return fmt.Errorf("pushAppQCForBlock(%d): %w", qc.Height(), err)
			}
		}
		// Wait for anchor to progress past first block.
		if _, err := state.Anchor().Wait(ctx, func(anchor Anchor) bool {
			if anchor, ok := anchor.First.Get(); ok {
				return epoch.RoadRange().First < anchor.AppQC.Proposal().Height()
			}
			return false
		}); err != nil {
			return fmt.Errorf("state.Anchor.Wait(): %w", err)
		}
		// Pushing apphash for height below the anchor should NOT expolode.
		if err := state.PushAppHash(ctx, epoch.RoadRange().First, types.GenAppHash(rng)); err != nil {
			return fmt.Errorf("PushAppHash below anchor: %w", err)
		}
		return nil
	}))
}

// TestNextToExecuteAfterAppEviction checks WaitUntilExecuted / nextToExecute
// still work when persisted AppQC aggressively evicts through nextAppProposal
// (first = persisted.First).
// nextToExecute uses the retained boundary QC.
func TestNextToExecuteAfterAppEviction(t *testing.T) {
	ctx := t.Context()
	rng := utils.TestRng()
	registry, keys := epoch.GenRegistry(rng, 3)
	ep0 := registry.MustEpoch(0)

	qc1, blocks1 := TestCommitQC(rng, ep0, keys, utils.None[*types.CommitQC]())
	qc2, blocks2 := TestCommitQC(rng, ep0, keys, utils.Some(qc1.QC()))

	state := newTestState(t, &Config{App: abevm.TestEpochApp(registry)}, newTestBlockStore(t, t.TempDir()))
	require.NoError(t, scope.Run(ctx, func(ctx context.Context, s scope.Scope) error {
		s.SpawnBgNamed("state.Run", func() error { return utils.IgnoreCancel(state.Run(ctx)) })

		if err := state.PushPartialBlock(ctx, qc1, TestBlockMap(blocks1)); err != nil {
			return fmt.Errorf("PushPartialBlock(qc1): %w", err)
		}
		if err := state.PushAppHash(ctx, qc1.Height(), types.GenAppHash(rng)); err != nil {
			return fmt.Errorf("PushAppHash(%d): %w", qc1.Height(), err)
		}
		// Sticky case: persisted.NextAppQC == nextAppProposal. first advances to
		// NAP-1; NAP-2 is gone; nextToExecute reads qc[NAP-1] until the next QC executes.
		if err := pushAppQCForBlock(ctx, state, keys, qc1.Height()); err != nil {
			return fmt.Errorf("pushAppQCForBlock(%d): %w", qc1.Height(), err)
		}
		if _, err := state.Anchor().Wait(ctx, func(anchor Anchor) bool {
			if anchor, ok := anchor.First.Get(); ok {
				return anchor.AppQC.Proposal().Height() >= qc1.Height()
			}
			return false
		}); err != nil {
			return fmt.Errorf("state.Anchor.Wait(): %w", err)
		}
		if err := state.PushPartialBlock(ctx, qc2, TestBlockMap(blocks2)); err != nil {
			return fmt.Errorf("PushPartialBlock(qc2): %w", err)
		}

		var tipLane types.LaneID
		var tipHeight types.LaneHeight
		for inner := range state.inner.Lock() {
			if inner.nextAppProposal != qc1.Height()+1 {
				return fmt.Errorf("nextAppProposal = %d, want %d", inner.nextAppProposal, qc1.Height()+1)
			}
			evictionBound := inner.persisted.First
			if inner.first != evictionBound {
				return fmt.Errorf("first = %d, want eviction bound %d", inner.first, evictionBound)
			}
			_, ok := inner.blocks[evictionBound-1]
			if ok {
				return fmt.Errorf("block %d present, want evicted", inner.nextAppProposal-1)
			}
			if inner.nextAppProposal >= inner.nextPartialBlock {
				return fmt.Errorf("nextAppProposal = %d, want < nextPartialBlock %d", inner.nextAppProposal, inner.nextPartialBlock)
			}
			fqc := inner.blocks[inner.nextAppProposal].qc
			if fqc == nil {
				return fmt.Errorf("QC %d missing", inner.nextAppProposal)
			}
			h := fqc.Headers()[0]
			tipLane = h.Lane()
			tipHeight = h.Height()
			if got := inner.nextToExecute(tipLane); got != tipHeight {
				return fmt.Errorf("nextToExecute(%d) = %d, want %d", tipLane, got, tipHeight)
			}
		}
		// WaitUntilExecuted(n) returns when nextToExecute > n.
		waitFrom := tipHeight
		if waitFrom > 0 {
			waitFrom--
		}
		next, err := state.WaitUntilExecuted(ctx, tipLane, waitFrom)
		if err != nil {
			return fmt.Errorf("WaitUntilExecuted(%d, %d): %w", tipLane, waitFrom, err)
		}
		if next != tipHeight {
			return fmt.Errorf("WaitUntilExecuted(%d, %d) = %d, want %d", tipLane, waitFrom, next, tipHeight)
		}
		return nil
	}))
}

func TestPushAppQCPersistsAndRecovers(t *testing.T) {
	ctx := t.Context()
	rng := utils.TestRng()
	registry, keys := epoch.GenRegistry(rng, 3)
	dir := t.TempDir()

	qc1, blocks1 := TestCommitQC(rng, registry.MustEpoch(0), keys, utils.None[*types.CommitQC]())

	db1 := newTestBlockStore(t, dir)
	state1 := newTestState(t, &Config{App: abevm.TestEpochApp(registry)}, db1)
	require.NoError(t, scope.Run(ctx, func(ctx context.Context, s scope.Scope) error {
		s.SpawnBgNamed("state.Run", func() error { return utils.IgnoreCancel(state1.Run(ctx)) })

		if err := state1.PushPartialBlock(ctx, qc1, TestBlockMap(blocks1)); err != nil {
			return fmt.Errorf("PushPartialBlock(qc1): %w", err)
		}
		if err := state1.PushAppHash(ctx, qc1.Height(), types.GenAppHash(rng)); err != nil {
			return fmt.Errorf("PushAppHash(%d): %w", qc1.Height(), err)
		}
		if err := pushAppQCForBlock(ctx, state1, keys, qc1.Height()); err != nil {
			return fmt.Errorf("pushAppQCForBlock(%d): %w", qc1.Height(), err)
		}
		if _, err := state1.Anchor().Wait(ctx, func(anchor Anchor) bool {
			if anchor, ok := anchor.First.Get(); ok {
				return anchor.AppQC.Proposal().Height() >= qc1.Height()
			}
			return false
		}); err != nil {
			return fmt.Errorf("state.Anchor.Wait(): %w", err)
		}
		return nil
	}))

	storedProposal, err := db1.ReadAppProposal(qc1.Height())
	require.NoError(t, err)
	require.True(t, storedProposal.IsPresent(), "PushAppHash must persist the AppProposal")
	stored, err := db1.ReadAppQC(qc1.Height())
	require.NoError(t, err)
	require.True(t, stored.IsPresent(), "PushAppQC must persist the AppQC")
	require.NoError(t, db1.Close())

	db2 := newTestBlockStore(t, dir)
	state2 := newTestState(t, &Config{App: abevm.TestEpochApp(registry)}, db2)
	for inner := range state2.inner.Lock() {
		require.Equal(t, qc1.Height()+1, inner.nextAppProposal)
		require.Equal(t, qc1.Height()+1, inner.nextAppQC)
	}
	appQC, err := state2.AppQC(ctx, qc1.Height())
	require.NoError(t, err)
	fQC, err := state2.QC(ctx, qc1.Height())
	require.NoError(t, err)
	require.Equal(t, qc1.Height(), appQC.Proposal().Height())
	require.Equal(t, qc1.Height(), fQC.Height())
	require.NoError(t, db2.Close())
}

// TestAnchorCoversOnlyPersistedAppQC pins the AnchorFirst contract: every published Anchor covers
// an AppQC below persisted.NextAppQC, which runPersist advances only after BlockStore.Flush, and
// that AppQC is readable from BlockStore.
func TestAnchorCoversOnlyPersistedAppQC(t *testing.T) {
	ctx := t.Context()
	rng := utils.TestRng()
	registry, keys := epoch.GenRegistry(rng, 3)
	qc1, blocks1 := TestCommitQC(rng, registry.MustEpoch(0), keys, utils.None[*types.CommitQC]())
	qc2, blocks2 := TestCommitQC(rng, registry.MustEpoch(0), keys, utils.Some(qc1.QC()))

	db := newTestBlockStore(t, t.TempDir())
	state := newTestState(t, &Config{App: abevm.TestEpochApp(registry)}, db)
	require.NoError(t, scope.Run(ctx, func(ctx context.Context, s scope.Scope) error {
		s.SpawnBgNamed("state.Run", func() error { return utils.IgnoreCancel(state.Run(ctx)) })
		s.SpawnBgNamed("checkAnchor", func() error {
			return utils.IgnoreCancel(state.Anchor().Iter(ctx, func(_ context.Context, anchor Anchor) error {
				a, ok := anchor.First.Get()
				if !ok {
					return nil
				}
				for inner := range state.inner.Lock() {
					if height := a.AppQC.Proposal().Height(); height >= inner.persisted.NextAppQC {
						return fmt.Errorf("Anchor covers AppQC %d, persisted.NextAppQC = %d", height, inner.persisted.NextAppQC)
					}
				}
				return nil
			}))
		})
		for _, push := range []struct {
			qc     *types.FullCommitQC
			blocks []*types.LaneBlock
		}{{qc1, blocks1}, {qc2, blocks2}} {
			if err := state.PushPartialBlock(ctx, push.qc, TestBlockMap(push.blocks)); err != nil {
				return fmt.Errorf("PushPartialBlock(%d): %w", push.qc.Height(), err)
			}
			if err := state.PushAppHash(ctx, push.qc.Height(), types.GenAppHash(rng)); err != nil {
				return fmt.Errorf("PushAppHash(%d): %w", push.qc.Height(), err)
			}
			if err := pushAppQCForBlock(ctx, state, keys, push.qc.Height()); err != nil {
				return fmt.Errorf("pushAppQCForBlock(%d): %w", push.qc.Height(), err)
			}
		}
		if _, err := state.Anchor().Wait(ctx, func(anchor Anchor) bool {
			a, ok := anchor.First.Get()
			return ok && a.AppQC.Proposal().Height() >= qc2.Height()
		}); err != nil {
			return fmt.Errorf("state.Anchor.Wait(): %w", err)
		}
		return nil
	}))

	stored, err := db.ReadAppQC(qc2.Height())
	require.NoError(t, err)
	require.True(t, stored.IsPresent())
}

// TestPruningKeepsLastQCRange verifies BlockDB's never-empty prune: asking to
// prune past the tip still leaves the newest cohort readable, and a consistent
// range recovers from the QC start.
func TestPruningKeepsLastQCRange(t *testing.T) {
	ctx := t.Context()
	rng := utils.TestRng()
	registry, keys := epoch.GenRegistry(rng, 3)

	qc1, blocks1 := TestCommitQC(rng, registry.MustEpoch(0), keys, utils.None[*types.CommitQC]())

	state1 := newTestState(t, &Config{App: abevm.TestEpochApp(registry)}, newTestBlockStore(t, t.TempDir()))
	require.NoError(t, state1.PushPartialBlock(ctx, qc1, TestBlockMap(blocks1)))
	require.NoError(t, pushAppHashesRunning(ctx, state1, rng, qc1.Height(), qc1.Height()+1))

	// Prune past every block; BlockDB clamps to retain the newest cohort.
	require.NoError(t, state1.PruneBefore(qc1.Height()+1))
	got, err := state1.TryBlock(types.LaneBlockPos{Height: qc1.Height()})
	require.NoError(t, err, "never-empty prune should keep cohort block %d", qc1.Height())
	require.NotNil(t, got)

	// Consistent post-GC shape: full QC range of blocks. Restart recovers at QC start.
	dir := t.TempDir()
	db := newTestBlockStore(t, dir)
	writeToBlockStore(t, db, []*types.FullCommitQC{qc1}, [][]*types.LaneBlock{blocks1})
	require.NoError(t, db.Close())

	db2 := newTestBlockStore(t, dir)
	state2 := newTestState(t, &Config{App: abevm.TestEpochApp(registry)}, db2)
	require.Equal(t, qc1.Height()+1, state2.NextQC())
	got, err = state2.TryBlock(types.LaneBlockPos{Height: qc1.Height()})
	require.NoError(t, err)
	require.NotNil(t, got)
}

// TestPruningPreservesRAMAndRecoveryAnchor verifies BlockDB watermark pruning across QC
// ranges, and that a restart from a consistent BlockDB recovers from the
// retained QC start. BlockDB clamps prune requests to QC First (cohort-atomic
// readability), so a mid-range prune does not refuse heights inside that QC.
//
// PruneBefore is BlockDB-only: heights still retained in RAM for AppVotes
// (at/above persisted.First) remain
// readable via TryBlock even after the store watermark advances past them.
func TestPruningPreservesRAMAndRecoveryAnchor(t *testing.T) {
	ctx := t.Context()
	rng := utils.TestRng()
	registry, keys := epoch.GenRegistry(rng, 3)
	ep0 := registry.MustEpoch(0)

	qc1, blocks1 := TestCommitQC(rng, ep0, keys, utils.None[*types.CommitQC]())
	qc2, blocks2 := TestCommitQC(rng, ep0, keys, utils.Some(qc1.QC()))

	state1 := newTestState(t, &Config{App: abevm.TestEpochApp(registry)}, newTestBlockStore(t, t.TempDir()))
	require.NoError(t, state1.PushPartialBlock(ctx, qc1, TestBlockMap(blocks1)))
	require.NoError(t, state1.PushPartialBlock(ctx, qc2, TestBlockMap(blocks2)))

	require.NoError(t, pushAppHashesRunning(ctx, state1, rng, qc1.Height(), qc2.Height()+1))
	var exclusiveFloor types.RoadHeight
	require.NoError(t, scope.Run(ctx, func(ctx context.Context, s scope.Scope) error {
		s.SpawnBgNamed("state.Run", func() error { return utils.IgnoreCancel(state1.Run(ctx)) })
		if err := pushAppQCForBlock(ctx, state1, keys, qc1.Height()); err != nil {
			return err
		}
		if _, err := state1.Anchor().Wait(ctx, func(anchor Anchor) bool {
			if anchor, ok := anchor.First.Get(); ok {
				return anchor.AppQC.Proposal().Height() >= qc1.Height()
			}
			return false
		}); err != nil {
			return fmt.Errorf("state.Anchor.Wait(): %w", err)
		}
		return nil
	}))
	for inner := range state1.inner.Lock() {
		exclusiveFloor = inner.persisted.First
		require.Equal(t, exclusiveFloor, inner.first)
	}

	// Prune past qc1 entirely. Because qc1 now has a persisted AppQC, BlockDB's
	// never-empty rule keeps that newest AppQC+CommitQC+Block cohort readable.
	require.NoError(t, state1.PruneBefore(qc2.Height()+1))
	// Evicted heights (< exclusive App floor) fall through to BlockDB, but the
	// persisted AppQC cohort is retained by the prune cap.
	for n := qc1.Height(); n < exclusiveFloor; n++ {
		got, err := state1.TryBlock(types.LaneBlockPos{Height: n})
		require.NoError(t, err)
		require.NotNil(t, got)
	}
	// Exclusive floor and above stay cached for AppVotes despite BlockDB prune.
	// ByHash must match TryBlock here — not fall through to a pruned BlockDB.
	for n := exclusiveFloor; n < qc2.Height()+1; n++ {
		got, err := state1.TryBlock(types.LaneBlockPos{Height: n})
		require.NoError(t, err, "height %d must remain readable from RAM (>= exclusive floor)", n)
		require.NotNil(t, got)
		byHash, err := state1.RoadBlockByHash(utils.OrPanic1(state1.RoadBlock(ctx, n)).Header().Hash())
		require.NoError(t, err)
		gb, ok := byHash.Get()
		require.True(t, ok, "RoadBlockByHash must serve RAM-cached height %d after BlockDB prune", n)
		require.Equal(t, n, gb.Header().Height())
	}

	// Consistent retained range: full qc2.
	dir := t.TempDir()
	db := newTestBlockStore(t, dir)
	writeToBlockStore(t, db, []*types.FullCommitQC{qc2}, [][]*types.LaneBlock{blocks2})
	require.NoError(t, db.Close())

	db2 := newTestBlockStore(t, dir)
	state2 := newTestState(t, &Config{App: abevm.TestEpochApp(registry)}, db2)
	require.Equal(t, qc2.Height()+1, state2.NextQC())
	got, err := state2.TryBlock(types.LaneBlockPos{Height: qc2.Height()})
	require.NoError(t, err)
	require.NotNil(t, got)
}

func TestPushBlockRejectsABlockOfAnotherChain(t *testing.T) {
	ctx := t.Context()
	rng := utils.TestRng()
	registry, keys := epoch.GenRegistry(rng, 3)
	state := newTestState(t, &Config{App: abevm.TestEpochApp(registry)}, newTestStore(t))
	qc, blocks := TestCommitQC(rng, registry.MustEpoch(0), keys, utils.None[*types.CommitQC]())
	require.NoError(t, state.PushPartialBlock(ctx, qc, nil))
	pos := types.LaneBlockPos{Height: qc.Height()}
	header := blocks[0].Header()
	// The block differs from blocks[0] only in the chain ID of its header.
	other := types.NewLaneBlock(types.OtherTestChainID, header.Lane(), header.Height(), header.ParentHash(), blocks[0].Payload())

	require.Error(t, state.PushBlock(ctx, pos, other))
	_, err := state.TryBlock(pos)
	require.ErrorIs(t, err, types.ErrNotFound)
	// The same position accepts blocks[0], so the chain ID alone caused the reject.
	require.NoError(t, state.PushBlock(ctx, pos, blocks[0]))
}

func TestPushBlockWaitsForQC(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx := t.Context()
		rng := utils.TestRng()
		registry, keys := epoch.GenRegistry(rng, 3)
		ep0 := registry.MustEpoch(0)
		state := newTestState(t, &Config{App: abevm.TestEpochApp(registry)}, newTestStore(t))
		qc1, blocks1 := TestCommitQC(rng, ep0, keys, utils.None[*types.CommitQC]())
		require.NoError(t, state.PushPartialBlock(ctx, qc1, TestBlockMap(blocks1)))
		qc2, blocks2 := TestCommitQC(rng, ep0, keys, utils.Some(qc1.QC()))
		pos := types.LaneBlockPos{Height: qc2.Height()}
		done := make(chan struct{})
		require.NoError(t, scope.Run(ctx, func(ctx context.Context, s scope.Scope) error {
			s.Spawn(func() error {
				if err := state.PushBlock(ctx, pos, blocks2[0]); err != nil {
					return err
				}
				close(done)
				return nil
			})
			synctest.Wait()
			if _, err := state.TryBlock(pos); !errors.Is(err, types.ErrNotFound) {
				return fmt.Errorf("block available before QC: %w", err)
			}
			remainingBlocks := TestBlockMap(blocks2)
			delete(remainingBlocks, 0)
			if err := state.PushPartialBlock(ctx, qc2, remainingBlocks); err != nil {
				return err
			}
			if _, _, err := utils.RecvOrClosed(ctx, done); err != nil {
				return err
			}
			got, err := state.TryBlock(pos)
			if err != nil {
				return err
			}
			return utils.TestDiff(blocks2[0], got)
		}))
	})
}

// TestTryBlockServesPartialBlocks verifies that received lane blocks are readable
// before their RoadBlock is complete.
func TestTryBlockServesPartialBlocks(t *testing.T) {
	ctx := t.Context()
	rng := utils.TestRng()
	registry, keys := epoch.GenRegistry(rng, 3)
	qc, blocks := TestCommitQC(rng, registry.MustEpoch(0), keys, utils.None[*types.CommitQC]())
	state := newTestState(t, &Config{App: abevm.TestEpochApp(registry)}, newTestStore(t))
	require.NoError(t, state.PushPartialBlock(ctx, qc, nil))
	require.Equal(t, qc.Height()+1, state.NextQC())
	last := types.LaneBlockPos{Height: qc.Height(), Offset: uint64(len(blocks) - 1)}
	_, err := state.TryBlock(last)
	require.ErrorIs(t, err, types.ErrNotFound)
	_, err = state.TryBlock(types.LaneBlockPos{Height: qc.Height() + 1})
	require.ErrorIs(t, err, types.ErrNotFound)
	require.NoError(t, state.PushBlock(ctx, last, blocks[len(blocks)-1]))
	gotLane, err := state.TryBlock(last)
	require.NoError(t, err)
	require.Equal(t, blocks[len(blocks)-1], gotLane)
	_, err = state.TryBlock(types.LaneBlockPos{Height: qc.Height()})
	require.ErrorIs(t, err, types.ErrNotFound)
	require.Equal(t, qc.Height(), state.NextFullBlock())
	require.False(t, state.NeedBlock(last))
	require.True(t, state.NeedBlock(types.LaneBlockPos{Height: qc.Height()}))
	want := types.NewRoadBlock(qc, blocks)
	opt, err := state.RoadBlockByHash(want.Header().Hash())
	require.NoError(t, err)
	require.False(t, opt.IsPresent(), "incomplete RoadBlock must not be served")
	for offset, block := range blocks {
		require.NoError(t, state.PushBlock(ctx, types.LaneBlockPos{Height: qc.Height(), Offset: uint64(offset)}, block))
	}
	require.Equal(t, qc.Height()+1, state.NextFullBlock())
	got, err := state.RoadBlock(ctx, qc.Height())
	require.NoError(t, err)
	require.Equal(t, want.Txs(), got.Txs())
	opt, err = state.RoadBlockByHash(want.Header().Hash())
	require.NoError(t, err)
	require.True(t, opt.IsPresent())
}

// gathered reads one series from the default registry. A missing label set is 0.
func gathered(t *testing.T, name string, labels map[string]string) int64 {
	t.Helper()
	families, err := prometheus.DefaultGatherer.Gather()
	require.NoError(t, err)
	for _, fam := range families {
		if fam.GetName() != name {
			continue
		}
		for _, m := range fam.GetMetric() {
			got := map[string]string{}
			for _, lp := range m.GetLabel() {
				got[lp.GetName()] = lp.GetValue()
			}
			if len(got) != len(labels) {
				continue
			}
			match := true
			for k, v := range labels {
				if got[k] != v {
					match = false
					break
				}
			}
			if !match {
				continue
			}
			if c := m.GetCounter(); c != nil {
				return int64(c.GetValue())
			}
			return int64(m.GetGauge().GetValue())
		}
		return 0
	}
	return 0
}

func TestPushPartialBlock_RecordsNextBlockQC(t *testing.T) {
	ctx := t.Context()
	rng := utils.TestRng()
	registry, keys := epoch.GenRegistry(rng, 3)
	ep0 := registry.MustEpoch(0)
	store := newTestBlockStore(t, t.TempDir())
	qc1, blocks1 := TestCommitQC(rng, ep0, keys, utils.None[*types.CommitQC]())
	writeToBlockStore(t, store, []*types.FullCommitQC{qc1}, [][]*types.LaneBlock{blocks1})

	state := newTestState(t, &Config{App: abevm.TestEpochApp(registry)}, store)
	require.Equal(t, int64(qc1.Height()+1), gathered(t, "tendermint_internal_autobahn_data_next_block", map[string]string{"stage": "qc"}))

	qc2, _ := TestCommitQC(rng, ep0, keys, utils.Some(qc1.QC()))
	require.NoError(t, state.PushPartialBlock(ctx, qc2, nil))
	require.Equal(t, int64(qc2.Height()+1), gathered(t, "tendermint_internal_autobahn_data_next_block", map[string]string{"stage": "qc"}))

	require.NoError(t, state.PushPartialBlock(ctx, qc2, nil))
	require.Equal(t, int64(qc2.Height()+1), gathered(t, "tendermint_internal_autobahn_data_next_block", map[string]string{"stage": "qc"}))
}

func TestLaneBlockInvalidOffset(t *testing.T) {
	rng := utils.TestRng()
	registry, keys := epoch.GenRegistry(rng, 3)
	qc, blocks := TestCommitQC(rng, registry.MustEpoch(0), keys, utils.None[*types.CommitQC]())
	store := newTestStore(t)
	state := newTestState(t, &Config{App: abevm.TestEpochApp(registry)}, store)
	require.NoError(t, state.PushPartialBlock(t.Context(), qc, TestBlockMap(blocks)))
	pos := types.LaneBlockPos{Height: qc.Height(), Offset: uint64(len(blocks))}
	_, err := state.TryBlock(pos)
	require.ErrorIs(t, err, types.ErrNotFound)
	writeToBlockStore(t, store, []*types.FullCommitQC{qc}, [][]*types.LaneBlock{blocks})
	recovered := newTestState(t, &Config{App: abevm.TestEpochApp(registry)}, store)
	_, err = recovered.Block(t.Context(), pos)
	require.ErrorIs(t, err, types.ErrNotFound)
}

func TestLaneBlockCacheBound(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		rng := utils.TestRng()
		registry, keys := epoch.GenRegistry(rng, 2)
		ep := registry.MustEpoch(0)
		store := newTestStore(t)
		state := newTestState(t, &Config{App: abevm.TestEpochApp(registry)}, store)
		var qcs []*types.FullCommitQC
		var blocks [][]*types.LaneBlock
		prev := utils.None[*types.CommitQC]()
		for count := 0; uint64(count) <= ep.TotalLaneBufferCap(); {
			qc, bs := testCommitQCBlocks(rng, ep, keys, prev, 20)
			require.NoError(t, state.PushPartialBlock(t.Context(), qc, nil))
			qcs, blocks = append(qcs, qc), append(blocks, bs)
			prev = utils.Some(qc.QC())
			count += len(bs)
		}
		nextQC, _ := TestCommitQC(rng, ep, keys, prev)
		// Admitted QCs still accept missing payloads above the limit.
		for i, qc := range qcs {
			require.NoError(t, state.PushPartialBlock(t.Context(), qc, TestBlockMap(blocks[i])))
		}
		writeToBlockStore(t, store, qcs, blocks)
		state = newTestState(t, &Config{App: abevm.TestEpochApp(registry)}, store)

		hashes := []types.AppHash{types.GenAppHash(rng), types.GenAppHash(rng)}
		require.NoError(t, scope.Run(t.Context(), func(ctx context.Context, s scope.Scope) error {
			s.Spawn(func() error { return state.PushPartialBlock(ctx, nextQC, nil) })
			synctest.Wait()
			if state.NextQC() != nextQC.Height() {
				return fmt.Errorf("new QC admitted while recovered capacity usage exceeds the limit")
			}
			// Recovered QCs still accept duplicates above the limit.
			for i, qc := range qcs {
				if err := state.PushPartialBlock(ctx, qc, TestBlockMap(blocks[i])); err != nil {
					return err
				}
			}
			s.SpawnBgNamed("state.Run", func() error { return utils.IgnoreCancel(state.Run(ctx)) })
			// The second persisted AppQC evicts the first road and frees its lane blocks.
			for i, hash := range hashes {
				if err := state.PushAppHash(ctx, qcs[i].Height(), hash); err != nil {
					return err
				}
				if err := pushAppQCForBlock(ctx, state, keys, qcs[i].Height()); err != nil {
					return err
				}
			}
			return nil
		}))
		require.Equal(t, nextQC.Height()+1, state.NextQC())
	})
}

func TestLaneBlockCacheAllowsOvershoot(t *testing.T) {
	rng := utils.TestRng()
	registry, keys := epoch.GenRegistry(rng, 2)
	ep := registry.MustEpoch(0)
	state := newTestState(t, &Config{App: abevm.TestEpochApp(registry)}, newTestStore(t))
	prev := utils.None[*types.CommitQC]()
	for count := 0; uint64(count) < ep.TotalLaneBufferCap(); {
		qc, blocks := testCommitQCBlocks(rng, ep, keys, prev, 20)
		require.NoError(t, state.PushPartialBlock(t.Context(), qc, TestBlockMap(blocks)))
		prev = utils.Some(qc.QC())
		count += len(blocks)
	}
	// At the limit, one more road is accepted; the following road must wait.
	qc, blocks := TestCommitQC(rng, ep, keys, prev)
	require.NoError(t, state.PushPartialBlock(t.Context(), qc, nil))
	require.NoError(t, state.PushPartialBlock(t.Context(), qc, TestBlockMap(blocks)))
	nextQC, _ := TestCommitQC(rng, ep, keys, utils.Some(qc.QC()))
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	require.ErrorIs(t, state.PushPartialBlock(ctx, nextQC, nil), context.Canceled)
	require.Equal(t, nextQC.Height(), state.NextQC())
}

func TestRoadBlockCacheManySmallRoads(t *testing.T) {
	rng := utils.TestRng()
	params := types.DefaultEpochParams()
	paramsBuilder := params.ToBuilder()
	paramsBuilder.LaneBufferCap = maxRoadBlocks + 1
	params = utils.OrPanic1(paramsBuilder.Build())
	registry, keys := epoch.GenRegistryWithParams(rng, 1, params)
	ep := registry.MustEpoch(0)
	state := newTestState(t, &Config{App: abevm.TestEpochApp(registry)}, newTestStore(t))
	lane := ep.Committee().Lanes().At(0)
	prev := utils.None[*types.CommitQC]()
	for range maxRoadBlocks {
		qc, _ := TestCommitQCOnLane(ep, keys, prev, lane)
		require.NoError(t, state.PushPartialBlock(t.Context(), qc, nil))
		prev = utils.Some(qc.QC())
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	nextQC, _ := TestCommitQCOnLane(ep, keys, prev, lane)
	require.ErrorIs(t, state.PushPartialBlock(ctx, nextQC, nil), context.Canceled)
}

func TestRoadBlockCacheEmptyRoads(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		rng := utils.TestRng()
		registry, keys := epoch.GenRegistry(rng, 1)
		ep := registry.MustEpoch(0)
		state := newTestState(t, &Config{App: abevm.TestEpochApp(registry)}, newTestStore(t))
		prev := utils.None[*types.CommitQC]()
		var nextQC *types.FullCommitQC
		for i := range maxRoadBlocks + 1 {
			vs := types.ViewSpec{ConsensusSpec: types.ConsensusSpec{CommitQC: prev, Epoch: ep}}
			proposal, err := types.NewProposal(keys[0], vs, vs.NextTimestamp(), nil)
			require.NoError(t, err)
			vote := types.NewCommitVote(types.BuildPrepareQC(keys, proposal.Proposal().Msg()))
			nextQC = types.NewFullCommitQC(types.NewCommitQC([]*types.Signed[*types.CommitVote]{keys[0].Sign(vote)}), nil)
			if i < maxRoadBlocks {
				require.NoError(t, state.PushPartialBlock(t.Context(), nextQC, nil))
			}
			prev = utils.Some(nextQC.QC())
		}
		require.NoError(t, scope.Run(t.Context(), func(ctx context.Context, s scope.Scope) error {
			s.SpawnBg(func() error { return utils.IgnoreCancel(state.PushPartialBlock(ctx, nextQC, nil)) })
			synctest.Wait()
			if state.NextQC() != nextQC.Height() {
				return fmt.Errorf("empty road admitted while capacity usage exceeds the limit")
			}
			return nil
		}))
	})
}

func TestAnchorEpochAt(t *testing.T) {
	rng := utils.TestRng()
	registry, _ := epoch.GenRegistry(rng, 1)
	anchor := TestAnchor(types.NewEpoch(0, 10, registry.MustEpoch(0).Committee(), types.TestEpochParams(2)))
	for _, tc := range []struct {
		road types.RoadHeight
		want utils.Option[*types.Epoch]
	}{
		{9, utils.None[*types.Epoch]()},
		{10, utils.Some(anchor.Epochs[0])},
		{11, utils.Some(anchor.Epochs[0])},
		{12, utils.Some(anchor.Epochs[1])},
		{13, utils.Some(anchor.Epochs[1])},
		{14, utils.None[*types.Epoch]()},
	} {
		require.Equal(t, tc.want, anchor.EpochAt(tc.road))
	}
}

// Road blocks B, C and B', C' finalize the same lane blocks, split differently across the two roads,
// so C and C' end every lane at the same lane block. D, certified after C, is not admitted after C'.
func TestPushPartialBlockRejectsARoadFromAnotherHistory(t *testing.T) {
	ctx := t.Context()
	rng := utils.TestRng()
	registry, keys := epoch.GenRegistry(rng, 3)
	ep := registry.MustEpoch(0)
	lane0, lane1 := ep.Committee().Lanes().At(0), ep.Committee().Lanes().At(1)
	none := utils.None[*types.CommitQC]()
	push := func(state *State, qc *types.FullCommitQC, blocks []*types.LaneBlock) error {
		return state.PushPartialBlock(ctx, qc, TestBlockMap(blocks))
	}

	b, bBlock := TestCommitQCOnLane(ep, keys, none, lane0)
	c, cBlock := TestCommitQCOnLane(ep, keys, utils.Some(b.QC()), lane1)
	bFork, bForkBlock := TestCommitQCOnLane(ep, keys, none, lane1)
	cFork, cForkBlock := TestCommitQCOnLane(ep, keys, utils.Some(bFork.QC()), lane0)
	d, dBlock := TestCommitQCOnLane(ep, keys, utils.Some(c.QC()), lane0)
	for lane := range ep.Committee().Lanes().All() {
		require.Equal(t, c.Header().LaneRange(lane).Next(), cFork.Header().LaneRange(lane).Next())
	}

	honest := newTestState(t, &Config{App: abevm.TestEpochApp(registry)}, newTestStore(t))
	require.NoError(t, push(honest, b, bBlock))
	require.NoError(t, push(honest, c, cBlock))
	require.NoError(t, push(honest, d, dBlock))

	fork := newTestState(t, &Config{App: abevm.TestEpochApp(registry)}, newTestStore(t))
	require.NoError(t, push(fork, bFork, bForkBlock))
	require.NoError(t, push(fork, cFork, cForkBlock))
	require.ErrorIs(t, push(fork, d, dBlock), types.ErrParentMismatch)
	require.Equal(t, cFork.Height()+1, fork.NextQC())
}

// firstRoadWithParent returns a road block at the first road height of ep whose header names a
// parent, which no honest road block at that height does.
func firstRoadWithParent(ep *types.Epoch, keys []types.SecretKey) (*types.FullCommitQC, []*types.LaneBlock) {
	r := ep.RoadRange()
	before := types.NewEpoch(ep.EpochIndex(), r.First-1, ep.Committee(), ep.Params())
	return TestCommitQCOnLane(ep, keys, utils.Some(types.CommitQCAt(before, keys)), ep.Committee().Lanes().At(0))
}

func TestPushPartialBlockRejectsAFirstRoadWithAParent(t *testing.T) {
	rng := utils.TestRng()
	registry, keys := epoch.GenRegistry(rng, 3)
	ep := registry.MustEpoch(0)
	bad, _ := firstRoadWithParent(ep, keys)
	first, _ := TestCommitQCOnLane(ep, keys, utils.None[*types.CommitQC](), ep.Committee().Lanes().At(0))
	state := newTestState(t, &Config{App: abevm.TestEpochApp(registry)}, newTestStore(t))
	require.ErrorIs(t, state.PushPartialBlock(t.Context(), bad, nil), types.ErrParentMismatch)
	require.NoError(t, state.PushPartialBlock(t.Context(), first, nil))
}

func TestLoadFromBlockStoreRejectsAFirstRoadWithAParent(t *testing.T) {
	rng := utils.TestRng()
	registry, keys := epoch.GenRegistry(rng, 3)
	bad, badBlocks := firstRoadWithParent(registry.MustEpoch(0), keys)
	store := newTestStore(t)
	writeToBlockStore(t, store, []*types.FullCommitQC{bad}, [][]*types.LaneBlock{badBlocks})
	_, err := NewState(&Config{App: abevm.TestEpochApp(registry)}, store)
	require.ErrorIs(t, err, types.ErrParentMismatch)
}

func TestLoadFromBlockStoreRejectsAStoredRoadWithTheWrongParent(t *testing.T) {
	rng := utils.TestRng()
	registry, keys := epoch.GenRegistry(rng, 3)
	ep := registry.MustEpoch(0)
	lane0, lane1 := ep.Committee().Lanes().At(0), ep.Committee().Lanes().At(1)
	a, aBlocks := TestCommitQCOnLane(ep, keys, utils.None[*types.CommitQC](), lane0)
	b, bBlocks := TestCommitQCOnLane(ep, keys, utils.Some(a.QC()), lane0)
	bFork, _ := TestCommitQCOnLane(ep, keys, utils.Some(a.QC()), lane1)
	// c is at the height after b, but names bFork as its parent.
	c, cBlocks := TestCommitQCOnLane(ep, keys, utils.Some(bFork.QC()), lane0)
	store := newTestStore(t)
	writeToBlockStore(t, store, []*types.FullCommitQC{a, b, c}, [][]*types.LaneBlock{aBlocks, bBlocks, cBlocks})
	_, err := NewState(&Config{App: abevm.TestEpochApp(registry)}, store)
	require.ErrorIs(t, err, types.ErrParentMismatch)
}

func TestNewStateRequiresAChainID(t *testing.T) {
	registry, _ := epoch.GenRegistry(utils.TestRng(), 3)
	_, err := NewState(&Config{App: abevm.TestEpochAppOnChain(registry, 0)}, newTestStore(t))
	require.ErrorIs(t, err, ErrNoChainID)
}

func TestPushPartialBlockRejectsARoadOfAnotherChain(t *testing.T) {
	rng := utils.TestRng()
	registry, keys := epoch.GenRegistry(rng, 3)
	ep := registry.MustEpoch(0)
	qc, blocks := TestCommitQCOnLane(ep, keys, utils.None[*types.CommitQC](), ep.Committee().Lanes().At(0))
	other := types.OtherTestChainID
	state := newTestState(t, &Config{App: abevm.TestEpochAppOnChain(registry, other)}, newTestStore(t))
	err := state.PushPartialBlock(t.Context(), qc, TestBlockMap(blocks))
	require.ErrorIs(t, err, types.ErrWrongChainID{Got: types.TestChainID, Want: other})
	require.Equal(t, ep.RoadRange().First, state.NextQC())

	own := newTestState(t, &Config{App: abevm.TestEpochApp(registry)}, newTestStore(t))
	require.NoError(t, own.PushPartialBlock(t.Context(), qc, TestBlockMap(blocks)))
}

func TestLaneBufferCapShrinksAtEpochBoundary(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		rng := utils.TestRng()
		committee, keys := types.GenCommittee(rng, 1)
		params := utils.OrPanic1(types.EpochParamsBuilder{
			EpochLength:   108_000,
			ViewTimeout:   1500 * time.Millisecond,
			RoadInterval:  time.Second,
			LaneRangeCap:  3,
			LaneBufferCap: 10,
			MaxGas:        100_000_000,
			MaxGasWanted:  50_000_000,
			MaxTxs:        types.MaxTxsPerLaneBlock,
		}.Build())
		paramsBuilder := params.ToBuilder()
		paramsBuilder.EpochLength = 2
		params = utils.OrPanic1(paramsBuilder.Build())
		registry := utils.OrPanic1(epoch.TestGenesisRegistryWithParams(committee, 1, params))
		paramsBuilder = params.ToBuilder()
		paramsBuilder.LaneRangeCap = 1
		paramsBuilder.LaneBufferCap = 1
		params = utils.OrPanic1(paramsBuilder.Build())
		require.NoError(t, registry.PushEpochWithParams(0, map[types.PublicKey]uint64{keys[0].Public(): 1}, params))
		state := newTestState(t, &Config{App: abevm.TestEpochApp(registry)}, newTestStore(t))
		var qcs []*types.FullCommitQC
		prev := utils.None[*types.CommitQC]()
		for n := types.RoadHeight(1); n <= 4; n++ {
			ep := registry.MustEpoch((types.EpochIndex(n) - 1) / 2)
			qc, blocks := testCommitQCBlocks(rng, ep, keys, prev, 3)
			require.NoError(t, state.PushPartialBlock(t.Context(), qc, TestBlockMap(blocks)))
			qcs = append(qcs, qc)
			prev = utils.Some(qc.QC())
		}
		nextQC, blocks := testCommitQCBlocks(rng, registry.MustEpoch(2), keys, prev, 1)
		done := false
		require.NoError(t, scope.Run(t.Context(), func(ctx context.Context, sc scope.Scope) error {
			sc.SpawnBg(func() error { return utils.IgnoreCancel(state.Run(ctx)) })
			sc.Spawn(func() error {
				if err := state.PushPartialBlock(ctx, nextQC, TestBlockMap(blocks)); err != nil {
					return err
				}
				done = true
				return nil
			})
			certify := func(i int) error {
				if err := state.PushAppHash(ctx, qcs[i].Height(), types.GenAppHash(rng)); err != nil {
					return err
				}
				if err := pushAppQCForBlock(ctx, state, keys, qcs[i].Height()); err != nil {
					return err
				}
				_, err := state.Anchor().Wait(ctx, func(a Anchor) bool { return a.NextHeight() > qcs[i].Height() })
				return err
			}
			for i := range 3 {
				if err := certify(i); err != nil {
					return err
				}
			}
			synctest.Wait()
			if done || state.NextQC() != nextQC.Height() {
				return fmt.Errorf("QC admitted above the smaller epoch buffer with two retained roads")
			}
			// With one retained road, allow progress even though that old road alone exceeds the new cap.
			return certify(3)
		}))
		require.True(t, done)
		require.Equal(t, nextQC.Height()+1, state.NextQC())
	})
}

// sampleCount returns how many observations h holds.
func sampleCount(t *testing.T, h *tmprometheus.Histogram) uint64 {
	t.Helper()
	var m dto.Metric
	require.NoError(t, h.Write(&m))
	return m.GetHistogram().GetSampleCount()
}

func TestPushAppHashRecordsReceiveToExecuteLatency(t *testing.T) {
	ctx := t.Context()
	rng := utils.TestRng()
	registry, keys := epoch.GenRegistry(rng, 3)
	state := newTestState(t, &Config{App: abevm.TestEpochApp(registry)}, newTestBlockStore(t, t.TempDir()))
	qc, blocks := TestCommitQC(rng, registry.MustEpoch(0), keys, utils.None[*types.CommitQC]())
	var txs uint64
	for _, b := range blocks {
		txs += uint64(len(b.Payload().Txs()))
	}
	m := state.metrics
	blocksBefore, txsBefore := sampleCount(t, m.BlockReceiveToExecute), sampleCount(t, m.TxReceiveToExecute)

	require.NoError(t, state.PushPartialBlock(ctx, qc, TestBlockMap(blocks)))
	require.NoError(t, pushAppHashesRunning(ctx, state, rng, qc.Height(), qc.Height()+1))

	require.Equal(t, uint64(len(blocks)), sampleCount(t, m.BlockReceiveToExecute)-blocksBefore)
	require.Equal(t, txs, sampleCount(t, m.TxReceiveToExecute)-txsBefore)
}

func TestPushAppHashSkipsReceiveToExecuteLatencyForReplayedBlocks(t *testing.T) {
	ctx := t.Context()
	rng := utils.TestRng()
	registry, keys := epoch.GenRegistry(rng, 3)
	store := newTestBlockStore(t, t.TempDir())
	qc, blocks := TestCommitQC(rng, registry.MustEpoch(0), keys, utils.None[*types.CommitQC]())
	writeToBlockStore(t, store, []*types.FullCommitQC{qc}, [][]*types.LaneBlock{blocks})
	state := newTestState(t, &Config{App: abevm.TestEpochApp(registry)}, store)
	m := state.metrics
	before, executedBefore := sampleCount(t, m.BlockReceiveToExecute), sampleCount(t, m.BlockLatency.Execute)

	require.NoError(t, pushAppHashesRunning(ctx, state, rng, qc.Height(), qc.Height()+1))

	// The blocks did execute, so a missing observation means they were skipped.
	require.Equal(t, uint64(len(blocks)), sampleCount(t, m.BlockLatency.Execute)-executedBefore)
	require.Equal(t, before, sampleCount(t, m.BlockReceiveToExecute))
}
