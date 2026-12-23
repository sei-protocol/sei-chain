package lakeops

import (
	"context"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strconv"
	"testing"
	"time"

	"github.com/sei-protocol/sei-chain/sei-db/common/threading"

	"github.com/stretchr/testify/require"
	"gocloud.dev/blob"

	dbutils "github.com/sei-protocol/sei-chain/sei-db/common/utils"
	"github.com/sei-protocol/sei-chain/sei-db/datalake"
	"github.com/sei-protocol/sei-chain/sei-db/datalake/blocklake"
	datalaketypes "github.com/sei-protocol/sei-chain/sei-db/datalake/types"
	"github.com/sei-protocol/sei-chain/sei-db/db_engine/cdkdatalake"
	"github.com/sei-protocol/sei-chain/sei-tendermint/autobahn/blockstore"
	"github.com/sei-protocol/sei-chain/sei-tendermint/autobahn/types"
	"github.com/sei-protocol/sei-chain/sei-tendermint/libs/utils"
)

// recordingProgress records every progress report it receives.
type recordingProgress struct {
	// Each report, as done and total.
	reports [][2]uint64
}

// ReportProgress records the report.
func (p *recordingProgress) ReportProgress(done uint64, total uint64) {
	p.reports = append(p.reports, [2]uint64{done, total})
}

// newTestBucket returns the configuration of a new, empty bucket in a directory of its own.
func newTestBucket(t *testing.T) cdkdatalake.DataLakeConfig {
	return cdkdatalake.DefaultTestDataLakeConfig(t.TempDir())
}

// testValue returns the value tests write at key.
func testValue(key uint64) []byte {
	return []byte(fmt.Sprintf("value-%d", key))
}

// keysFrom returns the keys from first to last, inclusive.
func keysFrom(first uint64, last uint64) []uint64 {
	var keys []uint64
	for key := first; key <= last; key++ {
		keys = append(keys, key)
	}
	return keys
}

// someKeys returns the keys from first to last as a present option.
func someKeys(first uint64, last uint64) utils.Option[KeyRun] {
	return utils.Some(KeyRun{First: first, Last: last})
}

// writeStore writes testValue(key) at each of keys to the store named storeName, then closes it.
func writeStore(
	t *testing.T,
	config cdkdatalake.DataLakeConfig,
	storeName string,
	allowGaps bool,
	keys ...uint64,
) {
	ctx := context.Background()
	lake, err := cdkdatalake.NewCDKDataLake(ctx, storeName, allowGaps, config, utils.None[threading.Pool]())
	require.NoError(t, err)
	for _, key := range keys {
		require.NoError(t, lake.Put(ctx, key, testValue(key)))
	}
	require.NoError(t, lake.Close())
}

// openTestBucket opens the bucket config names, closed when the test ends.
func openTestBucket(t *testing.T, config cdkdatalake.DataLakeConfig) *blob.Bucket {
	bucket, err := blob.OpenBucket(context.Background(), config.BucketURL)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, bucket.Close()) })
	return bucket
}

// objectPath returns the path in the bucket of the object holding key in the store named storeName.
func objectPath(storeName string, key uint64) string {
	return storeName + "/" + cdkdatalake.ObjectName(key)
}

// deleteObject deletes the object holding key in the store named storeName, bypassing the store.
func deleteObject(t *testing.T, config cdkdatalake.DataLakeConfig, storeName string, key uint64) {
	bucket := openTestBucket(t, config)
	require.NoError(t, bucket.Delete(context.Background(), objectPath(storeName, key)))
}

// writeObject writes value as the object holding key in the store named storeName, bypassing the store.
func writeObject(t *testing.T, config cdkdatalake.DataLakeConfig, storeName string, key uint64, value []byte) {
	bucket := openTestBucket(t, config)
	require.NoError(t, bucket.WriteAll(context.Background(), objectPath(storeName, key), value, nil))
}

// requireObjectsExist checks whether the object holding each of keys in the store named storeName exists.
func requireObjectsExist(
	t *testing.T,
	config cdkdatalake.DataLakeConfig,
	storeName string,
	expected bool,
	keys ...uint64,
) {
	bucket := openTestBucket(t, config)
	for _, key := range keys {
		exists, err := bucket.Exists(context.Background(), objectPath(storeName, key))
		require.NoError(t, err)
		require.Equal(t, expected, exists, "%s key %d", storeName, key)
	}
}

// requireStoreKeys checks the keys the metadata of the store named storeName records.
func requireStoreKeys(
	t *testing.T,
	config cdkdatalake.DataLakeConfig,
	storeName string,
	expected utils.Option[KeyRun],
) {
	storeRange, err := ReadStoreRange(context.Background(), config, storeName)
	require.NoError(t, err)
	require.True(t, storeRange.Found, storeName)
	require.Equal(t, expected, storeRange.Keys, storeName)
}

// storeValues returns every key of the store named storeName with its value.
func storeValues(t *testing.T, config cdkdatalake.DataLakeConfig, storeName string) map[uint64][]byte {
	ctx := context.Background()
	lake, found, err := cdkdatalake.OpenReadOnlyDataLake(ctx, storeName, config, utils.None[threading.Pool]())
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

// testValues returns testValue(key) for each of keys.
func testValues(keys ...uint64) map[uint64][]byte {
	values := map[uint64][]byte{}
	for _, key := range keys {
		values[key] = testValue(key)
	}
	return values
}

// directoryContents returns the content of every file under dir, keyed by path relative to dir.
func directoryContents(t *testing.T, dir string) map[string][]byte {
	contents := map[string][]byte{}
	err := filepath.WalkDir(dir, func(path string, entry fs.DirEntry, err error) error {
		if err != nil || entry.IsDir() {
			return err
		}
		data, err := os.ReadFile(path) //nolint:gosec // path is under the test's own temp dir.
		if err != nil {
			return err
		}
		relative, err := filepath.Rel(dir, path)
		if err != nil {
			return err
		}
		contents[relative] = data
		return nil
	})
	require.NoError(t, err)
	return contents
}

// writeKeyFiles writes testValue(key) to dir/storeName/<key> for each of keys, as DownloadStoreObjects names files.
func writeKeyFiles(t *testing.T, dir string, storeName string, keys ...uint64) {
	require.NoError(t, os.MkdirAll(filepath.Join(dir, storeName), 0o750))
	for _, key := range keys {
		path := filepath.Join(dir, storeName, strconv.FormatUint(key, 10))
		require.NoError(t, os.WriteFile(path, testValue(key), 0o600))
	}
}

// writeRoads writes the block, AppProposal and AppQC of each road in [from, to) to store, then flushes it.
func writeRoads(t *testing.T, rng utils.Rng, store *blockstore.Store, from types.RoadHeight, to types.RoadHeight) {
	for road := from; road < to; road++ {
		laneBlock := types.GenLaneBlock(rng)
		qc := types.GenFullCommitQCAt(rng, road, 1)
		qc = types.NewFullCommitQC(qc.QC(), []*types.LaneBlockHeader{laneBlock.Header()})
		require.NoError(t, store.WriteBlock(t.Context(), types.NewRoadBlock(qc, []*types.LaneBlock{laneBlock})))
		appProposal := types.GenAppProposalAt(rng, road)
		require.NoError(t, store.WriteAppProposal(appProposal))
		require.NoError(t, store.WriteAppQC(t.Context(), types.GenAppQCFor(rng, appProposal)))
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
	uploadRecords(t, config, store)
	return store
}

// uploadRecords uploads the blocks and AppQCs of store to the bucket config names, as a node does.
func uploadRecords(t *testing.T, config cdkdatalake.DataLakeConfig, store *blockstore.Store) {
	lake, err := blocklake.NewBlockDataLake(t.Context(), config, config, utils.None[threading.Pool]())
	require.NoError(t, err)
	require.NoError(t, datalake.WriteMissingBlockRecords(t.Context(), lake, store))
	require.NoError(t, lake.Close())
}

// openBlockStore opens the block store in dir. The caller closes it.
func openBlockStore(t *testing.T, dir string) *blockstore.Store {
	config, err := blockstore.DefaultConfig(dir)
	require.NoError(t, err)
	store, err := blockstore.New(config)
	require.NoError(t, err)
	return store
}

// writeLocalRoads writes the blocks and AppQCs of roads [from, to) to the block DB under stateDir.
func writeLocalRoads(t *testing.T, rng utils.Rng, stateDir string, from types.RoadHeight, to types.RoadHeight) {
	store := openBlockStore(t, dbutils.GetAutobahnBlockDBPath(stateDir))
	writeRoads(t, rng, store, from, to)
	require.NoError(t, store.Close())
}

// putAfter waits delay, then puts key into lake and flushes it, and sends the outcome to done.
func putAfter(lake datalaketypes.DataLake, key uint64, delay time.Duration, done chan<- error) {
	time.Sleep(delay)
	ctx := context.Background()
	if err := lake.Put(ctx, key, testValue(key)); err != nil {
		done <- err
		return
	}
	done <- lake.Flush(ctx)
}
