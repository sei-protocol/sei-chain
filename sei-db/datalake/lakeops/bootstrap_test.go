package lakeops

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"

	dbutils "github.com/sei-protocol/sei-chain/sei-db/common/utils"
	"github.com/sei-protocol/sei-chain/sei-db/datalake/blocklake"
	"github.com/sei-protocol/sei-chain/sei-db/db_engine/cdkdatalake"
	"github.com/sei-protocol/sei-chain/sei-tendermint/autobahn/blockstore"
	"github.com/sei-protocol/sei-chain/sei-tendermint/autobahn/types"
	"github.com/sei-protocol/sei-chain/sei-tendermint/libs/utils"
)

// bootstrapRequest is the arguments of one BootstrapLocalStorage call in a test.
type bootstrapRequest struct {
	from       utils.Option[uint64]
	to         utils.Option[uint64]
	skipBlocks bool
	skipAppQCs bool
	resume     bool
}

// bootstrap calls BootstrapLocalStorage with request.
func bootstrap(
	config cdkdatalake.DataLakeConfig,
	stateDir string,
	request bootstrapRequest,
) (utils.Option[KeyRun], utils.Option[KeyRun], error) {
	return BootstrapLocalStorage(context.Background(), config, stateDir, request.from, request.to,
		request.skipBlocks, request.skipAppQCs, request.resume, NoProgress{})
}

// requireBootstrap calls BootstrapLocalStorage with request, and checks it succeeds writing blocks and AppQCs.
func requireBootstrap(
	t *testing.T,
	config cdkdatalake.DataLakeConfig,
	stateDir string,
	request bootstrapRequest,
	blocks utils.Option[KeyRun],
	appQCs utils.Option[KeyRun],
) {
	blocksWritten, appQCsWritten, err := bootstrap(config, stateDir, request)
	require.NoError(t, err)
	require.Equal(t, blocks, blocksWritten, "blocks written")
	require.Equal(t, appQCs, appQCsWritten, "AppQCs written")
}

// requireBlockDBStatus checks the cursors of the block DB under stateDir.
func requireBlockDBStatus(
	t *testing.T,
	stateDir string,
	nextBlock types.RoadHeight,
	nextAppQC types.RoadHeight,
) {
	store := openBlockStore(t, dbutils.GetAutobahnBlockDBPath(stateDir))
	defer func() { require.NoError(t, store.Close()) }()
	status, ok := store.Status().Get()
	require.True(t, ok)
	require.Equal(t, nextBlock, status.NextBlock)
	require.Equal(t, nextAppQC, status.NextAppQC)
	require.Equal(t, nextAppQC, status.NextAppProposal)
}

// openBlockDB opens the block DB under stateDir, closed when the test ends.
func openBlockDB(t *testing.T, stateDir string) *blockstore.Store {
	store := openBlockStore(t, dbutils.GetAutobahnBlockDBPath(stateDir))
	t.Cleanup(func() { require.NoError(t, store.Close()) })
	return store
}

// requireEmptyBlockDB checks that the block DB under stateDir holds nothing.
func requireEmptyBlockDB(t *testing.T, stateDir string) {
	store := openBlockStore(t, dbutils.GetAutobahnBlockDBPath(stateDir))
	defer func() { require.NoError(t, store.Close()) }()
	_, ok := store.Status().Get()
	require.False(t, ok)
}

// requireSameRecords checks that target holds the same bytes as source for the block of each road in [from, blocksTo]
// and the AppQC of each road in [from, appQCsTo].
func requireSameRecords(
	t *testing.T,
	source *blockstore.Store,
	target *blockstore.Store,
	from types.RoadHeight,
	blocksTo types.RoadHeight,
	appQCsTo types.RoadHeight,
) {
	for road := from; road <= blocksTo; road++ {
		expected, err := source.ReadBlockRecord(road)
		require.NoError(t, err)
		got, err := target.ReadBlockRecord(road)
		require.NoError(t, err)
		require.Equal(t, expected.OrPanic("source block"), got.OrPanic("target block"), "block %d", road)
	}
	for road := from; road <= appQCsTo; road++ {
		expected, err := source.ReadAppQCRecord(road)
		require.NoError(t, err)
		got, err := target.ReadAppQCRecord(road)
		require.NoError(t, err)
		require.Equal(t, expected.OrPanic("source AppQC"), got.OrPanic("target AppQC"), "AppQC %d", road)
	}
}

func TestBootstrapLocalStorageInstallsEveryDataType(t *testing.T) {
	config := newTestBucket(t)
	source := populateLake(t, config, 1, 21)
	stateDir := t.TempDir()

	requireBootstrap(t, config, stateDir, bootstrapRequest{}, someKeys(1, 20), someKeys(1, 20))
	requireBlockDBStatus(t, stateDir, 21, 21)
	target := openBlockDB(t, stateDir)
	requireSameRecords(t, source, target, 1, 20, 20)
}

func TestBootstrapLocalStorageInstallsARange(t *testing.T) {
	config := newTestBucket(t)
	source := populateLake(t, config, 1, 21)
	stateDir := t.TempDir()

	request := bootstrapRequest{from: utils.Some[uint64](5), to: utils.Some[uint64](12)}
	requireBootstrap(t, config, stateDir, request, someKeys(5, 12), someKeys(5, 12))
	requireBlockDBStatus(t, stateDir, 13, 13)
	target := openBlockDB(t, stateDir)
	requireSameRecords(t, source, target, 5, 12, 12)
}

func TestBootstrapLocalStorageRefusesARangeOutsideTheDataLake(t *testing.T) {
	config := newTestBucket(t)
	populateLake(t, config, 3, 11)
	for _, request := range []bootstrapRequest{
		{from: utils.Some[uint64](1)},
		{to: utils.Some[uint64](20)},
		{from: utils.Some[uint64](8), to: utils.Some[uint64](5)},
	} {
		stateDir := t.TempDir()
		_, _, err := bootstrap(config, stateDir, request)
		require.Error(t, err)
		requireEmptyBlockDB(t, stateDir)
	}
}

func TestBootstrapLocalStorageRefusesANonEmptyBlockDBWithoutResume(t *testing.T) {
	config := newTestBucket(t)
	populateLake(t, config, 1, 21)
	stateDir := t.TempDir()
	firstTen := bootstrapRequest{to: utils.Some[uint64](10)}
	requireBootstrap(t, config, stateDir, firstTen, someKeys(1, 10), someKeys(1, 10))

	_, _, err := bootstrap(config, stateDir, bootstrapRequest{})
	require.ErrorContains(t, err, "resume")
	requireBlockDBStatus(t, stateDir, 11, 11)
}

func TestBootstrapLocalStorageResumes(t *testing.T) {
	config := newTestBucket(t)
	source := populateLake(t, config, 1, 21)
	stateDir := t.TempDir()
	firstTen := bootstrapRequest{to: utils.Some[uint64](10)}
	requireBootstrap(t, config, stateDir, firstTen, someKeys(1, 10), someKeys(1, 10))

	requireBootstrap(t, config, stateDir, bootstrapRequest{resume: true}, someKeys(11, 20), someKeys(11, 20))
	requireBlockDBStatus(t, stateDir, 21, 21)
	target := openBlockDB(t, stateDir)
	requireSameRecords(t, source, target, 1, 20, 20)
}

func TestBootstrapLocalStorageRefusesAFirstBlockWhenResuming(t *testing.T) {
	config := newTestBucket(t)
	populateLake(t, config, 1, 21)
	stateDir := t.TempDir()
	firstTen := bootstrapRequest{to: utils.Some[uint64](10)}
	requireBootstrap(t, config, stateDir, firstTen, someKeys(1, 10), someKeys(1, 10))

	_, _, err := bootstrap(config, stateDir, bootstrapRequest{from: utils.Some[uint64](11), resume: true})
	require.Error(t, err)
	requireBlockDBStatus(t, stateDir, 11, 11)
}

func TestBootstrapLocalStorageRefusesToResumeADifferentChain(t *testing.T) {
	config := newTestBucket(t)
	populateLake(t, config, 1, 21)
	stateDir := t.TempDir()
	writeLocalRoads(t, utils.TestRngFromSeed(1), stateDir, 1, 6)

	_, _, err := bootstrap(config, stateDir, bootstrapRequest{resume: true})
	require.ErrorContains(t, err, "different chain")
	requireBlockDBStatus(t, stateDir, 6, 6)
}

func TestBootstrapLocalStorageResumeFillsAppQCsThatLagTheBlocks(t *testing.T) {
	config := newTestBucket(t)
	source := populateLake(t, config, 1, 21)
	stateDir := t.TempDir()
	request := bootstrapRequest{to: utils.Some[uint64](10), skipAppQCs: true}
	requireBootstrap(t, config, stateDir, request, someKeys(1, 10), utils.None[KeyRun]())
	requireBlockDBStatus(t, stateDir, 11, 1)

	requireBootstrap(t, config, stateDir, bootstrapRequest{resume: true}, someKeys(11, 20), someKeys(1, 20))
	requireBlockDBStatus(t, stateDir, 21, 21)
	target := openBlockDB(t, stateDir)
	requireSameRecords(t, source, target, 1, 20, 20)
}

func TestBootstrapLocalStorageSkipsAppQCs(t *testing.T) {
	config := newTestBucket(t)
	source := populateLake(t, config, 1, 11)
	stateDir := t.TempDir()

	requireBootstrap(t, config, stateDir, bootstrapRequest{skipAppQCs: true}, someKeys(1, 10), utils.None[KeyRun]())
	requireBlockDBStatus(t, stateDir, 11, 1)
	target := openBlockDB(t, stateDir)
	requireSameRecords(t, source, target, 1, 10, 0)
}

func TestBootstrapLocalStorageRefusesToSkipBlocksAlone(t *testing.T) {
	config := newTestBucket(t)
	populateLake(t, config, 1, 11)

	_, _, err := bootstrap(config, t.TempDir(), bootstrapRequest{skipBlocks: true})
	require.Error(t, err)
	_, _, err = bootstrap(config, t.TempDir(), bootstrapRequest{skipBlocks: true, skipAppQCs: true})
	require.Error(t, err)
}

func TestBootstrapLocalStorageRefusesAppQCsStartingAboveTheFirstBlock(t *testing.T) {
	ctx := context.Background()
	config := newTestBucket(t)
	source := populateLake(t, config, 1, 11)
	plan, err := PlanStorePrune(ctx, config, blocklake.AppQCsStoreName, 4)
	require.NoError(t, err)
	require.NoError(t, PruneStore(ctx, config, plan, NoProgress{}))

	_, _, err = bootstrap(config, t.TempDir(), bootstrapRequest{from: utils.Some[uint64](1)})
	require.Error(t, err)

	stateDir := t.TempDir()
	requireBootstrap(t, config, stateDir, bootstrapRequest{}, someKeys(4, 10), someKeys(4, 10))
	requireBlockDBStatus(t, stateDir, 11, 11)
	target := openBlockDB(t, stateDir)
	requireSameRecords(t, source, target, 4, 10, 10)
}

func TestBootstrapLocalStorageFailsOnACorruptBlock(t *testing.T) {
	config := newTestBucket(t)
	populateLake(t, config, 1, 11)
	writeObject(t, config, blocklake.BlocksStoreName, 5, []byte("not a block"))

	_, _, err := bootstrap(config, t.TempDir(), bootstrapRequest{})
	require.ErrorContains(t, err, "block 5")
}

func TestBootstrapLocalStorageWithNothingToWrite(t *testing.T) {
	config := newTestBucket(t)
	populateLake(t, config, 1, 11)
	stateDir := t.TempDir()
	requireBootstrap(t, config, stateDir, bootstrapRequest{}, someKeys(1, 10), someKeys(1, 10))

	none := utils.None[KeyRun]()
	requireBootstrap(t, config, stateDir, bootstrapRequest{resume: true}, none, none)
	requireBlockDBStatus(t, stateDir, 11, 11)
}

func TestBootstrapLocalStorageWithoutTheDataLakeStores(t *testing.T) {
	_, _, err := bootstrap(newTestBucket(t), t.TempDir(), bootstrapRequest{})
	require.Error(t, err)
}

// seedLocalBlockDB creates a block DB under stateDir seeded with commitQC and appQC.
func seedLocalBlockDB(t *testing.T, stateDir string, commitQC *types.CommitQC, appQC *types.AppQC) {
	t.Helper()
	cfg, err := blockstore.DefaultConfig(dbutils.GetAutobahnBlockDBPath(stateDir))
	require.NoError(t, err)
	cfg.Seed = utils.Some(blockstore.Seed{CommitQC: commitQC, AppQC: appQC})
	store, err := blockstore.New(cfg)
	require.NoError(t, err)
	require.NoError(t, store.Close())
}

func TestBootstrapLocalStorageResumesASeededBlockDB(t *testing.T) {
	config := newTestBucket(t)
	source := populateLake(t, config, 1, 21)
	stateDir := t.TempDir()

	seedQC, err := source.ReadCommitQC(5)
	require.NoError(t, err)
	seedAppQC, err := source.ReadAppQC(5)
	require.NoError(t, err)
	seedLocalBlockDB(t, stateDir, seedQC.OrPanic("seed CommitQC"), seedAppQC.OrPanic("seed AppQC"))

	_, _, err = bootstrap(config, stateDir, bootstrapRequest{})
	require.ErrorContains(t, err, "seed at 5")
	require.ErrorContains(t, err, "resume")

	requireBootstrap(t, config, stateDir, bootstrapRequest{resume: true}, someKeys(6, 20), someKeys(6, 20))
	requireBlockDBStatus(t, stateDir, 21, 21)
	target := openBlockDB(t, stateDir)
	require.Equal(t, types.RoadHeight(5), target.First())
	require.Equal(t, types.RoadHeight(6), target.FirstBlock())
	requireSameRecords(t, source, target, 6, 20, 20)
	gotSeedAppQC, err := target.ReadAppQCRecord(5)
	require.NoError(t, err)
	wantSeedAppQC, err := source.ReadAppQCRecord(5)
	require.NoError(t, err)
	require.Equal(t, wantSeedAppQC.OrPanic("source AppQC 5"), gotSeedAppQC.OrPanic("target AppQC 5"))
}

func TestBootstrapLocalStorageRefusesToResumeASeededBlockDBOfADifferentChain(t *testing.T) {
	config := newTestBucket(t)
	source := populateLake(t, config, 1, 21)
	rng := utils.TestRngFromSeed(99)

	t.Run("seed CommitQC mismatch", func(t *testing.T) {
		stateDir := t.TempDir()
		otherQC := types.GenFullCommitQCAt(rng, 5, 1).QC()
		otherAppQC := types.GenAppQCFor(rng, types.GenAppProposalAt(rng, 5))
		seedLocalBlockDB(t, stateDir, otherQC, otherAppQC)

		_, _, err := bootstrap(config, stateDir, bootstrapRequest{resume: true})
		require.ErrorContains(t, err, "different chain")
		requireBlockDBStatus(t, stateDir, 6, 6)
	})

	t.Run("seed AppQC mismatch", func(t *testing.T) {
		stateDir := t.TempDir()
		seedQC, err := source.ReadCommitQC(5)
		require.NoError(t, err)
		otherAppQC := types.GenAppQCFor(rng, types.GenAppProposalAt(rng, 5))
		seedLocalBlockDB(t, stateDir, seedQC.OrPanic("seed CommitQC"), otherAppQC)

		_, _, err = bootstrap(config, stateDir, bootstrapRequest{resume: true})
		require.ErrorContains(t, err, "different chain")
		requireBlockDBStatus(t, stateDir, 6, 6)
	})
}
