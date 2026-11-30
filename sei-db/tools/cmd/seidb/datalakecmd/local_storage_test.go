package datalakecmd

import (
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/sei-protocol/sei-chain/sei-db/common/utils"
	"github.com/sei-protocol/sei-chain/sei-tendermint/autobahn/blockstore"
	"github.com/sei-protocol/sei-chain/sei-tendermint/autobahn/types"
	tmutils "github.com/sei-protocol/sei-chain/sei-tendermint/libs/utils"
)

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

// requireStatus checks the cursors of the block DB under stateDir, and returns it open. It is closed when the test
// ends.
func requireStatus(
	t *testing.T,
	stateDir string,
	nextBlock types.RoadHeight,
	nextAppQC types.RoadHeight,
) *blockstore.Store {
	store := openBlockStore(t, utils.GetAutobahnBlockDBPath(stateDir))
	t.Cleanup(func() { require.NoError(t, store.Close()) })
	status, ok := store.Status().Get()
	require.True(t, ok)
	require.Equal(t, nextBlock, status.NextBlock)
	require.Equal(t, nextAppQC, status.NextAppQC)
	require.Equal(t, nextAppQC, status.NextAppProposal)
	return store
}

func TestBootstrapLocalStorageInstallsEveryDataType(t *testing.T) {
	config := newTestBucket(t)
	source := populateLake(t, config, 1, 21)
	stateDir := t.TempDir()

	_, _, err := runDataLakeCmd(t, testEnvironment(false), "bootstrap-local-storage", config.BucketURL, stateDir)
	require.NoError(t, err)
	target := requireStatus(t, stateDir, 21, 21)
	requireSameRecords(t, source, target, 1, 20, 20)
}

func TestBootstrapLocalStorageResumes(t *testing.T) {
	config := newTestBucket(t)
	source := populateLake(t, config, 1, 21)
	stateDir := t.TempDir()
	env := testEnvironment(false)

	_, _, err := runDataLakeCmd(t, env, "bootstrap-local-storage", config.BucketURL, stateDir, "--to", "10")
	require.NoError(t, err)
	_, _, err = runDataLakeCmd(t, env, "bootstrap-local-storage", config.BucketURL, stateDir)
	require.ErrorContains(t, err, "resume")
	_, _, err = runDataLakeCmd(t, env,
		"bootstrap-local-storage", config.BucketURL, stateDir, "--resume", "--from", "15")
	require.Error(t, err)
	_, _, err = runDataLakeCmd(t, env, "bootstrap-local-storage", config.BucketURL, stateDir, "--resume")
	require.NoError(t, err)
	target := requireStatus(t, stateDir, 21, 21)
	requireSameRecords(t, source, target, 1, 20, 20)
}

func TestBootstrapLocalStorageRefusesToResumeADifferentChain(t *testing.T) {
	config := newTestBucket(t)
	populateLake(t, config, 1, 21)
	stateDir := t.TempDir()
	writeLocalRoads(t, tmutils.TestRngFromSeed(1), stateDir, 1, 6)

	_, _, err := runDataLakeCmd(t, testEnvironment(false),
		"bootstrap-local-storage", config.BucketURL, stateDir, "--resume")
	require.ErrorContains(t, err, "different chain")
	requireStatus(t, stateDir, 6, 6)
}

func TestBootstrapLocalStorageCanSkipAppQCs(t *testing.T) {
	config := newTestBucket(t)
	source := populateLake(t, config, 1, 11)
	stateDir := t.TempDir()
	env := testEnvironment(false)

	_, _, err := runDataLakeCmd(t, env, "bootstrap-local-storage", config.BucketURL, stateDir, "--skip-blocks")
	require.Error(t, err)
	_, _, err = runDataLakeCmd(t, env, "bootstrap-local-storage", config.BucketURL, stateDir, "--skip-app-qcs")
	require.NoError(t, err)
	target := requireStatus(t, stateDir, 11, 1)
	requireSameRecords(t, source, target, 1, 10, 0)
}

func TestBootstrapLocalStorageRefusesAppQCsStartingAboveTheFirstBlock(t *testing.T) {
	config := newTestBucket(t)
	source := populateLake(t, config, 1, 11)
	env := testEnvironment(true)
	_, _, err := runDataLakeCmd(t, env, "prune-below-raw", config.BucketURL, "app_qcs", "4")
	require.NoError(t, err)

	_, _, err = runDataLakeCmd(t, env, "bootstrap-local-storage", config.BucketURL, t.TempDir(), "--from", "1")
	require.Error(t, err)

	stateDir := t.TempDir()
	_, _, err = runDataLakeCmd(t, env, "bootstrap-local-storage", config.BucketURL, stateDir)
	require.NoError(t, err)
	target := requireStatus(t, stateDir, 11, 11)
	requireSameRecords(t, source, target, 4, 10, 10)
}

// writeLocalRoads writes the blocks and AppQCs of roads [from, to) to the block DB under stateDir.
func writeLocalRoads(t *testing.T, rng tmutils.Rng, stateDir string, from types.RoadHeight, to types.RoadHeight) {
	store := openBlockStore(t, utils.GetAutobahnBlockDBPath(stateDir))
	writeRoads(t, rng, store, from, to)
	require.NoError(t, store.Close())
}

func TestUploadFromLocalStorageUploadsWhatTheLakeLacks(t *testing.T) {
	config := newTestBucket(t)
	stateDir := t.TempDir()
	rng := tmutils.TestRng()
	env := testEnvironment(true)
	writeLocalRoads(t, rng, stateDir, 1, 11)

	_, _, err := runDataLakeCmd(t, env, "upload-from-local-storage", config.BucketURL, stateDir)
	require.NoError(t, err)
	requireStoreBounds(t, config, "blocks", 1, 10)
	requireStoreBounds(t, config, "app_qcs", 1, 10)

	writeLocalRoads(t, rng, stateDir, 11, 16)
	stdout, _, err := runDataLakeCmd(t, env, "upload-from-local-storage", config.BucketURL, stateDir)
	require.NoError(t, err)
	require.Contains(t, stdout, "11..15")
	requireStoreBounds(t, config, "blocks", 1, 15)
	requireStoreBounds(t, config, "app_qcs", 1, 15)
	store := requireStatus(t, stateDir, 16, 16)
	uploaded := storeValues(t, config, "blocks")
	for road := types.RoadHeight(1); road <= 15; road++ {
		expected, err := store.ReadBlockRecord(road)
		require.NoError(t, err)
		require.Equal(t, expected.OrPanic("block"), uploaded[uint64(road)], "block %d", road)
	}
}

func TestUploadFromLocalStorageRefusesAHole(t *testing.T) {
	config := newTestBucket(t)
	populateLake(t, config, 1, 6)
	stateDir := t.TempDir()
	writeLocalRoads(t, tmutils.TestRng(), stateDir, 10, 21)

	_, _, err := runDataLakeCmd(t, testEnvironment(true), "upload-from-local-storage", config.BucketURL, stateDir)
	require.Error(t, err)
	requireStoreBounds(t, config, "blocks", 1, 5)
}
