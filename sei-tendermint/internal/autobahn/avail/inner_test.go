package avail

import (
	"fmt"
	"testing"
	"time"

	abevm "github.com/sei-protocol/sei-chain/sei-tendermint/autobahn/evm"

	"github.com/sei-protocol/sei-chain/sei-tendermint/autobahn/blockstore"

	"github.com/sei-protocol/sei-chain/sei-tendermint/autobahn/types"
	"github.com/sei-protocol/sei-chain/sei-tendermint/internal/autobahn/consensus/persist"
	"github.com/sei-protocol/sei-chain/sei-tendermint/internal/autobahn/data"
	"github.com/sei-protocol/sei-chain/sei-tendermint/internal/autobahn/epoch"
	"github.com/sei-protocol/sei-chain/sei-tendermint/libs/utils"
	"github.com/sei-protocol/sei-chain/sei-tendermint/libs/utils/require"
)

func newTestDataState(t testing.TB, cfg *data.Config) *data.State {
	store := blockstore.NewTestStore(t)
	return utils.OrPanic1(data.NewState(cfg, store))
}

func newTestDataStateAtRoad(t *testing.T, rng utils.Rng, registry *epoch.TestRegistry, keys []types.SecretKey, road types.RoadHeight) *data.State {
	t.Helper()
	ep := utils.OrPanic1(registry.EpochAt(road))
	proposal, blocks := types.ProposalAtBlocks(ep, types.View{Height: road}, 1)
	prepare := types.BuildPrepareQC(keys, proposal)
	votes := make([]*types.Signed[*types.CommitVote], len(keys))
	for n, key := range keys {
		votes[n] = key.Sign(types.NewCommitVote(prepare))
	}
	qc := types.NewCommitQC(votes)
	full := types.NewFullCommitQC(qc, []*types.LaneBlockHeader{blocks[0].Header()})
	store := blockstore.NewTestStore(t)
	t.Cleanup(func() { require.NoError(t, store.Close()) })
	require.NoError(t, store.WriteBlock(t.Context(), types.NewRoadBlock(full, blocks)))
	app := types.NewAppProposal(types.TestChainID, qc.View(), types.GenAppHash(rng))
	require.NoError(t, store.WriteAppProposal(app))
	require.NoError(t, store.WriteAppQC(t.Context(), data.TestAppQC(keys, app)))
	require.NoError(t, store.Flush())
	return utils.OrPanic1(data.NewState(&data.Config{App: abevm.TestEpochApp(registry)}, store))
}

// newTestSigner returns a parser of transactions on chainID.
func newTestSigner(chainID uint64, workers int) *abevm.Signer {
	return abevm.NewChainSigner(chainID, 1024, workers)
}

func testSignedBlock(key types.SecretKey, lane types.LaneID, n types.LaneHeight, parent types.LaneBlockHeaderHash, rng utils.Rng) *types.Signed[*types.LaneProposal] {
	block := types.NewLaneBlock(types.TestChainID, lane, n, parent, types.GenEthPayload(rng, types.TestChainID))
	return key.Sign(types.NewLaneProposal(block))
}

func contiguousBlocks(key types.SecretKey, lane types.LaneID, n int, rng utils.Rng) []persist.LoadedBlock {
	var parent types.LaneBlockHeaderHash
	bs := make([]persist.LoadedBlock, 0, n)
	for i := range types.LaneHeight(n) {
		b := testSignedBlock(key, lane, i, parent, rng)
		parent = b.Msg().Block().Header().Hash()
		bs = append(bs, persist.LoadedBlock{Height: i, Proposal: b})
	}
	return bs
}

func TestRestoreInner_Empty(t *testing.T) {
	rng := utils.TestRng()
	registry, _ := epoch.GenRegistry(rng, 4)
	ep0 := registry.MustEpoch(0)

	i, err := newInner(data.TestAnchor(ep0), testGenesisTimestamp, &loadedState{})
	require.NoError(t, err)

	require.Equal(t, ep0.RoadRange().First, i.roads.first)
	require.Equal(t, ep0.RoadRange().First, i.roads.next)
	_, ok := i.persistedCommitQC().Get()
	require.False(t, ok)
	for lane := range ep0.Committee().Lanes().All() {
		require.Equal(t, types.LaneHeight(0), i.lanes[lane].blocks.first)
		require.Equal(t, types.LaneHeight(0), i.lanes[lane].blocks.next)
		require.Equal(t, types.LaneHeight(0), i.lanes[lane].votes[i.applied().EpochIndex()].first)
		require.Equal(t, types.LaneHeight(0), i.lanes[lane].votes[i.applied().EpochIndex()].next)
	}
}

func TestRestoreInner_LoadedBlocks(t *testing.T) {
	t.Run("contiguous", func(t *testing.T) {
		rng := utils.TestRng()
		registry, keys := epoch.GenRegistry(rng, 4)
		ep0 := registry.MustEpoch(0)
		lane0 := ep0.Committee().Lane(keys[0].Public()).OrPanic("keys[0]")
		ds := newTestDataState(t, &data.Config{App: abevm.TestEpochApp(registry)})
		bs := contiguousBlocks(keys[0], lane0, 3, rng)
		i, err := newInner(ds.Anchor().Load(), ds.GenesisTimestamp(), &loadedState{blocks: map[types.LaneID][]persist.LoadedBlock{lane0: bs}})
		require.NoError(t, err)
		q := i.lanes[lane0].blocks
		require.Equal(t, types.LaneHeight(0), q.first)
		require.Equal(t, types.LaneHeight(3), q.next)
		for j, b := range bs {
			require.Equal(t, b.Proposal, q.q[types.LaneHeight(j)])
		}
		require.Equal(t, types.LaneHeight(3), i.lanes[lane0].nextBlockToPersist)
		for other := range ep0.Committee().Lanes().All() {
			if other != lane0 {
				require.Equal(t, types.LaneHeight(0), i.lanes[other].nextBlockToPersist)
			}
		}
	})

	t.Run("empty slice", func(t *testing.T) {
		rng := utils.TestRng()
		registry, keys := epoch.GenRegistry(rng, 4)
		lane0 := registry.MustEpoch(0).Committee().Lane(keys[0].Public()).OrPanic("keys[0]")
		i, err := newInner(data.Anchor{Epochs: [2]*types.Epoch{registry.MustEpoch(0), registry.MustEpoch(1)}}, testGenesisTimestamp, &loadedState{
			blocks: map[types.LaneID][]persist.LoadedBlock{lane0: {}},
		})
		require.NoError(t, err)
		q := i.lanes[lane0].blocks
		require.Equal(t, types.LaneHeight(0), q.first)
		require.Equal(t, types.LaneHeight(0), q.next)
	})

	t.Run("foreign loaded lane does not touch committee queues", func(t *testing.T) {
		rng := utils.TestRng()
		registry, _ := epoch.GenRegistry(rng, 4)
		unknownKey := types.GenSecretKey(rng)
		unknownLane := types.LaneID{Validator: unknownKey.Public(), Joined: 0}
		b := testSignedBlock(unknownKey, unknownLane, 0, types.LaneBlockHeaderHash{}, rng)
		i, err := newInner(data.Anchor{Epochs: [2]*types.Epoch{registry.MustEpoch(0), registry.MustEpoch(1)}}, testGenesisTimestamp, &loadedState{
			blocks: map[types.LaneID][]persist.LoadedBlock{unknownLane: {{Height: 0, Proposal: b}}},
		})
		require.NoError(t, err)
		_, ok := i.lanes[unknownLane]
		require.False(t, ok)
		for lane := range registry.MustEpoch(0).Committee().Lanes().All() {
			cq := i.lanes[lane].blocks
			require.Equal(t, types.LaneHeight(0), cq.first)
			require.Equal(t, types.LaneHeight(0), cq.next)
		}
	})

	t.Run("multiple lanes", func(t *testing.T) {
		rng := utils.TestRng()
		registry, keys := epoch.GenRegistry(rng, 4)
		ep0 := registry.MustEpoch(0)
		lane0 := ep0.Committee().Lane(keys[0].Public()).OrPanic("keys[0]")
		lane1 := ep0.Committee().Lane(keys[1].Public()).OrPanic("keys[1]")
		bs0 := contiguousBlocks(keys[0], lane0, 2, rng)
		bs1 := contiguousBlocks(keys[1], lane1, 3, rng)
		i, err := newInner(data.Anchor{Epochs: [2]*types.Epoch{registry.MustEpoch(0), registry.MustEpoch(1)}}, testGenesisTimestamp, &loadedState{
			blocks: map[types.LaneID][]persist.LoadedBlock{lane0: bs0, lane1: bs1},
		})
		require.NoError(t, err)
		require.Equal(t, types.LaneHeight(2), i.lanes[lane0].blocks.next)
		require.Equal(t, types.LaneHeight(3), i.lanes[lane1].blocks.next)
		require.Equal(t, types.LaneHeight(2), i.lanes[lane0].nextBlockToPersist)
		require.Equal(t, types.LaneHeight(3), i.lanes[lane1].nextBlockToPersist)
	})

	t.Run("gap", func(t *testing.T) {
		rng := utils.TestRng()
		registry, keys := epoch.GenRegistry(rng, 4)
		lane0 := registry.MustEpoch(0).Committee().Lane(keys[0].Public()).OrPanic("keys[0]")
		var bs []persist.LoadedBlock
		for _, n := range []types.LaneHeight{3, 4, 6, 7} {
			bs = append(bs, persist.LoadedBlock{Height: n, Proposal: testSignedBlock(keys[0], lane0, n, types.LaneBlockHeaderHash{}, rng)})
		}
		_, err := newInner(data.Anchor{Epochs: [2]*types.Epoch{registry.MustEpoch(0), registry.MustEpoch(1)}}, testGenesisTimestamp, &loadedState{
			blocks: map[types.LaneID][]persist.LoadedBlock{lane0: bs},
		})
		require.Error(t, err)
		require.Contains(t, err.Error(), "non-contiguous")
	})

	t.Run("parent hash mismatch", func(t *testing.T) {
		rng := utils.TestRng()
		registry, keys := epoch.GenRegistry(rng, 4)
		lane0 := registry.MustEpoch(0).Committee().Lane(keys[0].Public()).OrPanic("keys[0]")
		var parent types.LaneBlockHeaderHash
		b0 := testSignedBlock(keys[0], lane0, 0, parent, rng)
		parent = b0.Msg().Block().Header().Hash()
		b1 := testSignedBlock(keys[0], lane0, 1, parent, rng)
		b2 := testSignedBlock(keys[0], lane0, 2, types.GenLaneBlockHeaderHash(rng), rng)
		_, err := newInner(data.Anchor{Epochs: [2]*types.Epoch{registry.MustEpoch(0), registry.MustEpoch(1)}}, testGenesisTimestamp, &loadedState{blocks: map[types.LaneID][]persist.LoadedBlock{lane0: {
			{Height: 0, Proposal: b0},
			{Height: 1, Proposal: b1},
			{Height: 2, Proposal: b2},
		}}})
		require.Error(t, err)
		require.Contains(t, err.Error(), "parent hash mismatch")
	})

	t.Run("restores above current capacity", func(t *testing.T) {
		rng := utils.TestRng()
		registry, keys := epoch.GenRegistry(rng, 4)
		lane0 := registry.MustEpoch(0).Committee().Lane(keys[0].Public()).OrPanic("keys[0]")
		bs := contiguousBlocks(keys[0], lane0, int(types.DefaultEpochParams().LaneBufferCap())+5, rng)
		_, err := newInner(data.Anchor{Epochs: [2]*types.Epoch{registry.MustEpoch(0), registry.MustEpoch(1)}}, testGenesisTimestamp, &loadedState{
			blocks: map[types.LaneID][]persist.LoadedBlock{lane0: bs},
		})
		require.NoError(t, err)
	})
}

func TestRestoreInner_LoadedCommitQCs(t *testing.T) {
	t.Run("contiguous", func(t *testing.T) {
		rng := utils.TestRng()
		registry, keys := epoch.GenRegistry(rng, 4)
		ep0 := registry.MustEpoch(0)
		ds := newTestDataState(t, &data.Config{App: abevm.TestEpochApp(registry)})
		qcs := make([]*types.CommitQC, 3)
		prev := utils.None[*types.CommitQC]()
		for i := range qcs {
			qcs[i] = types.BuildCommitQC(ep0, keys, prev, nil)
			prev = utils.Some(qcs[i])
		}
		inner, err := newInner(ds.Anchor().Load(), ds.GenesisTimestamp(), &loadedState{commitQCs: qcs})
		require.NoError(t, err)
		require.Equal(t, ep0.RoadRange().First, inner.roads.first)
		require.Equal(t, ep0.RoadRange().First+3, inner.roads.next)
		for i, qc := range qcs {
			require.NoError(t, utils.TestDiff(qc, inner.roads.q[ep0.RoadRange().First+types.RoadHeight(i)].commitQC))
		}
		require.Equal(t, int64(qcs[2].Height()), gathered(t, "tendermint_internal_autobahn_avail_commit_road_height", nil))
		spec := inner.consensusSpec.Load()
		require.Equal(t, types.EpochIndex(0), spec.Epoch.EpochIndex())
		got, ok := spec.CommitQC.Get()
		require.True(t, ok)
		require.NoError(t, utils.TestDiff(qcs[2], got))
	})

	t.Run("gap", func(t *testing.T) {
		rng := utils.TestRng()
		registry, keys := epoch.GenRegistry(rng, 4)
		ep0 := registry.MustEpoch(0)
		ds := newTestDataState(t, &data.Config{App: abevm.TestEpochApp(registry)})
		qc0 := types.BuildCommitQC(ep0, keys, utils.None[*types.CommitQC](), nil)
		qc1 := types.BuildCommitQC(ep0, keys, utils.Some(qc0), nil)
		qc2 := types.BuildCommitQC(ep0, keys, utils.Some(qc1), nil)
		_, err := newInner(ds.Anchor().Load(), ds.GenesisTimestamp(), &loadedState{commitQCs: []*types.CommitQC{qc0, qc2}})
		require.Error(t, err)
		require.Contains(t, err.Error(), "non-contiguous")
	})
	t.Run("wrong parent", func(t *testing.T) {
		rng := utils.TestRng()
		registry, keys := epoch.GenRegistry(rng, 4)
		ep0 := registry.MustEpoch(0)
		ds := newTestDataState(t, &data.Config{App: abevm.TestEpochApp(registry)})
		none := utils.None[*types.CommitQC]()
		lane0, lane1 := ep0.Committee().Lanes().At(0), ep0.Committee().Lanes().At(1)
		qc0, _ := data.TestCommitQCOnLane(ep0, keys, none, lane0)
		qc0Fork, _ := data.TestCommitQCOnLane(ep0, keys, none, lane1)
		qc1, _ := data.TestCommitQCOnLane(ep0, keys, utils.Some(qc0Fork.QC()), lane0)
		_, err := newInner(ds.Anchor().Load(), ds.GenesisTimestamp(), &loadedState{commitQCs: []*types.CommitQC{qc0.QC(), qc1.QC()}})
		require.ErrorIs(t, err, types.ErrParentMismatch)
	})
	t.Run("first road names a parent", func(t *testing.T) {
		rng := utils.TestRng()
		registry, keys := epoch.GenRegistry(rng, 4)
		ep0 := registry.MustEpoch(0)
		ds := newTestDataState(t, &data.Config{App: abevm.TestEpochApp(registry)})
		bad := roadWithForgedParent(ep0, keys, ep0.RoadRange().First-1)
		_, err := newInner(ds.Anchor().Load(), ds.GenesisTimestamp(), &loadedState{commitQCs: []*types.CommitQC{bad}})
		require.ErrorIs(t, err, types.ErrParentMismatch)
	})
	t.Run("wrong parent after the anchor", func(t *testing.T) {
		rng := utils.TestRng()
		registry, keys := epoch.GenRegistry(rng, 4)
		ep0, ep1 := registry.MustEpoch(0), registry.MustEpoch(1)
		anchor := testAnchorAt(ep0, ep1, keys, registry.LastRoad(0)-1)
		bad := roadWithForgedParent(ep0, keys, registry.LastRoad(0)-1)
		_, err := newInner(anchor, testGenesisTimestamp, &loadedState{commitQCs: []*types.CommitQC{bad}})
		require.ErrorIs(t, err, types.ErrParentMismatch)
	})
}

func TestNewInnerAdvancesAtPersistedSeal(t *testing.T) {
	rng := utils.TestRng()
	registry, keys := epoch.GenRegistry(rng, 4)
	ep0, ep1 := registry.MustEpoch(0), registry.MustEpoch(1)
	anchor := testAnchorAt(ep0, ep1, keys, registry.LastRoad(0)-1)
	qcLast := types.BuildCommitQC(ep0, keys, anchor.CommitQC(), nil)
	i, err := newInner(anchor, testGenesisTimestamp, &loadedState{commitQCs: []*types.CommitQC{qcLast}})
	require.NoError(t, err)
	spec := i.consensusSpec.Load()
	require.Equal(t, utils.Some(qcLast), spec.CommitQC)
	require.Equal(t, ep1, spec.Epoch)
}

func TestPruneAdvancesAppliedEpoch(t *testing.T) {
	rng := utils.TestRng()
	registry, keys := epoch.GenRegistryThrough(rng, 4, 2)
	ep0 := registry.MustEpoch(0)
	ep1 := registry.MustEpoch(1)
	ep2 := registry.MustEpoch(2)
	i := utils.OrPanic1(newInner(data.TestAnchor(ep0), time.Time{}, &loadedState{}))
	require.Equal(t, types.EpochIndex(0), i.applied().EpochIndex())

	voteProposal := types.ProposalAt(ep1, types.View{Height: registry.LastRoad(1), Number: 0})
	prev := types.NewCommitQC([]*types.Signed[*types.CommitVote]{
		keys[0].Sign(types.NewCommitVote(types.BuildPrepareQC(keys, voteProposal))),
	})
	qc := types.BuildCommitQC(ep2, keys, utils.Some(prev), nil)
	i.setAnchor(data.Anchor{First: utils.Some(data.AnchorFirst{
		CommitQC: qc,
		AppQC:    data.TestAppQC(keys, types.NewAppProposal(types.TestChainID, qc.View(), types.AppHash{})),
	}), Epochs: data.TestAnchor(ep2).Epochs})
	require.Equal(t, types.EpochIndex(2), i.applied().EpochIndex())
	ae := i.anchor.Epochs[0]
	require.Equal(t, types.EpochIndex(2), ae.EpochIndex())
}

func TestPrune_WithoutFirst(t *testing.T) {
	rng := utils.TestRng()
	registry, keys := epoch.GenRegistry(rng, 2)
	genesis := data.Anchor{Epochs: [2]*types.Epoch{registry.MustEpoch(0), registry.MustEpoch(1)}}
	weights := map[types.PublicKey]uint64{keys[0].Public(): 1}
	require.NoError(t, registry.PushEpoch(0, weights))
	require.NoError(t, registry.PushEpoch(1, weights))
	i := utils.OrPanic1(newInner(genesis, time.Time{}, &loadedState{}))
	closedLane := i.applied().Committee().Lane(keys[1].Public()).OrPanic("genesis lane")
	anchor := data.Anchor{Epochs: [2]*types.Epoch{registry.MustEpoch(2), registry.MustEpoch(3)}}

	i.setAnchor(anchor)
	require.Equal(t, anchor, i.anchor)
	require.Equal(t, anchor.Epochs[0].RoadRange().First, i.roads.first)
	require.Equal(t, i.roads.first, i.roads.next)
	require.False(t, i.consensusSpec.Load().CommitQC.IsPresent())
	_, ok := i.lanes[closedLane]
	require.False(t, ok)
}

func TestNewInnerInitializesGenesis(t *testing.T) {
	rng := utils.TestRng()
	registry, _ := epoch.GenRegistry(rng, 3)
	ep0 := registry.MustEpoch(0)
	timestamp := time.Unix(42, 0)
	registry, err := epoch.TestGenesisRegistry(ep0.Committee(), 7, types.DefaultEpochParams().EpochLength())
	require.NoError(t, err)
	ep := ep0
	i := utils.OrPanic1(newInner(data.TestAnchor(ep), timestamp, &loadedState{}))
	require.Equal(t, ep.RoadRange().First, i.roads.first)
	require.Equal(t, ep.RoadRange().First, i.roads.next)
	require.False(t, i.anchor.First.IsPresent())
	require.False(t, i.consensusSpec.Load().CommitQC.IsPresent())
	require.Equal(t, types.ConsensusSpec{Epoch: ep, GenesisTimestamp: timestamp}, i.consensusSpec.Load())
	require.NotNil(t, i.lanes)
	for lane := range ep.Committee().Lanes().All() {
		ls, ok := i.lanes[lane]
		require.True(t, ok)
		blocks, votes, cursor := ls.blocks, ls.votes[i.applied().EpochIndex()], ls.nextBlockToPersist
		require.Equal(t, types.LaneHeight(0), blocks.first)
		require.Equal(t, types.LaneHeight(0), blocks.next)
		require.Equal(t, types.LaneHeight(0), votes.first)
		require.Equal(t, types.LaneHeight(0), votes.next)
		require.Equal(t, types.LaneHeight(0), cursor)
	}
	require.Equal(t, registry.MustEpoch(1), utils.OrPanic1(newInner(data.TestAnchor(registry.MustEpoch(1)), timestamp, &loadedState{})).applied())
}

func TestRestoreInnerInitializesAnchor(t *testing.T) {
	for _, idx := range []types.EpochIndex{0, 1} {
		t.Run(fmt.Sprint(idx), func(t *testing.T) {
			rng := utils.TestRng()
			registry, keys := epoch.GenRegistry(rng, 3)
			ep := registry.MustEpoch(idx)
			qc := types.BuildCommitQC(ep, keys, utils.None[*types.CommitQC](), nil)
			timestamp := time.Unix(42, 0)
			i := utils.OrPanic1(newInner(data.Anchor{First: utils.Some(data.AnchorFirst{CommitQC: qc, AppQC: data.TestAppQC(keys, types.NewAppProposal(types.TestChainID, qc.View(), nil))}), Epochs: data.TestAnchor(ep).Epochs}, timestamp, &loadedState{}))
			require.Equal(t, qc.Height()+1, i.roads.first)
			require.Equal(t, qc.Height()+1, i.roads.next)
			require.Equal(t, ep, i.anchor.Epochs[0])
			require.Equal(t, types.ConsensusSpec{Epoch: ep, CommitQC: utils.Some(qc), GenesisTimestamp: timestamp}, i.consensusSpec.Load())
			for lane := range ep.Committee().Lanes().All() {
				lr := qc.LaneRange(lane)
				firstBlock := lr.Next()
				require.Equal(t, firstBlock, i.lanes[lane].blocks.first)
				require.Equal(t, firstBlock, i.lanes[lane].blocks.next)
				require.Equal(t, lr.Next(), i.lanes[lane].votes[i.applied().EpochIndex()].first)
				require.Equal(t, lr.Next(), i.lanes[lane].votes[i.applied().EpochIndex()].next)
				require.Equal(t, firstBlock, i.lanes[lane].nextBlockToPersist)
			}
		})
	}
}

// newTestInnerWithLane returns an inner state at genesis, and the key and the lane of one validator.
func newTestInnerWithLane(rng utils.Rng) (*inner, types.SecretKey, types.LaneID) {
	registry, keys := epoch.GenRegistry(rng, 4)
	ep0 := registry.MustEpoch(0)
	i := utils.OrPanic1(newInner(data.TestAnchor(ep0), testGenesisTimestamp, &loadedState{}))
	return i, keys[1], ep0.Committee().Lane(keys[1].Public()).OrPanic("lane")
}

func TestInnerStoreIfNextDropsABlockThatIsNotNext(t *testing.T) {
	var parent types.LaneBlockHeaderHash

	t.Run("pruned lane", func(t *testing.T) {
		rng := utils.TestRng()
		i, key, lane := newTestInnerWithLane(rng)
		i.lanes[lane].blocks.prune(1)
		require.False(t, i.storeIfNext(testSignedBlock(key, lane, 0, parent, rng)))
		require.Equal(t, uint64(0), i.lanes[lane].blocks.Len())
	})
	t.Run("closed lane", func(t *testing.T) {
		rng := utils.TestRng()
		i, key, _ := newTestInnerWithLane(rng)
		// The state holds no lane for this ID, as for a closed lane.
		closed := types.GenLaneID(rng)
		require.False(t, i.storeIfNext(testSignedBlock(key, closed, 0, parent, rng)))
	})
	t.Run("stored height", func(t *testing.T) {
		rng := utils.TestRng()
		i, key, lane := newTestInnerWithLane(rng)
		require.True(t, i.storeIfNext(testSignedBlock(key, lane, 0, parent, rng)))
		require.False(t, i.storeIfNext(testSignedBlock(key, lane, 0, parent, rng)))
		require.Equal(t, types.LaneHeight(1), i.lanes[lane].blocks.next)
	})
}
