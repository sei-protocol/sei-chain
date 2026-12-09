package consensus

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"testing"
	"time"

	abevm "github.com/sei-protocol/sei-chain/sei-tendermint/autobahn/evm"

	"github.com/sei-protocol/sei-chain/sei-tendermint/autobahn/blockstore"
	"github.com/sei-protocol/sei-chain/sei-tendermint/autobahn/types"
	"github.com/sei-protocol/sei-chain/sei-tendermint/internal/autobahn/avail"
	"github.com/sei-protocol/sei-chain/sei-tendermint/internal/autobahn/consensus/metrics"
	"github.com/sei-protocol/sei-chain/sei-tendermint/internal/autobahn/consensus/persist"
	"github.com/sei-protocol/sei-chain/sei-tendermint/internal/autobahn/data"
	"github.com/sei-protocol/sei-chain/sei-tendermint/internal/autobahn/epoch"
	"github.com/sei-protocol/sei-chain/sei-tendermint/internal/autobahn/pb"
	"github.com/sei-protocol/sei-chain/sei-tendermint/internal/protoutils"
	"github.com/sei-protocol/sei-chain/sei-tendermint/libs/utils"
	"github.com/sei-protocol/sei-chain/sei-tendermint/libs/utils/require"
	"github.com/sei-protocol/sei-chain/sei-tendermint/libs/utils/scope"
)

func newTestBlockStore(t *testing.T, dir string) *blockstore.Store {
	t.Helper()
	cfg := utils.OrPanic1(blockstore.DefaultConfig(dir))
	store := utils.OrPanic1(blockstore.New(cfg))
	t.Cleanup(func() { _ = store.Close() })
	return store
}

func newTestDataState(t testing.TB, registry *epoch.TestRegistry) *data.State {
	store := blockstore.NewTestStore(t)
	return utils.OrPanic1(data.NewState(&data.Config{App: abevm.TestEpochApp(registry), ChainID: types.TestChainID}, store))
}

func newTestAvail(t *testing.T, registry *epoch.TestRegistry, key types.SecretKey) (*data.State, *avail.State) {
	t.Helper()
	ds := newTestDataState(t, registry)
	av, err := avail.NewState(&avail.Config{Key: key, PersistentStateDir: utils.None[string]()}, ds)
	require.NoError(t, err)
	t.Cleanup(func() { _ = av.Close() })
	return ds, av
}

// seedPersistedInner persists view-local WAL state. A tip advances the WAL to
// its next view; without one, state supplies the current view index.
func seedPersistedInner(dir string, tip utils.Option[*types.CommitQC], state *persistedInner) {
	p, _, err := persist.NewPersister[*pb.PersistedInner](utils.Some(dir), innerFile)
	if err != nil {
		panic(err)
	}
	if err := p.Persist(encodeWal(tip, state)); err != nil {
		panic(err)
	}
}

func encodeWal(tip utils.Option[*types.CommitQC], state *persistedInner) *pb.PersistedInner {
	s := *state
	if qc, ok := tip.Get(); ok {
		s.Height = qc.Height() + 1
	}
	return innerProtoConv.Encode(&s)
}

// loadInner is a test helper that loads persisted data and creates inner.
// Mirrors what NewState does: avail first (aligned to the WAL tip via PushCommitQC),
// then newInner.
func loadInner(t *testing.T, dir string, registry *epoch.TestRegistry, keys []types.SecretKey) (inner, error) {
	t.Helper()
	_, persisted, err := persist.NewPersister[*pb.PersistedInner](utils.Some(dir), innerFile)
	if err != nil {
		return inner{}, err
	}
	_, av := newTestAvail(t, registry, keys[0])
	ctx, cancel := context.WithCancel(t.Context())
	t.Cleanup(cancel)
	go func() { _ = utils.IgnoreCancel(av.Run(ctx)) }()

	if p, ok := persisted.Get(); ok {
		if height := types.RoadHeight(p.GetHeight()); height > registry.MustEpoch(0).RoadRange().First {
			if err := alignAvailToTip(ctx, t, av, registry, keys, height-1); err != nil {
				return inner{}, err
			}
		}
	}
	return newInner(persisted, av.ConsensusSpec().Load(), types.TestChainID, keys[0].Public())
}

// alignAvailToTip pushes CommitQCs from the genesis road through tipIndex
// through avail and waits until ConsensusSpec covers that tip. The QCs are freshly built for the registry —
// the tip CommitQC used at restore comes from ConsensusSpec, not the WAL.
// Callers must keep tipIndex close to the genesis road — epoch boundaries are not replayed
// in unit tests.
func alignAvailToTip(
	ctx context.Context,
	t *testing.T,
	av *avail.State,
	registry *epoch.TestRegistry,
	keys []types.SecretKey,
	tipHeight types.RoadHeight,
) error {
	t.Helper()
	first := registry.MustEpoch(0).RoadRange().First
	require.LessOrEqual(t, tipHeight, first+64, "alignAvailToTip: tip too high for unit replay")

	var prev utils.Option[*types.CommitQC]
	for height := first; height <= tipHeight; height++ {
		ep, err := registry.EpochAt(height)
		if err != nil {
			return err
		}
		qc := types.BuildCommitQC(ep, keys, prev, nil)
		if err := av.PushCommitQC(ctx, qc); err != nil {
			return err
		}
		prev = utils.Some(qc)
	}
	// Wait until persistence advances the consensus spec past tipIndex.
	_, err := av.ConsensusSpec().Wait(ctx, func(sp types.ConsensusSpec) bool {
		return sp.Height() > tipHeight
	})
	return err
}

// makePrepareQC creates a PrepareQC with valid signatures from the given keys.
func makePrepareQC(keys []types.SecretKey, proposal *types.Proposal) *types.PrepareQC {
	var votes []*types.Signed[*types.PrepareVote]
	for _, k := range keys {
		votes = append(votes, k.Sign(types.NewPrepareVote(proposal)))
	}
	return types.NewPrepareQC(votes)
}

// specAtTip returns the ConsensusSpec whose tip is the CommitQC at tipHeight, the last of a chain of
// CommitQCs that starts at the first road of epoch 0.
func specAtTip(registry *epoch.TestRegistry, keys []types.SecretKey, tipHeight types.RoadHeight) types.ConsensusSpec {
	var tip utils.Option[*types.CommitQC]
	for height := registry.MustEpoch(0).RoadRange().First; height <= tipHeight; height++ {
		tip = utils.Some(types.BuildCommitQC(utils.OrPanic1(registry.EpochAt(height)), keys, tip, nil))
	}
	return types.ConsensusSpec{CommitQC: tip, Epoch: utils.OrPanic1(registry.EpochAt(tipHeight + 1))}
}

func TestNewInnerEmpty(t *testing.T) {
	rng := utils.TestRng()
	registry, keys := epoch.GenRegistry(rng, 1)
	_, av := newTestAvail(t, registry, keys[0])
	i, err := newInner(utils.None[*pb.PersistedInner](), av.ConsensusSpec().Load(), types.TestChainID, keys[0].Public())
	require.NoError(t, err)
	require.False(t, i.PrepareVote.IsPresent(), "prepareVote should be None")
	require.False(t, i.CommitVote.IsPresent(), "commitVote should be None")
	require.False(t, i.TimeoutVote.IsPresent(), "timeoutVote should be None")
	require.Equal(t, types.EpochIndex(0), i.spec.Epoch.EpochIndex())
	require.Equal(t, registry.MustEpoch(0).RoadRange().First, i.Height)
}

// TestNewInner_RejectsWALAheadOfSpec: after avail catch-up, ConsensusSpec must
// cover the WAL. A WAL Index ahead of the spec is a failed catch-up.
func TestNewInner_RejectsWALAheadOfSpec(t *testing.T) {
	rng := utils.TestRng()
	registry, keys := epoch.GenRegistry(rng, 4)

	ep0 := registry.MustEpoch(0)
	ep1 := registry.MustEpoch(1)

	last := registry.LastRoad(0)
	voteProposal := types.ProposalAt(ep0, types.View{Height: last - 1, Number: 0})
	prev := types.NewCommitQC([]*types.Signed[*types.CommitVote]{
		keys[0].Sign(types.NewCommitVote(types.BuildPrepareQC(keys, voteProposal))),
	})
	qcLast := types.BuildCommitQC(ep0, keys, utils.Some(prev), nil)
	require.Equal(t, last, qcLast.Height())

	// Spec tip still None (genesis-shaped stand-in for a withheld tip).
	view := types.View{Height: last + 1, Number: 0, EpochIndex: 1}
	proposal := types.GenProposalForEpoch(rng, ep1, view)
	vote := keys[0].Sign(types.NewPrepareVote(proposal))
	persistedTip := utils.Some(qcLast)
	persisted := persistedInner{PrepareVote: utils.Some(vote)}

	genesis := types.ConsensusSpec{CommitQC: utils.None[*types.CommitQC](), Epoch: ep0}
	_, err := newInner(utils.Some(encodeWal(persistedTip, &persisted)), genesis, types.TestChainID, keys[0].Public())
	require.ErrorIs(t, err, ErrAvailBehindConsensus)
}

func TestNewInner_SpecAheadDiscardsWAL(t *testing.T) {
	rng := utils.TestRng()
	registry, keys := epoch.GenRegistry(rng, 3)
	ep0 := registry.MustEpoch(0)

	proposal := types.GenProposalForEpoch(rng, ep0, types.View{Height: ep0.RoadRange().First, Number: 0})
	wal := persistedInner{
		Height:      ep0.RoadRange().First,
		PrepareVote: utils.Some(keys[0].Sign(types.NewPrepareVote(proposal))),
		PrepareQC:   utils.Some(makePrepareQC(keys, proposal)),
	}
	spec := advancingSpec(keys, registry)
	require.Greater(t, spec.Height(), ep0.RoadRange().First)

	i, err := newInner(utils.Some(encodeWal(utils.None[*types.CommitQC](), &wal)), spec, types.TestChainID, keys[0].Public())
	require.NoError(t, err)
	require.Equal(t, spec.Height(), i.Height)
	require.Equal(t, spec.Height(), i.View().Height)
	require.Equal(t, spec.Epoch.EpochIndex(), i.spec.Epoch.EpochIndex())
	requireNoPerView(t, i)
}

// A restart in the same view keeps the stored PrepareQC only when its header names the tip CommitQC as parent.
func TestNewInnerRejectsAStoredPrepareQCWithAWrongParent(t *testing.T) {
	rng := utils.TestRng()
	registry, keys := epoch.GenRegistry(rng, 3)
	spec := advancingSpec(keys, registry)
	view := types.View{Height: spec.Height(), EpochIndex: spec.Epoch.EpochIndex()}
	load := func(parentHash utils.Option[types.RoadBlockHeaderHash]) (inner, error) {
		wal := persistedInner{
			Height:    spec.Height(),
			PrepareQC: utils.Some(makePrepareQC(keys, types.ProposalWithParentHash(spec.Epoch, view, spec.CommitQC, parentHash))),
		}
		return newInner(utils.Some(encodeWal(utils.None[*types.CommitQC](), &wal)), spec, types.TestChainID, keys[0].Public())
	}
	for _, wrong := range []utils.Option[types.RoadBlockHeaderHash]{
		utils.None[types.RoadBlockHeaderHash](),
		utils.Some(types.GenRoadBlockHeaderHash(rng)),
	} {
		_, err := load(wrong)
		require.ErrorIs(t, err, types.ErrParentMismatch)
	}
	i, err := load(spec.ParentHeader().Map((*types.RoadBlockHeader).Hash))
	require.NoError(t, err)
	require.True(t, i.PrepareQC.IsPresent())
}

func TestNewInnerRejectsAWALOfAnotherChain(t *testing.T) {
	rng := utils.TestRng()
	registry, keys := epoch.GenRegistry(rng, 3)
	spec := advancingSpec(keys, registry)
	view := types.View{Height: spec.Height(), EpochIndex: spec.Epoch.EpochIndex()}
	proposal := types.ProposalWithParentHash(spec.Epoch, view, spec.CommitQC, spec.ParentHeader().Map((*types.RoadBlockHeader).Hash))
	for name, wal := range map[string]persistedInner{
		"PrepareQC":   {Height: spec.Height(), PrepareQC: utils.Some(makePrepareQC(keys, proposal))},
		"PrepareVote": {Height: spec.Height(), PrepareVote: utils.Some(keys[0].Sign(types.NewPrepareVote(proposal)))},
		"TimeoutQC":   {Height: spec.Height(), TimeoutQC: utils.Some(makeTimeoutQC(keys, view, utils.None[*types.PrepareQC]()))},
		"TimeoutVote": {Height: spec.Height(), TimeoutVote: utils.Some(types.NewFullTimeoutVote(types.TestChainID, keys[0], view, utils.None[*types.PrepareQC]()))},
	} {
		t.Run(name, func(t *testing.T) {
			loaded := utils.Some(encodeWal(utils.None[*types.CommitQC](), &wal))
			_, err := newInner(loaded, spec, types.TestChainID, keys[0].Public())
			require.NoError(t, err)
			_, err = newInner(loaded, spec, types.OtherTestChainID, keys[0].Public())
			types.RequireWrongChainID(t, err, types.TestChainID, types.OtherTestChainID)
		})
	}
}

// A WAL whose PrepareQC passes the check of the node is still refused when its CommitVote names another chain.
func TestNewInnerRejectsACommitVoteOfAnotherChain(t *testing.T) {
	rng := utils.TestRng()
	registry, keys := epoch.GenRegistry(rng, 3)
	spec := advancingSpec(keys, registry)
	view := types.View{Height: spec.Height(), EpochIndex: spec.Epoch.EpochIndex()}
	proposal := types.ProposalWithParentHash(spec.Epoch, view, spec.CommitQC, spec.ParentHeader().Map((*types.RoadBlockHeader).Hash))
	commitVote := keys[0].Sign(types.NewCommitVote(makePrepareQC(keys, proposal)))
	// The PrepareQC names the chain of the node, so only the CommitVote check can refuse the WAL.
	raw := types.ProposalConv.Encode(proposal)
	raw.Header.ChainId = new(uint64(types.OtherTestChainID))
	nodeProposal := utils.OrPanic1(types.ProposalConv.Decode(raw))
	wal := persistedInner{Height: spec.Height(), PrepareQC: utils.Some(makePrepareQC(keys, nodeProposal)), CommitVote: utils.Some(commitVote)}
	_, err := newInner(utils.Some(encodeWal(utils.None[*types.CommitQC](), &wal)), spec, types.OtherTestChainID, keys[0].Public())
	types.RequireWrongChainID(t, err, types.TestChainID, types.OtherTestChainID)
}

// TestRestore_BoundaryCatchUpSpecCoversWAL is the restart invariant blind-Spec
// trust depends on. After avail catch-up advances epoch 1 at the LastRoad(0)
// tip, ConsensusSpec must republish that tip so a WAL at the same tip restores
// without ErrAvailBehindConsensus and keeps anti-equivocation votes.
func TestRestore_BoundaryCatchUpSpecCoversWAL(t *testing.T) {
	rng := utils.TestRng()
	registry, keys := epoch.GenRegistry(rng, 4)

	ds := newTestDataState(t, registry)
	av, err := avail.NewState(&avail.Config{Key: keys[0], PersistentStateDir: utils.None[string]()}, ds)
	require.NoError(t, err)
	t.Cleanup(func() { _ = av.Close() })

	last := registry.LastRoad(0)
	var spec types.ConsensusSpec
	require.NoError(t, scope.Run(t.Context(), func(ctx context.Context, s scope.Scope) error {
		s.SpawnBgNamed("data.Run", func() error {
			return utils.IgnoreCancel(ds.Run(ctx))
		})
		s.SpawnBgNamed("avail.Run", func() error {
			return utils.IgnoreCancel(av.Run(ctx))
		})
		if err := avail.TestAdvanceToEpoch(ctx, av, keys, registry, 1); err != nil {
			return fmt.Errorf("TestAdvanceToEpoch: %w", err)
		}
		if _, err := av.ConsensusSpec().Wait(ctx, func(sp types.ConsensusSpec) bool {
			c, ok := sp.CommitQC.Get()
			return ok && c.Height() >= last
		}); err != nil {
			return fmt.Errorf("wait durable tip: %w", err)
		}
		got, err := av.ConsensusSpec().Wait(ctx, func(sp types.ConsensusSpec) bool {
			cqc, ok := sp.CommitQC.Get()
			return ok && cqc.Height() >= last && sp.Epoch.EpochIndex() >= 1
		})
		if err != nil {
			return fmt.Errorf("wait ConsensusSpec: %w", err)
		}
		spec = got
		return nil
	}))

	tip, ok := spec.CommitQC.Get()
	require.True(t, ok)
	require.Equal(t, last, tip.Height(), "catch-up must republish the boundary tip, not withhold")
	require.Equal(t, types.EpochIndex(1), spec.Epoch.EpochIndex())

	view := types.View{Height: last + 1, Number: 0, EpochIndex: 1}
	proposal := types.GenProposalForEpoch(rng, spec.Epoch, view)
	vote := keys[0].Sign(types.NewPrepareVote(proposal))
	persistedTip := spec.CommitQC
	persisted := persistedInner{PrepareVote: utils.Some(vote)}

	i, err := newInner(utils.Some(encodeWal(persistedTip, &persisted)), spec, types.TestChainID, keys[0].Public())
	require.NoError(t, err)
	require.Equal(t, last+1, i.View().Height)
	require.Equal(t, types.EpochIndex(1), i.spec.Epoch.EpochIndex())
	got, ok := i.PrepareVote.Get()
	require.True(t, ok, "equal-tip restore must keep anti-equivocation vote")
	require.Equal(t, view, got.Msg().View())
}

func TestNewInnerPrepareVote(t *testing.T) {
	rng := utils.TestRng()
	dir := t.TempDir()

	// Create and persist a prepare vote at genesis view
	registry, keys := epoch.GenRegistry(rng, 1)
	ep0 := registry.MustEpoch(0)
	key := keys[0]
	genesisProposal := types.GenProposalForEpoch(rng, ep0, types.View{Height: ep0.RoadRange().First, Number: 0})
	vote := key.Sign(types.NewPrepareVote(genesisProposal))

	seedPersistedInner(dir, utils.None[*types.CommitQC](), &persistedInner{
		Height:      ep0.RoadRange().First,
		PrepareVote: utils.Some(vote),
	})

	// Load and verify
	i, err := loadInner(t, dir, registry, keys)
	require.NoError(t, err)
	loaded, ok := i.PrepareVote.Get()
	require.True(t, ok, "prepareVote should be Some")
	require.NoError(t, utils.TestDiff(vote, loaded))
}

func TestNewInnerCommitVote(t *testing.T) {
	rng := utils.TestRng()
	dir := t.TempDir()

	// Create and persist a commit vote at genesis view
	registry, keys := epoch.GenRegistry(rng, 1)
	ep0 := registry.MustEpoch(0)
	key := keys[0]
	genesisProposal := types.GenProposalForEpoch(rng, ep0, types.View{Height: ep0.RoadRange().First, Number: 0})
	prepareQC := makePrepareQC([]types.SecretKey{key}, genesisProposal)
	vote := key.Sign(types.NewCommitVote(prepareQC))

	seedPersistedInner(dir, utils.None[*types.CommitQC](), &persistedInner{
		Height:     ep0.RoadRange().First,
		PrepareQC:  utils.Some(prepareQC),
		CommitVote: utils.Some(vote),
	})

	// Load and verify
	i, err := loadInner(t, dir, registry, keys)
	require.NoError(t, err)
	loaded, ok := i.CommitVote.Get()
	require.True(t, ok, "commitVote should be Some")
	require.NoError(t, utils.TestDiff(vote, loaded))
}

func TestNewInnerTimeoutVote(t *testing.T) {
	rng := utils.TestRng()
	dir := t.TempDir()

	// Create and persist a timeout vote at genesis view
	registry, keys := epoch.GenRegistry(rng, 1)
	ep0 := registry.MustEpoch(0)
	key := keys[0]
	vote := types.NewFullTimeoutVote(types.TestChainID, key, types.View{Height: ep0.RoadRange().First, Number: 0}, utils.None[*types.PrepareQC]())

	seedPersistedInner(dir, utils.None[*types.CommitQC](), &persistedInner{
		Height:      ep0.RoadRange().First,
		TimeoutVote: utils.Some(vote),
	})

	// Load and verify
	i, err := loadInner(t, dir, registry, keys)
	require.NoError(t, err)
	loaded, ok := i.TimeoutVote.Get()
	require.True(t, ok, "timeoutVote should be Some")
	require.NoError(t, utils.TestDiff(vote, loaded))
}

func TestNewInnerAllVotes(t *testing.T) {
	rng := utils.TestRng()
	dir := t.TempDir()

	// Create all vote types at genesis view
	registry, keys := epoch.GenRegistry(rng, 1)
	ep0 := registry.MustEpoch(0)
	key := keys[0]
	genesisProposal := types.GenProposalForEpoch(rng, ep0, types.View{Height: ep0.RoadRange().First, Number: 0})
	prepareQC := makePrepareQC([]types.SecretKey{key}, genesisProposal)
	prepareVote := key.Sign(types.NewPrepareVote(genesisProposal))
	commitVote := key.Sign(types.NewCommitVote(prepareQC))
	timeoutVote := types.NewFullTimeoutVote(types.TestChainID, key, types.View{Height: ep0.RoadRange().First, Number: 0}, utils.None[*types.PrepareQC]())

	seedPersistedInner(dir, utils.None[*types.CommitQC](), &persistedInner{
		Height:      ep0.RoadRange().First,
		PrepareQC:   utils.Some(prepareQC),
		PrepareVote: utils.Some(prepareVote),
		CommitVote:  utils.Some(commitVote),
		TimeoutVote: utils.Some(timeoutVote),
	})

	// Load and verify all
	i, err := loadInner(t, dir, registry, keys)
	require.NoError(t, err)
	require.True(t, i.PrepareVote.IsPresent(), "prepareVote should be Some")
	require.True(t, i.CommitVote.IsPresent(), "commitVote should be Some")
	require.True(t, i.TimeoutVote.IsPresent(), "timeoutVote should be Some")
}

func TestNewInnerPartialState(t *testing.T) {
	rng := utils.TestRng()
	dir := t.TempDir()

	// Only persist prepareVote
	registry, keys := epoch.GenRegistry(rng, 1)
	ep0 := registry.MustEpoch(0)
	key := keys[0]
	genesisProposal := types.GenProposalForEpoch(rng, ep0, types.View{Height: ep0.RoadRange().First, Number: 0})
	prepareVote := key.Sign(types.NewPrepareVote(genesisProposal))

	seedPersistedInner(dir, utils.None[*types.CommitQC](), &persistedInner{
		Height:      ep0.RoadRange().First,
		PrepareVote: utils.Some(prepareVote),
	})

	// Load - only prepareVote should be present
	i, err := loadInner(t, dir, registry, keys)
	require.NoError(t, err)
	require.True(t, i.PrepareVote.IsPresent(), "prepareVote should be Some")
	require.False(t, i.CommitVote.IsPresent(), "commitVote should be None")
	require.False(t, i.TimeoutVote.IsPresent(), "timeoutVote should be None")
}

func TestNewInnerCommitQC(t *testing.T) {
	rng := utils.TestRng()
	dir := t.TempDir()
	registry, keys := epoch.GenRegistry(rng, 3)
	ep0 := registry.MustEpoch(0)

	// Create a CommitQC at height firstRoad+5
	proposal := types.GenProposalForEpoch(rng, ep0, types.View{Height: ep0.RoadRange().First + 5, Number: 0})
	vote := types.NewCommitVote(types.BuildPrepareQC(keys, proposal))
	var votes []*types.Signed[*types.CommitVote]
	for _, k := range keys {
		votes = append(votes, k.Sign(vote))
	}
	qc := types.NewCommitQC(votes)

	seedPersistedInner(dir, utils.Some(qc), &persistedInner{})

	// Load and verify
	i, err := loadInner(t, dir, registry, keys)
	require.NoError(t, err)
	require.True(t, i.spec.CommitQC.IsPresent(), "CommitQC should be loaded")
	loadedQC, ok := i.spec.CommitQC.Get()
	require.True(t, ok)
	require.Equal(t, ep0.RoadRange().First+5, loadedQC.Height())
	// View should be (firstRoad+6, 0) since CommitQC at height firstRoad+5 advances to height firstRoad+6
	require.Equal(t, types.View{Height: ep0.RoadRange().First + 6, Number: 0}, i.View())
}

func TestNewInnerTimeoutQC(t *testing.T) {
	rng := utils.TestRng()
	dir := t.TempDir()
	registry, keys := epoch.GenRegistry(rng, 3)
	ep0 := registry.MustEpoch(0)

	// Create a CommitQC at height firstRoad+5 (required for TimeoutQC at height firstRoad+6)
	qcProposal := types.GenProposalForEpoch(rng, ep0, types.View{Height: ep0.RoadRange().First + 5, Number: 0})
	qcVote := types.NewCommitVote(types.BuildPrepareQC(keys, qcProposal))
	var qcVotes []*types.Signed[*types.CommitVote]
	for _, k := range keys {
		qcVotes = append(qcVotes, k.Sign(qcVote))
	}
	commitQC := types.NewCommitQC(qcVotes)

	// Create TimeoutQC at (firstRoad+6, 2) - this advances view to (firstRoad+6, 3)
	var timeoutVotes []*types.FullTimeoutVote
	for _, k := range keys {
		timeoutVotes = append(timeoutVotes, types.NewFullTimeoutVote(types.TestChainID, k, types.View{Height: ep0.RoadRange().First + 6, Number: 2}, utils.None[*types.PrepareQC]()))
	}
	timeoutQC := types.NewTimeoutQC(timeoutVotes)

	seedPersistedInner(dir, utils.Some(commitQC), &persistedInner{TimeoutQC: utils.Some(timeoutQC)})

	// Load and verify
	i, err := loadInner(t, dir, registry, keys)
	require.NoError(t, err)
	require.True(t, i.TimeoutQC.IsPresent(), "TimeoutQC should be loaded")
	// View should be (firstRoad+6, 3) since TimeoutQC at (firstRoad+6, 2) advances to (firstRoad+6, 3)
	require.Equal(t, types.View{Height: ep0.RoadRange().First + 6, Number: 3}, i.View())
}

func TestNewInnerTimeoutQCOnlyGenesis(t *testing.T) {
	rng := utils.TestRng()
	dir := t.TempDir()
	registry, keys := epoch.GenRegistry(rng, 3)
	ep0 := registry.MustEpoch(0)

	// Create TimeoutQC at the genesis road, number 2 - no CommitQC needed
	var timeoutVotes []*types.FullTimeoutVote
	for _, k := range keys {
		timeoutVotes = append(timeoutVotes, types.NewFullTimeoutVote(types.TestChainID, k, types.View{Height: ep0.RoadRange().First, Number: 2}, utils.None[*types.PrepareQC]()))
	}
	timeoutQC := types.NewTimeoutQC(timeoutVotes)

	seedPersistedInner(dir, utils.None[*types.CommitQC](), &persistedInner{
		Height:    ep0.RoadRange().First,
		TimeoutQC: utils.Some(timeoutQC),
	})

	// Load and verify - should work without CommitQC at the genesis road
	i, err := loadInner(t, dir, registry, keys)
	require.NoError(t, err)
	require.True(t, i.TimeoutQC.IsPresent(), "TimeoutQC should be loaded")
	require.Equal(t, types.View{Height: ep0.RoadRange().First, Number: 3}, i.View())
}

func TestNewInnerTimeoutQCWithoutCommitQCError(t *testing.T) {
	rng := utils.TestRng()
	dir := t.TempDir()
	registry, keys := epoch.GenRegistry(rng, 3)
	ep0 := registry.MustEpoch(0)

	// Create TimeoutQC at height firstRoad+6 WITHOUT CommitQC at height firstRoad+5
	var timeoutVotes []*types.FullTimeoutVote
	for _, k := range keys {
		timeoutVotes = append(timeoutVotes, types.NewFullTimeoutVote(types.TestChainID, k, types.View{Height: ep0.RoadRange().First + 6, Number: 0}, utils.None[*types.PrepareQC]()))
	}
	timeoutQC := types.NewTimeoutQC(timeoutVotes)

	seedPersistedInner(dir, utils.None[*types.CommitQC](), &persistedInner{
		Height:    ep0.RoadRange().First,
		TimeoutQC: utils.Some(timeoutQC),
	})

	// Should return error - TimeoutQC at height firstRoad+6 requires CommitQC at height firstRoad+5
	_, err := loadInner(t, dir, registry, keys)
	require.Error(t, err)
	require.Contains(t, err.Error(), "corrupt persisted state")
}

func TestNewInnerTimeoutQCAheadOfCommitQCError(t *testing.T) {
	rng := utils.TestRng()
	dir := t.TempDir()
	registry, keys := epoch.GenRegistry(rng, 3)
	ep0 := registry.MustEpoch(0)

	// Create CommitQC at height firstRoad+5
	qcProposal := types.GenProposalForEpoch(rng, ep0, types.View{Height: ep0.RoadRange().First + 5, Number: 0})
	qcVote := types.NewCommitVote(types.BuildPrepareQC(keys, qcProposal))
	var qcVotes []*types.Signed[*types.CommitVote]
	for _, k := range keys {
		qcVotes = append(qcVotes, k.Sign(qcVote))
	}
	commitQC := types.NewCommitQC(qcVotes)

	// Create TimeoutQC at height firstRoad+10 (way ahead of CommitQC)
	var timeoutVotes []*types.FullTimeoutVote
	for _, k := range keys {
		timeoutVotes = append(timeoutVotes, types.NewFullTimeoutVote(types.TestChainID, k, types.View{Height: ep0.RoadRange().First + 10, Number: 0}, utils.None[*types.PrepareQC]()))
	}
	timeoutQC := types.NewTimeoutQC(timeoutVotes)

	seedPersistedInner(dir, utils.Some(commitQC), &persistedInner{TimeoutQC: utils.Some(timeoutQC)})

	// Should return error - TimeoutQC index must equal CommitQC.Height + 1
	_, err := loadInner(t, dir, registry, keys)
	require.Error(t, err)
	require.Contains(t, err.Error(), "corrupt persisted state")
}

func TestNewInnerViewSpecStaleTimeoutQC(t *testing.T) {
	rng := utils.TestRng()
	dir := t.TempDir()
	registry, keys := epoch.GenRegistry(rng, 3)
	ep0 := registry.MustEpoch(0)

	// Create CommitQC at height firstRoad+10
	qcProposal := types.GenProposalForEpoch(rng, ep0, types.View{Height: ep0.RoadRange().First + 10, Number: 0})
	qcVote := types.NewCommitVote(types.BuildPrepareQC(keys, qcProposal))
	var qcVotes []*types.Signed[*types.CommitVote]
	for _, k := range keys {
		qcVotes = append(qcVotes, k.Sign(qcVote))
	}
	commitQC := types.NewCommitQC(qcVotes)

	// Create TimeoutQC at height firstRoad+5 (stale - behind CommitQC).
	// Since inner is persisted atomically, a mismatched index is always corrupt.
	var timeoutVotes []*types.FullTimeoutVote
	for _, k := range keys {
		timeoutVotes = append(timeoutVotes, types.NewFullTimeoutVote(types.TestChainID, k, types.View{Height: ep0.RoadRange().First + 5, Number: 2}, utils.None[*types.PrepareQC]()))
	}
	timeoutQC := types.NewTimeoutQC(timeoutVotes)

	seedPersistedInner(dir, utils.Some(commitQC), &persistedInner{TimeoutQC: utils.Some(timeoutQC)})

	// Load - stale TimeoutQC should be treated as corrupt state
	_, err := loadInner(t, dir, registry, keys)
	require.Error(t, err)
	require.Contains(t, err.Error(), "corrupt persisted state")
}

func TestNewInnerViewSpecValidBothQCs(t *testing.T) {
	rng := utils.TestRng()
	dir := t.TempDir()
	registry, keys := epoch.GenRegistry(rng, 3)
	ep0 := registry.MustEpoch(0)

	// Create CommitQC at height firstRoad+5
	qcProposal := types.GenProposalForEpoch(rng, ep0, types.View{Height: ep0.RoadRange().First + 5, Number: 0})
	qcVote := types.NewCommitVote(types.BuildPrepareQC(keys, qcProposal))
	var qcVotes []*types.Signed[*types.CommitVote]
	for _, k := range keys {
		qcVotes = append(qcVotes, k.Sign(qcVote))
	}
	commitQC := types.NewCommitQC(qcVotes)

	// Create TimeoutQC at height firstRoad+6, number 2 (valid - exactly CommitQC.Height + 1)
	var timeoutVotes []*types.FullTimeoutVote
	for _, k := range keys {
		timeoutVotes = append(timeoutVotes, types.NewFullTimeoutVote(types.TestChainID, k, types.View{Height: ep0.RoadRange().First + 6, Number: 2}, utils.None[*types.PrepareQC]()))
	}
	timeoutQC := types.NewTimeoutQC(timeoutVotes)

	seedPersistedInner(dir, utils.Some(commitQC), &persistedInner{TimeoutQC: utils.Some(timeoutQC)})

	// Load - both should be present
	i, err := loadInner(t, dir, registry, keys)
	require.NoError(t, err)
	require.True(t, i.spec.CommitQC.IsPresent(), "CommitQC should be loaded")
	require.True(t, i.TimeoutQC.IsPresent(), "TimeoutQC should be loaded")
	// View should be (firstRoad+6, 3) - TimeoutQC at (firstRoad+6, 2) advances to (firstRoad+6, 3)
	require.Equal(t, types.View{Height: ep0.RoadRange().First + 6, Number: 3}, i.View())
}

func TestNewInnerStaleVoteError(t *testing.T) {
	rng := utils.TestRng()
	dir := t.TempDir()
	registry, keys := epoch.GenRegistry(rng, 3)
	ep0 := registry.MustEpoch(0)

	// Create CommitQC at height firstRoad+5 -> current view is (firstRoad+6, 0)
	qcProposal := types.GenProposalForEpoch(rng, ep0, types.View{Height: ep0.RoadRange().First + 5, Number: 0})
	qcVote := types.NewCommitVote(types.BuildPrepareQC(keys, qcProposal))
	var qcVotes []*types.Signed[*types.CommitVote]
	for _, k := range keys {
		qcVotes = append(qcVotes, k.Sign(qcVote))
	}
	commitQC := types.NewCommitQC(qcVotes)

	// Create stale vote at view (firstRoad+3, 0) - before current view (firstRoad+6, 0).
	// Since inner is persisted atomically, a mismatched view is corrupt.
	staleProposal := types.GenProposalForEpoch(rng, ep0, types.View{Height: ep0.RoadRange().First + 3, Number: 0})
	staleVote := keys[0].Sign(types.NewPrepareVote(staleProposal))

	seedPersistedInner(dir, utils.Some(commitQC), &persistedInner{PrepareVote: utils.Some(staleVote)})

	_, err := loadInner(t, dir, registry, keys)
	require.Error(t, err)
	require.Contains(t, err.Error(), "corrupt persisted state")
}

func TestNewInnerFuturePrepareVoteError(t *testing.T) {
	rng := utils.TestRng()
	dir := t.TempDir()
	registry, keys := epoch.GenRegistry(rng, 3)
	ep0 := registry.MustEpoch(0)

	// Create CommitQC at height firstRoad+5 -> current view is (firstRoad+6, 0)
	qcProposal := types.GenProposalForEpoch(rng, ep0, types.View{Height: ep0.RoadRange().First + 5, Number: 0})
	qcVote := types.NewCommitVote(types.BuildPrepareQC(keys, qcProposal))
	var qcVotes []*types.Signed[*types.CommitVote]
	for _, k := range keys {
		qcVotes = append(qcVotes, k.Sign(qcVote))
	}
	commitQC := types.NewCommitQC(qcVotes)

	// Create future vote at view (firstRoad+10, 0) - ahead of current view (firstRoad+6, 0)
	futureProposal := types.GenProposalForEpoch(rng, ep0, types.View{Height: ep0.RoadRange().First + 10, Number: 0})
	futureVote := keys[0].Sign(types.NewPrepareVote(futureProposal))

	seedPersistedInner(dir, utils.Some(commitQC), &persistedInner{PrepareVote: utils.Some(futureVote)})

	// Should return error - future votes indicate corrupt state
	_, err := loadInner(t, dir, registry, keys)
	require.Error(t, err)
	require.Contains(t, err.Error(), "corrupt persisted state")
}

func TestNewInnerFutureCommitVoteError(t *testing.T) {
	rng := utils.TestRng()
	dir := t.TempDir()
	registry, keys := epoch.GenRegistry(rng, 3)
	ep0 := registry.MustEpoch(0)

	// Create CommitQC at height firstRoad+5 -> current view is (firstRoad+6, 0)
	qcProposal := types.GenProposalForEpoch(rng, ep0, types.View{Height: ep0.RoadRange().First + 5, Number: 0})
	qcVote := types.NewCommitVote(types.BuildPrepareQC(keys, qcProposal))
	var qcVotes []*types.Signed[*types.CommitVote]
	for _, k := range keys {
		qcVotes = append(qcVotes, k.Sign(qcVote))
	}
	commitQC := types.NewCommitQC(qcVotes)

	// Create future commit vote at view (firstRoad+10, 0)
	futureProposal := types.GenProposalForEpoch(rng, ep0, types.View{Height: ep0.RoadRange().First + 10, Number: 0})
	futureVote := keys[0].Sign(types.NewCommitVote(types.BuildPrepareQC(keys, futureProposal)))

	seedPersistedInner(dir, utils.Some(commitQC), &persistedInner{CommitVote: utils.Some(futureVote)})

	// Should return error
	_, err := loadInner(t, dir, registry, keys)
	require.Error(t, err)
	require.Contains(t, err.Error(), "corrupt persisted state")
}

func TestNewInnerFutureTimeoutVoteError(t *testing.T) {
	rng := utils.TestRng()
	dir := t.TempDir()
	registry, keys := epoch.GenRegistry(rng, 3)
	ep0 := registry.MustEpoch(0)

	// Create CommitQC at height firstRoad+5 -> current view is (firstRoad+6, 0)
	qcProposal := types.GenProposalForEpoch(rng, ep0, types.View{Height: ep0.RoadRange().First + 5, Number: 0})
	qcVote := types.NewCommitVote(types.BuildPrepareQC(keys, qcProposal))
	var qcVotes []*types.Signed[*types.CommitVote]
	for _, k := range keys {
		qcVotes = append(qcVotes, k.Sign(qcVote))
	}
	commitQC := types.NewCommitQC(qcVotes)

	// Create future timeout vote at view (firstRoad+10, 0)
	futureVote := types.NewFullTimeoutVote(types.TestChainID, keys[0], types.View{Height: ep0.RoadRange().First + 10, Number: 0}, utils.None[*types.PrepareQC]())

	seedPersistedInner(dir, utils.Some(commitQC), &persistedInner{TimeoutVote: utils.Some(futureVote)})

	// Should return error
	_, err := loadInner(t, dir, registry, keys)
	require.Error(t, err)
	require.Contains(t, err.Error(), "corrupt persisted state")
}

func TestNewInnerCurrentViewVoteOk(t *testing.T) {
	rng := utils.TestRng()
	dir := t.TempDir()
	registry, keys := epoch.GenRegistry(rng, 3)
	ep0 := registry.MustEpoch(0)

	// Create CommitQC at height firstRoad+5 -> current view is (firstRoad+6, 0)
	qcProposal := types.GenProposalForEpoch(rng, ep0, types.View{Height: ep0.RoadRange().First + 5, Number: 0})
	qcVote := types.NewCommitVote(types.BuildPrepareQC(keys, qcProposal))
	var qcVotes []*types.Signed[*types.CommitVote]
	for _, k := range keys {
		qcVotes = append(qcVotes, k.Sign(qcVote))
	}
	commitQC := types.NewCommitQC(qcVotes)

	// Create vote at exactly current view (firstRoad+6, 0)
	currentProposal := types.GenProposalForEpoch(rng, ep0, types.View{Height: ep0.RoadRange().First + 6, Number: 0})
	currentVote := keys[0].Sign(types.NewPrepareVote(currentProposal))

	seedPersistedInner(dir, utils.Some(commitQC), &persistedInner{PrepareVote: utils.Some(currentVote)})

	// Should succeed - current view votes are valid
	i, err := loadInner(t, dir, registry, keys)
	require.NoError(t, err)
	require.True(t, i.PrepareVote.IsPresent(), "current view vote should be loaded")
}

func TestNewInnerTimeoutQCInvalidSignatureError(t *testing.T) {
	rng := utils.TestRng()
	dir := t.TempDir()
	registry, keys := epoch.GenRegistry(rng, 3)
	ep0 := registry.MustEpoch(0)

	// Create valid CommitQC at height firstRoad+5
	qcProposal := types.GenProposalForEpoch(rng, ep0, types.View{Height: ep0.RoadRange().First + 5, Number: 0})
	qcVote := types.NewCommitVote(types.BuildPrepareQC(keys, qcProposal))
	var qcVotes []*types.Signed[*types.CommitVote]
	for _, k := range keys {
		qcVotes = append(qcVotes, k.Sign(qcVote))
	}
	commitQC := types.NewCommitQC(qcVotes)

	// Create TimeoutQC signed by keys NOT in committee
	otherKeys := make([]types.SecretKey, 3)
	for i := range otherKeys {
		otherKeys[i] = types.GenSecretKey(rng)
	}
	var timeoutVotes []*types.FullTimeoutVote
	for _, k := range otherKeys {
		timeoutVotes = append(timeoutVotes, types.NewFullTimeoutVote(types.TestChainID, k, types.View{Height: ep0.RoadRange().First + 6, Number: 0}, utils.None[*types.PrepareQC]()))
	}
	timeoutQC := types.NewTimeoutQC(timeoutVotes)

	seedPersistedInner(dir, utils.Some(commitQC), &persistedInner{TimeoutQC: utils.Some(timeoutQC)})

	// Should return error - invalid signatures on TimeoutQC
	_, err := loadInner(t, dir, registry, keys)
	require.Error(t, err)
	require.Contains(t, err.Error(), "corrupt persisted state")
}

func TestNewInnerCurrentViewVoteInvalidSignatureError(t *testing.T) {
	rng := utils.TestRng()
	dir := t.TempDir()
	registry, keys := epoch.GenRegistry(rng, 3)
	ep0 := registry.MustEpoch(0)

	// Create valid CommitQC at height firstRoad+5 -> current view is (firstRoad+6, 0)
	qcProposal := types.GenProposalForEpoch(rng, ep0, types.View{Height: ep0.RoadRange().First + 5, Number: 0})
	qcVote := types.NewCommitVote(types.BuildPrepareQC(keys, qcProposal))
	var qcVotes []*types.Signed[*types.CommitVote]
	for _, k := range keys {
		qcVotes = append(qcVotes, k.Sign(qcVote))
	}
	commitQC := types.NewCommitQC(qcVotes)

	// Create vote at current view (firstRoad+6, 0) but signed by key NOT in committee
	otherKey := types.GenSecretKey(rng)
	currentProposal := types.GenProposalForEpoch(rng, ep0, types.View{Height: ep0.RoadRange().First + 6, Number: 0})
	badVote := otherKey.Sign(types.NewPrepareVote(currentProposal))

	seedPersistedInner(dir, utils.Some(commitQC), &persistedInner{PrepareVote: utils.Some(badVote)})

	// Should return error - current view votes must have valid signatures
	_, err := loadInner(t, dir, registry, keys)
	require.Error(t, err)
	require.Contains(t, err.Error(), "corrupt persisted state")
}

func TestNewInnerVoteFromOtherReplicaError(t *testing.T) {
	for _, tc := range []struct {
		name string
		wal  func(rng utils.Rng, keys []types.SecretKey, ep *types.Epoch) persistedInner
	}{
		{
			name: "prepare",
			wal: func(rng utils.Rng, keys []types.SecretKey, ep *types.Epoch) persistedInner {
				p := types.GenProposalForEpoch(rng, ep, types.View{Height: ep.RoadRange().First + 6, Number: 0})
				return persistedInner{PrepareVote: utils.Some(keys[1].Sign(types.NewPrepareVote(p)))}
			},
		},
		{
			name: "timeout",
			wal: func(_ utils.Rng, keys []types.SecretKey, ep *types.Epoch) persistedInner {
				return persistedInner{TimeoutVote: utils.Some(types.NewFullTimeoutVote(types.TestChainID, keys[1], types.View{Height: ep.RoadRange().First + 6, Number: 0}, utils.None[*types.PrepareQC]()))}
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rng := utils.TestRng()
			dir := t.TempDir()
			registry, keys := epoch.GenRegistry(rng, 3)
			ep0 := registry.MustEpoch(0)
			qcProposal := types.GenProposalForEpoch(rng, ep0, types.View{Height: ep0.RoadRange().First + 5, Number: 0})
			qcVote := types.NewCommitVote(types.BuildPrepareQC(keys, qcProposal))
			var qcVotes []*types.Signed[*types.CommitVote]
			for _, k := range keys {
				qcVotes = append(qcVotes, k.Sign(qcVote))
			}
			wal := tc.wal(rng, keys, ep0)
			seedPersistedInner(dir, utils.Some(types.NewCommitQC(qcVotes)), &wal)
			_, err := loadInner(t, dir, registry, keys)
			require.Error(t, err)
		})
	}
}

func TestNewInnerStaleVoteInvalidSignatureError(t *testing.T) {
	rng := utils.TestRng()
	dir := t.TempDir()
	registry, keys := epoch.GenRegistry(rng, 3)
	ep0 := registry.MustEpoch(0)

	// Create valid CommitQC at height firstRoad+5 -> current view is (firstRoad+6, 0)
	qcProposal := types.GenProposalForEpoch(rng, ep0, types.View{Height: ep0.RoadRange().First + 5, Number: 0})
	qcVote := types.NewCommitVote(types.BuildPrepareQC(keys, qcProposal))
	var qcVotes []*types.Signed[*types.CommitVote]
	for _, k := range keys {
		qcVotes = append(qcVotes, k.Sign(qcVote))
	}
	commitQC := types.NewCommitQC(qcVotes)

	// Create stale vote at (firstRoad+3, 0) signed by key NOT in committee.
	// Since inner is persisted atomically, a mismatched view is corrupt.
	otherKey := types.GenSecretKey(rng)
	staleProposal := types.GenProposalForEpoch(rng, ep0, types.View{Height: ep0.RoadRange().First + 3, Number: 0})
	badVote := otherKey.Sign(types.NewPrepareVote(staleProposal))

	seedPersistedInner(dir, utils.Some(commitQC), &persistedInner{PrepareVote: utils.Some(badVote)})

	_, err := loadInner(t, dir, registry, keys)
	require.Error(t, err)
	require.Contains(t, err.Error(), "corrupt persisted state")
}

func TestNewInnerPrepareQC(t *testing.T) {
	rng := utils.TestRng()
	dir := t.TempDir()
	registry, keys := epoch.GenRegistry(rng, 3)
	ep0 := registry.MustEpoch(0)

	// Create prepareQC at genesis view
	proposal := types.GenProposalForEpoch(rng, ep0, types.View{Height: ep0.RoadRange().First, Number: 0})
	prepareQC := makePrepareQC(keys, proposal)

	seedPersistedInner(dir, utils.None[*types.CommitQC](), &persistedInner{
		Height:    ep0.RoadRange().First,
		PrepareQC: utils.Some(prepareQC),
	})

	// Load and verify
	i, err := loadInner(t, dir, registry, keys)
	require.NoError(t, err)
	require.True(t, i.PrepareQC.IsPresent(), "prepareQC should be loaded")
}

func TestNewInnerStalePrepareQCError(t *testing.T) {
	rng := utils.TestRng()
	dir := t.TempDir()
	registry, keys := epoch.GenRegistry(rng, 3)
	ep0 := registry.MustEpoch(0)

	// Create CommitQC at height firstRoad+5 -> current view is (firstRoad+6, 0)
	qcProposal := types.GenProposalForEpoch(rng, ep0, types.View{Height: ep0.RoadRange().First + 5, Number: 0})
	qcVote := types.NewCommitVote(types.BuildPrepareQC(keys, qcProposal))
	var qcVotes []*types.Signed[*types.CommitVote]
	for _, k := range keys {
		qcVotes = append(qcVotes, k.Sign(qcVote))
	}
	commitQC := types.NewCommitQC(qcVotes)

	// Create stale prepareQC at view (firstRoad+3, 0) - before current view (firstRoad+6, 0).
	// Since inner is persisted atomically, a mismatched view is corrupt.
	staleProposal := types.GenProposalForEpoch(rng, ep0, types.View{Height: ep0.RoadRange().First + 3, Number: 0})
	stalePrepareQC := makePrepareQC(keys, staleProposal)

	seedPersistedInner(dir, utils.Some(commitQC), &persistedInner{PrepareQC: utils.Some(stalePrepareQC)})

	_, err := loadInner(t, dir, registry, keys)
	require.Error(t, err)
	require.Contains(t, err.Error(), "corrupt persisted state")
}

func TestNewInnerCommitVoteWithoutPrepareQCError(t *testing.T) {
	rng := utils.TestRng()
	dir := t.TempDir()
	registry, keys := epoch.GenRegistry(rng, 3)
	ep0 := registry.MustEpoch(0)

	// Current view is (firstRoad, 0) (no CommitQC or TimeoutQC).
	// CommitVote requires PrepareQC justification.
	proposal := types.GenProposalForEpoch(rng, ep0, types.View{Height: ep0.RoadRange().First, Number: 0})
	commitVote := keys[0].Sign(types.NewCommitVote(types.BuildPrepareQC(keys, proposal)))

	seedPersistedInner(dir, utils.None[*types.CommitQC](), &persistedInner{
		Height:     ep0.RoadRange().First,
		CommitVote: utils.Some(commitVote),
	})

	_, err := loadInner(t, dir, registry, keys)
	require.Error(t, err)
	require.Contains(t, err.Error(), "CommitVote present without PrepareQC")
}

func TestNewInnerFuturePrepareQCError(t *testing.T) {
	rng := utils.TestRng()
	dir := t.TempDir()
	registry, keys := epoch.GenRegistry(rng, 3)
	ep0 := registry.MustEpoch(0)

	// Create CommitQC at height firstRoad+5 -> current view is (firstRoad+6, 0)
	qcProposal := types.GenProposalForEpoch(rng, ep0, types.View{Height: ep0.RoadRange().First + 5, Number: 0})
	qcVote := types.NewCommitVote(types.BuildPrepareQC(keys, qcProposal))
	var qcVotes []*types.Signed[*types.CommitVote]
	for _, k := range keys {
		qcVotes = append(qcVotes, k.Sign(qcVote))
	}
	commitQC := types.NewCommitQC(qcVotes)

	// Create future prepareQC at height firstRoad+10 (> current firstRoad+6)
	futureProposal := types.GenProposalForEpoch(rng, ep0, types.View{Height: ep0.RoadRange().First + 10, Number: 0})
	prepareQC := makePrepareQC(keys, futureProposal)

	seedPersistedInner(dir, utils.Some(commitQC), &persistedInner{PrepareQC: utils.Some(prepareQC)})

	// Should return error - future prepareQC indicates corrupt state
	_, err := loadInner(t, dir, registry, keys)
	require.Error(t, err)
	require.Contains(t, err.Error(), "corrupt persisted state")
}

func TestNewInnerCurrentViewPrepareQCOk(t *testing.T) {
	rng := utils.TestRng()
	registry, keys := epoch.GenRegistry(rng, 3)
	ep0 := registry.MustEpoch(0)

	// Tip CommitQC at height firstRoad+5 -> current view is (firstRoad+6, 0)
	spec := specAtTip(registry, keys, ep0.RoadRange().First+5)

	// Create prepareQC at current view (firstRoad+6, 0), naming the tip as its parent
	currentView := types.View{Height: ep0.RoadRange().First + 6, Number: 0}
	currentProposal := types.ProposalWithParent(ep0, currentView, spec.CommitQC)
	prepareQC := makePrepareQC(keys, currentProposal)

	// Should succeed - current view prepareQC is valid
	wal := encodeWal(spec.CommitQC, &persistedInner{PrepareQC: utils.Some(prepareQC)})
	i, err := newInner(utils.Some(wal), spec, types.TestChainID, keys[0].Public())
	require.NoError(t, err)
	require.True(t, i.PrepareQC.IsPresent(), "current view prepareQC should be loaded")
}

func TestNewInnerCurrentViewPrepareQCInvalidSignatureError(t *testing.T) {
	rng := utils.TestRng()
	dir := t.TempDir()
	registry, keys := epoch.GenRegistry(rng, 3)
	ep0 := registry.MustEpoch(0)

	// Create CommitQC at height firstRoad+5 -> current view is (firstRoad+6, 0)
	qcProposal := types.GenProposalForEpoch(rng, ep0, types.View{Height: ep0.RoadRange().First + 5, Number: 0})
	qcVote := types.NewCommitVote(types.BuildPrepareQC(keys, qcProposal))
	var qcVotes []*types.Signed[*types.CommitVote]
	for _, k := range keys {
		qcVotes = append(qcVotes, k.Sign(qcVote))
	}
	commitQC := types.NewCommitQC(qcVotes)

	// Create prepareQC at current view (firstRoad+6, 0) but signed by keys NOT in committee
	otherKeys := make([]types.SecretKey, 3)
	for i := range otherKeys {
		otherKeys[i] = types.GenSecretKey(rng)
	}
	currentProposal := types.GenProposalForEpoch(rng, ep0, types.View{Height: ep0.RoadRange().First + 6, Number: 0})
	prepareQC := makePrepareQC(otherKeys, currentProposal)

	seedPersistedInner(dir, utils.Some(commitQC), &persistedInner{PrepareQC: utils.Some(prepareQC)})

	// Should return error - current view prepareQC has invalid signatures
	_, err := loadInner(t, dir, registry, keys)
	require.Error(t, err)
	require.Contains(t, err.Error(), "corrupt persisted state")
}

func TestNewInnerPrepareQCIncludedInTimeoutVote(t *testing.T) {
	rng := utils.TestRng()
	registry, keys := epoch.GenRegistry(rng, 3)
	ep0 := registry.MustEpoch(0)
	voteKey := keys[0]

	// Tip CommitQC at height firstRoad+5 -> current view is (firstRoad+6, 0)
	spec := specAtTip(registry, keys, ep0.RoadRange().First+5)

	// Create prepareQC at current view (firstRoad+6, 0), naming the tip as its parent
	view := types.View{Height: ep0.RoadRange().First + 6, Number: 0}
	currentProposal := types.ProposalWithParent(ep0, view, spec.CommitQC)
	prepareQC := makePrepareQC(keys, currentProposal)

	// Load state
	wal := encodeWal(spec.CommitQC, &persistedInner{PrepareQC: utils.Some(prepareQC)})
	i, err := newInner(utils.Some(wal), spec, types.TestChainID, voteKey.Public())
	require.NoError(t, err)
	require.True(t, i.PrepareQC.IsPresent(), "prepareQC should be loaded")

	// Simulate what voteTimeout does: create a FullTimeoutVote using i.PrepareQC
	currentView := i.View()
	timeoutVote := types.NewFullTimeoutVote(types.TestChainID, voteKey, currentView, i.PrepareQC)

	// The timeoutVote should pass verification (which checks prepareQC is correctly included)
	err = timeoutVote.Verify(types.TestChainID, ep0)
	require.NoError(t, err, "timeoutVote with loaded prepareQC should verify")

	// Verify the loaded prepareQC matches what we persisted
	loadedPrepareQC, ok := i.PrepareQC.Get()
	require.True(t, ok)
	require.Equal(t, currentProposal.View(), loadedPrepareQC.View(),
		"loaded prepareQC should have the correct view")
}

// failPersister is a Persister that always returns an error.
type failPersister[T protoutils.Message] struct{ err error }

func (f failPersister[T]) Persist(T) error { return f.err }

func TestRunOutputsPersistErrorPropagates(t *testing.T) {
	// Verify that a persist error in runOutputs propagates
	// and terminates the consensus component (instead of panicking).
	dir := t.TempDir()
	rng := utils.TestRng()
	registry, keys := epoch.GenRegistry(rng, 4)
	store := newTestBlockStore(t, filepath.Join(dir, "blockdb"))
	ds, err := data.NewState(&data.Config{App: abevm.TestEpochApp(registry), ChainID: types.TestChainID}, store)
	if err != nil {
		t.Fatalf("data.NewState: %v", err)
	}

	wantErr := errors.New("disk on fire")
	pers := utils.Some[persist.Persister[*pb.PersistedInner]](failPersister[*pb.PersistedInner]{err: wantErr})
	cs, err := newState(&Config{
		SpecLimiter:        TestSpecLimiter(),
		Key:                keys[0],
		ViewTimeout:        func(types.View) time.Duration { return time.Hour },
		ProposalTimeout:    time.Hour,
		PersistentStateDir: utils.Some(dir),
	}, ds, pers, utils.None[*pb.PersistedInner]())
	require.NoError(t, err)

	// runOutputs should fail on the first Iter callback when it tries to persist.
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	err = cs.runOutputs(ctx)
	require.Error(t, err)
	require.ErrorIs(t, err, wantErr)
}

func newConsensusState(t *testing.T, registry *epoch.TestRegistry, key types.SecretKey) *State {
	t.Helper()
	s, err := NewState(&Config{
		SpecLimiter:     TestSpecLimiter(),
		Key:             key,
		ViewTimeout:     func(types.View) time.Duration { return time.Hour },
		ProposalTimeout: time.Hour,
	}, newTestDataState(t, registry))
	require.NoError(t, err)
	return s
}

func commitQCAtRoad(ep *types.Epoch, keys []types.SecretKey, height types.RoadHeight) *types.CommitQC {
	voteProposal := types.ProposalAt(ep, types.View{Height: height - 1, Number: 0})
	parent := types.NewCommitQC([]*types.Signed[*types.CommitVote]{
		keys[0].Sign(types.NewCommitVote(types.BuildPrepareQC(keys, voteProposal))),
	})
	qc := types.BuildCommitQC(ep, keys, utils.Some(parent), nil)
	if qc.Height() != height {
		panic("commitQCAtRoad: BuildCommitQC landed on unexpected height")
	}
	return qc
}

func TestPushCommitQC_RotatesEpochAtBoundary(t *testing.T) {
	rng := utils.TestRng()
	registry, keys := epoch.GenRegistry(rng, 4)
	s := newConsensusState(t, registry, keys[0])
	require.Equal(t, types.EpochIndex(0), s.innerRecv.Load().spec.Epoch.EpochIndex())

	ep0 := registry.MustEpoch(0)
	qc := commitQCAtRoad(ep0, keys, registry.LastRoad(0))
	require.Equal(t, registry.LastRoad(0), qc.Height())
	// Avail resolves the next-view epoch; pushSpec advances to it verbatim.
	ep1, err := registry.Epoch(1)
	require.NoError(t, err)
	require.NoError(t, s.pushSpec(t.Context(), types.ConsensusSpec{CommitQC: utils.Some(qc), Epoch: ep1}))
	got := s.innerRecv.Load()
	require.Equal(t, types.EpochIndex(1), got.spec.Epoch.EpochIndex())
	require.Equal(t, ep1.RoadRange().First, got.View().Height)
}

func TestTimeoutPhase(t *testing.T) {
	rng := utils.TestRng()
	registry, keys := epoch.GenRegistry(rng, 3)
	ep := registry.MustEpoch(0)
	view := types.View{Height: ep.RoadRange().First, Number: 0}
	proposal := types.GenProposalForEpoch(rng, ep, view)
	pqc := makePrepareQC(keys, proposal)

	empty := inner{spec: types.ConsensusSpec{Epoch: ep}}
	require.Equal(t, metrics.PhaseNoProposal, empty.timeoutPhase())

	withVote := empty
	withVote.PrepareVote = utils.Some(keys[0].Sign(types.NewPrepareVote(proposal)))
	require.Equal(t, metrics.PhaseNoPrepareQC, withVote.timeoutPhase())

	withQC := empty
	withQC.PrepareQC = utils.Some(pqc)
	require.Equal(t, metrics.PhaseNoCommit, withQC.timeoutPhase())

	inherited := empty
	inherited.TimeoutQC = utils.Some(makeTimeoutQC(keys, view, utils.Some(pqc)))
	require.Equal(t, metrics.PhaseNoProposal, inherited.timeoutPhase())
}
