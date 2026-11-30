package datalakecmd

import (
	"bytes"
	"context"
	"testing"

	"github.com/spf13/cobra"
	"github.com/stretchr/testify/require"
	"gocloud.dev/blob"

	"github.com/sei-protocol/sei-chain/sei-db/datalake"
	"github.com/sei-protocol/sei-chain/sei-db/db_engine/cdkdatalake"
	"github.com/sei-protocol/sei-chain/sei-tendermint/autobahn/blockstore"
	"github.com/sei-protocol/sei-chain/sei-tendermint/autobahn/types"
	"github.com/sei-protocol/sei-chain/sei-tendermint/libs/utils"
)

// fixedConfirmation answers every confirmation the same way.
type fixedConfirmation struct {
	approved bool
}

// Confirm returns the fixed answer.
func (c fixedConfirmation) Confirm(*cobra.Command) (bool, error) {
	return c.approved, nil
}

// testEnvironment returns an environment whose confirmations answer approved, and whose live-writer check does not
// wait.
func testEnvironment(approved bool) environment {
	return environment{confirmation: fixedConfirmation{approved: approved}}
}

// runDataLakeCmd runs seidb datalake with args in env, returning what it wrote to stdout and stderr.
func runDataLakeCmd(t *testing.T, env environment, args ...string) (stdout string, stderr string, err error) {
	cmd := newDataLakeCmd(env)
	var out bytes.Buffer
	var errOut bytes.Buffer
	cmd.SetOut(&out)
	cmd.SetErr(&errOut)
	cmd.SetArgs(args)
	err = cmd.ExecuteContext(t.Context())
	return out.String(), errOut.String(), err
}

// newTestBucket returns the configuration of a new, empty bucket in a directory of its own.
func newTestBucket(t *testing.T) cdkdatalake.DataLakeConfig {
	return cdkdatalake.DefaultTestDataLakeConfig(t.TempDir())
}

// openBlockStore opens the block store in dir. The caller closes it.
func openBlockStore(t *testing.T, dir string) *blockstore.Store {
	config, err := blockstore.DefaultConfig(dir)
	require.NoError(t, err)
	store, err := blockstore.New(config)
	require.NoError(t, err)
	return store
}

// writeRoads writes the block, AppProposal and AppQC of each road in [from, to) to store, then flushes it.
func writeRoads(t *testing.T, rng utils.Rng, store *blockstore.Store, from types.RoadHeight, to types.RoadHeight) {
	for road := from; road < to; road++ {
		laneBlock := types.GenLaneBlock(rng)
		qc := types.GenFullCommitQCAt(rng, road, 1)
		qc = types.NewFullCommitQC(qc.QC(), []*types.LaneBlockHeader{laneBlock.Header()})
		require.NoError(t, store.WriteBlock(types.NewRoadBlock(qc, []*types.LaneBlock{laneBlock})))
		appProposal := types.GenAppProposalAt(rng, road)
		require.NoError(t, store.WriteAppProposal(appProposal))
		require.NoError(t, store.WriteAppQC(types.GenAppQCFor(rng, appProposal)))
	}
	require.NoError(t, store.Flush())
}

// populateLake writes the blocks and AppQCs of roads [from, to) to a new block store and uploads them to the bucket
// config names, as a node does. It returns the block store, which is closed when the test ends.
func populateLake(
	t *testing.T,
	config cdkdatalake.DataLakeConfig,
	from types.RoadHeight,
	to types.RoadHeight,
) *blockstore.Store {
	store := blockstore.NewTestStore(t)
	writeRoads(t, utils.TestRng(), store, from, to)
	lake, err := datalake.NewGigaDataLake(t.Context(), &config, store)
	require.NoError(t, err)
	require.NoError(t, lake.Close())
	return store
}

// openTestBucket opens the bucket config names, closed when the test ends.
func openTestBucket(t *testing.T, config cdkdatalake.DataLakeConfig) *blob.Bucket {
	bucket, err := blob.OpenBucket(context.Background(), config.BucketURL)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, bucket.Close()) })
	return bucket
}

// deleteObject deletes the object holding key in the store named storeName, bypassing the store.
func deleteObject(t *testing.T, config cdkdatalake.DataLakeConfig, storeName string, key uint64) {
	bucket := openTestBucket(t, config)
	require.NoError(t, bucket.Delete(context.Background(), storeName+"/"+cdkdatalake.ObjectName(key)))
}

// requireStoreBounds checks the first and highest key of the store named storeName.
func requireStoreBounds(
	t *testing.T,
	config cdkdatalake.DataLakeConfig,
	storeName string,
	first uint64,
	highest uint64,
) {
	lake, found, err := cdkdatalake.OpenReadOnlyDataLake(context.Background(), storeName, config)
	require.NoError(t, err)
	require.True(t, found, storeName)
	defer func() { require.NoError(t, lake.Close()) }()
	key, ok := lake.GetFirstKey()
	require.True(t, ok, storeName)
	require.Equal(t, first, key, storeName)
	key, ok = lake.GetHighestKey()
	require.True(t, ok, storeName)
	require.Equal(t, highest, key, storeName)
}

// storeValues returns every key of the store named storeName with its value.
func storeValues(t *testing.T, config cdkdatalake.DataLakeConfig, storeName string) map[uint64][]byte {
	ctx := context.Background()
	lake, found, err := cdkdatalake.OpenReadOnlyDataLake(ctx, storeName, config)
	require.NoError(t, err)
	require.True(t, found, storeName)
	defer func() { require.NoError(t, lake.Close()) }()
	iterator, err := lake.Iterator(ctx, 0, true, false)
	require.NoError(t, err)
	defer func() { require.NoError(t, iterator.Close()) }()
	values := map[uint64][]byte{}
	for {
		ok, err := iterator.Next(ctx)
		require.NoError(t, err)
		if !ok {
			return values
		}
		value, err := iterator.Value(ctx)
		require.NoError(t, err)
		values[iterator.Key()] = value
	}
}
