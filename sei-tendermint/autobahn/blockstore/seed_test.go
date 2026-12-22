package blockstore

import (
	"testing"

	"github.com/sei-protocol/sei-chain/sei-tendermint/autobahn/types"
	"github.com/sei-protocol/sei-chain/sei-tendermint/libs/utils"
	"github.com/sei-protocol/sei-chain/sei-tendermint/libs/utils/require"
)

// seedOf returns a seed of the road of block.
func seedOf(rng utils.Rng, block *types.RoadBlock) Seed {
	commitQC := block.QC().QC()
	proposal := types.NewAppProposal(types.TestChainID, commitQC.View(), types.GenAppHash(rng))
	return Seed{CommitQC: commitQC, AppQC: types.GenAppQCFor(rng, proposal)}
}

// seededConfig returns the config of the store in dir with seed.
func seededConfig(t *testing.T, dir string, seed Seed) *Config {
	t.Helper()
	cfg := persistenceConfig(t, dir)
	cfg.Seed = utils.Some(seed)
	return cfg
}

// seededRange returns the range of a store that holds only the records of road.
func seededRange(road types.RoadHeight) SuffixRange {
	return SuffixRange{First: road, NextBlock: road + 1, NextAppProposal: road + 1, NextAppQC: road + 1}
}

func TestNewWritesTheSeedToAnEmptyStore(t *testing.T) {
	rng := utils.TestRng()
	seed := seedOf(rng, storageBlocks(rng, 3, 1)[2])
	road := seed.CommitQC.Height()
	dir := t.TempDir()

	store := openPersistedStore(t, seededConfig(t, dir, seed))
	require.Equal(t, seededRange(road), status(t, store))
	require.Equal(t, road, store.First())
	require.Equal(t, road+1, store.FirstBlock())
	latest, err := store.GetLatestBlock()
	require.NoError(t, err)
	require.Equal(t, uint64(road), latest)

	// WaitForHeader returns a header only after a flush made it durable.
	header, err := store.WaitForHeader(t.Context(), road)
	require.NoError(t, err)
	require.Equal(t, seed.CommitQC.Header().Hash(), header.Hash())
	commitQC, err := store.ReadCommitQC(road)
	require.NoError(t, err)
	require.Equal(t, seed.CommitQC.Header().Hash(), commitQC.OrPanic("seeded CommitQC").Header().Hash())
	appQC, err := store.ReadAppQC(road)
	require.NoError(t, err)
	require.Equal(t, seed.AppQC.Proposal().AppHash(), appQC.OrPanic("seeded AppQC").Proposal().AppHash())

	// Full block reads at the seeded road return ErrPruned because no lane blocks are stored.
	_, err = store.ReadBlock(road)
	require.ErrorIs(t, err, types.ErrPruned)
	_, err = store.ReadQC(road)
	require.ErrorIs(t, err, types.ErrPruned)
	_, err = store.ReadLaneBlock(types.LaneBlockPos{Height: road, Offset: 0})
	require.ErrorIs(t, err, types.ErrPruned)
	_, err = store.ReadBlockRecord(road)
	require.ErrorIs(t, err, types.ErrPruned)
	_, err = store.WaitForBlock(t.Context(), road)
	require.ErrorIs(t, err, types.ErrPruned)
	require.NoError(t, store.Close())

	// A later open without the seed finds the same records and floors.
	reopened := openPersistedStore(t, persistenceConfig(t, dir))
	defer func() { _ = reopened.Close() }()
	require.Equal(t, seededRange(road), status(t, reopened))
	require.Equal(t, road, reopened.First())
	require.Equal(t, road+1, reopened.FirstBlock())
	suffix, err := reopened.ReadSuffix()
	require.NoError(t, err)
	require.Equal(t, seed.CommitQC.Header().Hash(), suffix.Seed.OrPanic("seed in suffix").Header().Hash())
	require.Empty(t, suffix.Blocks)
	header, err = reopened.WaitForHeader(t.Context(), road)
	require.NoError(t, err)
	require.Equal(t, seed.CommitQC.Header().Hash(), header.Hash())
}

func TestSeededStoreAdvancesAndPrunesAcrossNextRoad(t *testing.T) {
	rng := utils.TestRng()
	blocks := storageBlocks(rng, 4, 1)
	seed := seedOf(rng, blocks[2])
	road := seed.CommitQC.Height()
	nextBlock := blocks[3]
	nextRoad := nextBlock.QC().Height()
	nextProposal := types.NewAppProposal(types.TestChainID, nextBlock.QC().QC().View(), types.GenAppHash(rng))
	nextAppQC := types.GenAppQCFor(rng, nextProposal)
	dir := t.TempDir()

	store := openPersistedStore(t, seededConfig(t, dir, seed))
	require.NoError(t, store.WriteBlock(t.Context(), nextBlock))
	require.NoError(t, store.WriteAppProposal(nextProposal))
	require.NoError(t, store.Flush())
	require.NoError(t, store.Close())

	// Reopening before AppQC(nextRoad) keeps both the seed at road and the block at nextRoad.
	reopened := openPersistedStore(t, persistenceConfig(t, dir))
	suffix, err := reopened.ReadSuffix()
	require.NoError(t, err)
	require.Equal(t, seed.CommitQC.Header().Hash(), suffix.Seed.OrPanic("seed in suffix").Header().Hash())
	require.Len(t, suffix.Blocks, 1)
	requireStorageBlock(t, nextBlock, suffix.Blocks[0])
	require.Len(t, suffix.AppProposals, 2)
	require.Len(t, suffix.AppQCs, 1)

	// Once AppQC(nextRoad) is written, the suffix starts at nextRoad and has no seed.
	require.NoError(t, reopened.WriteAppQC(t.Context(), nextAppQC))
	require.NoError(t, reopened.Flush())
	require.NoError(t, reopened.Close())

	after := openPersistedStore(t, persistenceConfig(t, dir))
	defer func() { _ = after.Close() }()
	suffix, err = after.ReadSuffix()
	require.NoError(t, err)
	require.False(t, suffix.Seed.IsPresent())
	require.Len(t, suffix.Blocks, 1)
	requireStorageBlock(t, nextBlock, suffix.Blocks[0])
	// Full block and CommitQC reads both work at nextRoad.
	gotNextQC, err := after.ReadCommitQC(nextRoad)
	require.NoError(t, err)
	require.Equal(t, nextBlock.Header().Hash(), gotNextQC.OrPanic("next CommitQC").Header().Hash())
	gotNextHeader, err := after.WaitForHeader(t.Context(), nextRoad)
	require.NoError(t, err)
	require.Equal(t, nextBlock.Header().Hash(), gotNextHeader.Hash())

	// Pruning before nextRoad raises First to nextRoad and marks the seed CommitQC reclaimable.
	require.NoError(t, after.PruneBefore(nextRoad))
	require.Equal(t, nextRoad, after.First())
	require.Equal(t, nextRoad, after.FirstBlock())
	reclaim, err := after.gcFilter((commitQCKey{Height: road}).encode().bytes(), false)
	require.NoError(t, err)
	require.True(t, reclaim)
	_, err = after.ReadCommitQC(road)
	require.ErrorIs(t, err, types.ErrPruned)
}

func TestNewCompletesTheSeedThatAnEarlierOpenWrote(t *testing.T) {
	for _, tc := range []struct {
		name    string
		written int
	}{
		{name: "the CommitQC", written: 1},
		{name: "the CommitQC and the AppProposal", written: 2},
		{name: "all three records", written: 3},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rng := utils.TestRng()
			seed := seedOf(rng, storageBlocks(rng, 3, 1)[2])
			road := seed.CommitQC.Height()
			dir := t.TempDir()

			store := openPersistedStore(t, persistenceConfig(t, dir))
			writes := []func() error{
				func() error { return store.writeSeedCommitQC(seed.CommitQC) },
				func() error { return store.WriteAppProposal(seed.AppQC.Proposal()) },
				func() error { return store.WriteAppQC(t.Context(), seed.AppQC) },
			}
			for _, write := range writes[:tc.written] {
				require.NoError(t, write())
			}
			require.NoError(t, store.Flush())
			require.NoError(t, store.Close())

			seeded := openPersistedStore(t, seededConfig(t, dir, seed))
			defer func() { _ = seeded.Close() }()
			require.Equal(t, seededRange(road), status(t, seeded))
			require.Equal(t, road, seeded.First())
			require.Equal(t, road+1, seeded.FirstBlock())
		})
	}
}

func TestNewRefusesASeedForAStoreWithAnotherRoad(t *testing.T) {
	for _, tc := range []struct {
		name string
		// held are the roads whose blocks the store holds.
		held []types.RoadHeight
	}{
		{name: "an earlier road", held: []types.RoadHeight{1}},
		{name: "the road of the seed and a later road", held: []types.RoadHeight{2, 3}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rng := utils.TestRng()
			blocks := storageBlocks(rng, 4, 1)
			dir := t.TempDir()

			store := openPersistedStore(t, persistenceConfig(t, dir))
			for _, road := range tc.held {
				require.NoError(t, store.WriteBlock(t.Context(), blocks[road]))
			}
			before := status(t, store)
			require.NoError(t, store.Flush())
			require.NoError(t, store.Close())

			_, err := New(seededConfig(t, dir, seedOf(rng, blocks[2])))
			require.ErrorIs(t, err, types.ErrUnexpectedHeight)

			// The refused open wrote nothing.
			reopened := openPersistedStore(t, persistenceConfig(t, dir))
			defer func() { _ = reopened.Close() }()
			require.Equal(t, before, status(t, reopened))
		})
	}
}

func TestConfigRefusesASeedWhoseRecordsAreOfTwoRoads(t *testing.T) {
	rng := utils.TestRng()
	blocks := storageBlocks(rng, 2, 1)
	seed := seedOf(rng, blocks[0])
	seed.CommitQC = blocks[1].QC().QC()

	require.ErrorIs(t, seededConfig(t, t.TempDir(), seed).Validate(), types.ErrUnexpectedHeight)
}
