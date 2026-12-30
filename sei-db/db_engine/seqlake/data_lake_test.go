package seqlake

import (
	"bytes"
	"context"
	"encoding/binary"
	"fmt"
	"io"
	"math"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"gocloud.dev/blob"
	"gocloud.dev/gcerrors"

	datalaketypes "github.com/sei-protocol/sei-chain/sei-db/datalake/types"
	"github.com/sei-protocol/sei-chain/sei-db/db_engine/seqlake/lakecommon"
)

// openTestDataLakeReader opens the store named "store" with config for reading, closed when the test ends.
func openTestDataLakeReader(t *testing.T, config DataLakeConfig) datalaketypes.DataLakeReader {
	lake, found, err := OpenDataLakeReader(context.Background(), "store", config)
	require.NoError(t, err)
	require.True(t, found)
	t.Cleanup(func() { require.NoError(t, lake.Close()) })
	return lake
}

// newTestConfig returns the test configuration of a store in a directory of its own, writing batches of 4 keys.
func newTestConfig(t *testing.T) DataLakeConfig {
	config := DefaultTestDataLakeConfig(t.TempDir())
	config.BatchSize = 4
	return config
}

// openTestDataLake opens the store named "store" with config, closed when the test ends.
func openTestDataLake(t *testing.T, config DataLakeConfig) *dataLakeWriter {
	opened, err := NewDataLakeWriter(context.Background(), "store", config)
	require.NoError(t, err)
	lake := opened.(*dataLakeWriter)
	t.Cleanup(func() { _ = lake.Close() })
	return lake
}

// openTestStoreBucket opens a second handle on the store named "store" in the bucket config names, for reading and
// writing its batch files without going through the store. The handle is closed when the test ends.
func openTestStoreBucket(t *testing.T, config DataLakeConfig) *storeBucket {
	bucket, err := blob.OpenBucket(context.Background(), config.BucketURL)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, bucket.Close()) })
	return newStoreBucket(bucket, "store")
}

// testValue returns the value tests write at key.
func testValue(key uint64) []byte {
	return []byte(fmt.Sprintf("value-%d", key))
}

// putTestKeys writes testValue() at each key from first to last.
func putTestKeys(t *testing.T, lake datalaketypes.DataLakeWriter, first uint64, last uint64) {
	for key := first; key <= last; key++ {
		require.NoError(t, lake.Put(context.Background(), key, testValue(key)))
	}
}

// keyRange returns the keys from first to last, inclusive.
func keyRange(first uint64, last uint64) []uint64 {
	var keys []uint64
	for key := first; key <= last; key++ {
		keys = append(keys, key)
	}
	return keys
}

// listTestFiles returns the names of the store's batch files, bypassing the store.
func listTestFiles(t *testing.T, storeBucket *storeBucket) []string {
	var names []string
	for pageToken := blob.FirstPageToken; len(pageToken) > 0; {
		page, nextPageToken, err := storeBucket.ListPage(context.Background(), "", pageToken)
		require.NoError(t, err)
		names = append(names, page...)
		pageToken = nextPageToken
	}
	return names
}

// testFileNames returns the names of the batch files holding batches.
func testFileNames(batches ...BatchDescriptor) []string {
	names := make([]string, 0, len(batches))
	for _, batch := range batches {
		names = append(names, batch.FileName())
	}
	return names
}

// readTestMetadata reads the store's metadata file, bypassing the store.
func readTestMetadata(t *testing.T, storeBucket *storeBucket) storeMetadata {
	data, found, err := storeBucket.ReadMetadata(context.Background())
	require.NoError(t, err)
	require.True(t, found)
	metadata, err := deserializeStoreMetadata(data)
	require.NoError(t, err)
	return metadata
}

// writeTestBatchFile writes a batch file holding testValue() at each key of batch, bypassing the store.
func writeTestBatchFile(t *testing.T, config DataLakeConfig, storeBucket *storeBucket, batch BatchDescriptor) {
	var values [][]byte
	for key := batch.First; key <= batch.Last; key++ {
		values = append(values, testValue(key))
	}
	writeTestBatchFileWithValues(t, config, storeBucket, batch, values)
}

// iterateTestKeys returns the keys an iterator from startKey visits, checking each value.
func iterateTestKeys(t *testing.T, iterator datalaketypes.DataLakeIterator) []uint64 {
	ctx := context.Background()
	defer func() { require.NoError(t, iterator.Close()) }()
	var keys []uint64
	for {
		ok, err := iterator.Next(ctx)
		require.NoError(t, err)
		if !ok {
			return keys
		}
		value, err := iterator.Value(ctx)
		require.NoError(t, err)
		require.Equal(t, testValue(iterator.Key()), value, "key %d", iterator.Key())
		keys = append(keys, iterator.Key())
	}
}

// Checks the value Get() and Has() report for the provided key.
func requireValue(t *testing.T, reader datalaketypes.DataLakeReader, key uint64, expected []byte) {
	ctx := context.Background()
	value, ok, err := reader.Get(ctx, key)
	require.NoError(t, err)
	require.Equal(t, expected != nil, ok, "key %d", key)
	require.Equal(t, expected, value, "key %d", key)
	has, err := reader.Has(ctx, key)
	require.NoError(t, err)
	require.Equal(t, expected != nil, has, "key %d", key)
}

func TestDataLakeWritesOneFilePerBatch(t *testing.T) {
	config := newTestConfig(t)
	lake := openTestDataLake(t, config)
	putTestKeys(t, lake, 10, 21)
	require.NoError(t, lake.Close())

	require.Equal(t, testFileNames(BatchDescriptor{10, 13}, BatchDescriptor{14, 17}, BatchDescriptor{18, 21}),
		listTestFiles(t, openTestStoreBucket(t, config)))
	reader := openTestDataLakeReader(t, config)
	for key := uint64(10); key <= 21; key++ {
		requireValue(t, reader, key, testValue(key))
	}
	requireValue(t, reader, 9, nil)
	requireValue(t, reader, 22, nil)
	first, ok := reader.GetFirstKey()
	require.True(t, ok)
	require.Equal(t, uint64(10), first)
	highest, ok := reader.GetHighestKey()
	require.True(t, ok)
	require.Equal(t, uint64(21), highest)
}

func TestDataLakeCloseWritesThePartialBatch(t *testing.T) {
	ctx := context.Background()
	config := newTestConfig(t)
	storeBucket := openTestStoreBucket(t, config)
	lake := openTestDataLake(t, config)
	putTestKeys(t, lake, 0, 5)
	require.NoError(t, lake.Close())

	require.Equal(t, testFileNames(BatchDescriptor{0, 3}, BatchDescriptor{4, 7}), listTestFiles(t, storeBucket))
	metadata := readTestMetadata(t, storeBucket)
	require.Equal(t, uint64(6), metadata.durableWatermark)
	require.NotZero(t, metadata.partialBatchFileSize)
	reader := openTestDataLakeReader(t, config)
	for key := uint64(0); key <= 5; key++ {
		requireValue(t, reader, key, testValue(key))
	}
	requireValue(t, reader, 6, nil)

	unchanged := openTestDataLake(t, config)
	require.NoError(t, unchanged.Close())
	require.True(t, metadata.SameContent(readTestMetadata(t, storeBucket)), "closing a store not written again")

	reopened := openTestDataLake(t, config)
	require.Equal(t, uint64(6), reopened.GetDurableWatermark())
	require.ErrorContains(t, reopened.Put(ctx, 7, testValue(7)), "gap")
	putTestKeys(t, reopened, 6, 9)
	require.NoError(t, reopened.Close())

	metadata = readTestMetadata(t, storeBucket)
	require.Equal(t, uint64(10), metadata.durableWatermark)
	require.NotZero(t, metadata.partialBatchFileSize, "the batch from key 8 is partial")
	require.Equal(t, testFileNames(BatchDescriptor{0, 3}, BatchDescriptor{4, 7}, BatchDescriptor{8, 11}),
		listTestFiles(t, storeBucket))
	iterator, err := openTestDataLakeReader(t, config).Iterator(ctx, 0)
	require.NoError(t, err)
	require.Equal(t, keyRange(0, 9), iterateTestKeys(t, iterator), "the continued batch holds each key once")
}

// readTestNonce returns the nonce in the header of the batch file holding batch, bypassing the store.
func readTestNonce(t *testing.T, storeBucket *storeBucket, batch BatchDescriptor) uint32 {
	data, _, found, err := storeBucket.ReadBatchRange(context.Background(), batch, 0, batchHeaderSize)
	require.NoError(t, err)
	require.True(t, found)
	header, err := parseBatchHeader(data)
	require.NoError(t, err)
	return header.nonce
}

func TestDataLakeRewritingThePartialBatchRaisesItsNonce(t *testing.T) {
	config := newTestConfig(t)
	storeBucket := openTestStoreBucket(t, config)
	lake := openTestDataLake(t, config)
	putTestKeys(t, lake, 0, 5)
	require.NoError(t, lake.Close())
	require.Zero(t, readTestNonce(t, storeBucket, BatchDescriptor{0, 3}))
	require.Zero(t, readTestNonce(t, storeBucket, BatchDescriptor{4, 7}))

	reopened := openTestDataLake(t, config)
	putTestKeys(t, reopened, 6, 6)
	require.NoError(t, reopened.Close())
	require.Equal(t, uint32(1), readTestNonce(t, storeBucket, BatchDescriptor{4, 7}),
		"the partial batch written again")

	completed := openTestDataLake(t, config)
	putTestKeys(t, completed, 7, 8)
	require.NoError(t, completed.Close())
	require.Equal(t, uint32(2), readTestNonce(t, storeBucket, BatchDescriptor{4, 7}), "the partial batch completed")
	require.Zero(t, readTestNonce(t, storeBucket, BatchDescriptor{0, 3}), "a complete batch is not written again")
	require.Zero(t, readTestNonce(t, storeBucket, BatchDescriptor{8, 11}), "a new batch")
}

func TestDataLakeReaderSurvivesTheCompletionOfAPartialBatch(t *testing.T) {
	ctx := context.Background()
	config := newTestConfig(t)
	lake := openTestDataLake(t, config)
	putTestKeys(t, lake, 0, 5)
	require.NoError(t, lake.Close())
	reader := openTestDataLakeReader(t, config)

	reopened := openTestDataLake(t, config)
	putTestKeys(t, reopened, 6, 7)
	require.NoError(t, reopened.Close())

	for key := uint64(0); key <= 5; key++ {
		requireValue(t, reader, key, testValue(key))
	}
	iterator, err := reader.Iterator(ctx, 0)
	require.NoError(t, err)
	require.Equal(t, keyRange(0, 5), iterateTestKeys(t, iterator))
	iterator, err = openTestDataLakeReader(t, config).Iterator(ctx, 0)
	require.NoError(t, err)
	require.Equal(t, keyRange(0, 7), iterateTestKeys(t, iterator))
}

func TestDataLakeContinuationIsNotDuplicatedAfterACrash(t *testing.T) {
	ctx := context.Background()
	config := newTestConfig(t)
	storeBucket := openTestStoreBucket(t, config)
	lake := openTestDataLake(t, config)
	putTestKeys(t, lake, 0, 5)
	require.NoError(t, lake.Close())
	partial, found, err := storeBucket.ReadMetadata(ctx)
	require.NoError(t, err)
	require.True(t, found)

	// A crash after the continued batch and the next partial batch commit, before the metadata recording them
	// lands.
	reopened := openTestDataLake(t, config)
	putTestKeys(t, reopened, 6, 9)
	require.NoError(t, reopened.Close())
	require.NoError(t, storeBucket.WriteMetadata(ctx, partial))

	recovered := openTestDataLake(t, config)
	require.Equal(t, uint64(6), recovered.GetDurableWatermark())
	putTestKeys(t, recovered, 6, 9)
	require.NoError(t, recovered.Close())
	iterator, err := openTestDataLakeReader(t, config).Iterator(ctx, 0)
	require.NoError(t, err)
	require.Equal(t, keyRange(0, 9), iterateTestKeys(t, iterator))
}

func TestDataLakeBatchSizeChangeTakesEffectAfterThePartialBatch(t *testing.T) {
	ctx := context.Background()
	config := newTestConfig(t)
	storeBucket := openTestStoreBucket(t, config)
	lake := openTestDataLake(t, config)
	putTestKeys(t, lake, 0, 5)
	require.NoError(t, lake.Close())

	config.BatchSize = 3
	reopened := openTestDataLake(t, config)
	putTestKeys(t, reopened, 6, 10)
	require.NoError(t, reopened.Close())
	metadata := readTestMetadata(t, storeBucket)
	require.Equal(t, []BatchSizeChange{{start: 0, batchSize: 4}, {start: 8, batchSize: 3}},
		metadata.history.Changes())
	require.Zero(t, metadata.partialBatchFileSize)
	require.Equal(t, testFileNames(BatchDescriptor{0, 3}, BatchDescriptor{4, 7}, BatchDescriptor{8, 10}),
		listTestFiles(t, storeBucket))
	iterator, err := openTestDataLakeReader(t, config).Iterator(ctx, 0)
	require.NoError(t, err)
	require.Equal(t, keyRange(0, 10), iterateTestKeys(t, iterator))
}

func TestDataLakeForkRollbackIntoThePartialBatchDropsIt(t *testing.T) {
	ctx := context.Background()
	config := newTestConfig(t)
	storeBucket := openTestStoreBucket(t, config)
	lake := openTestDataLake(t, config)
	putTestKeys(t, lake, 0, 5)
	require.NoError(t, lake.Close())
	partial := readTestMetadata(t, storeBucket)

	require.NoError(t, RollBackDataLake(ctx, "store", config, 6))
	require.Equal(t, partial, readTestMetadata(t, storeBucket), "a rollback above every key changes nothing")

	require.NoError(t, RollBackDataLake(ctx, "store", config, 5))
	metadata := readTestMetadata(t, storeBucket)
	require.Equal(t, uint64(4), metadata.durableWatermark)
	require.Zero(t, metadata.partialBatchFileSize)
	require.Equal(t, testFileNames(BatchDescriptor{0, 3}), listTestFiles(t, storeBucket))

	forked := openTestDataLake(t, config)
	require.NoError(t, forked.Put(ctx, 4, []byte("forked")))
	require.NoError(t, forked.Close())
	requireValue(t, openTestDataLakeReader(t, config), 4, []byte("forked"))
}

func TestDataLakeIteratesAcrossBatches(t *testing.T) {
	ctx := context.Background()
	config := newTestConfig(t)
	lake := openTestDataLake(t, config)
	putTestKeys(t, lake, 5, 42)
	require.NoError(t, lake.Close())

	for _, queueSize := range []int{1, 3, 50} {
		config.IteratorQueueSize = queueSize
		reader := openTestDataLakeReader(t, config)
		for _, start := range []uint64{0, 5, 6, 10, 38, 42} {
			iterator, err := reader.Iterator(ctx, start)
			require.NoError(t, err)
			require.Equal(t, keyRange(max(start, 5), 42), iterateTestKeys(t, iterator),
				"queue size %d, start %d", queueSize, start)
		}
	}
	iterator, err := openTestDataLakeReader(t, config).Iterator(ctx, 43)
	require.NoError(t, err)
	require.Empty(t, iterateTestKeys(t, iterator), "no key above the highest is visited")
}

func TestDataLakeIteratorStopsEarly(t *testing.T) {
	ctx := context.Background()
	config := newTestConfig(t)
	lake := openTestDataLake(t, config)
	putTestKeys(t, lake, 0, 99)
	require.NoError(t, lake.Close())
	iterator, err := openTestDataLakeReader(t, config).Iterator(ctx, 0)
	require.NoError(t, err)
	ok, err := iterator.Next(ctx)
	require.NoError(t, err)
	require.True(t, ok)
	require.NoError(t, iterator.Close(), "closing stops the fetches still running")
}

func TestDataLakeBatchSizeChangeIsRecordedWithItsFirstBatch(t *testing.T) {
	ctx := context.Background()
	config := newTestConfig(t)
	storeBucket := openTestStoreBucket(t, config)
	lake := openTestDataLake(t, config)
	putTestKeys(t, lake, 0, 7)
	require.NoError(t, lake.Close())

	config.BatchSize = 3
	reopened := openTestDataLake(t, config)
	putTestKeys(t, reopened, 8, 9)
	require.Equal(t, []BatchSizeChange{{start: 0, batchSize: 4}},
		readTestMetadata(t, storeBucket).history.Changes(),
		"no batch of the new size is durable yet")

	putTestKeys(t, reopened, 10, 13)
	require.NoError(t, reopened.Close())
	metadata := readTestMetadata(t, storeBucket)
	require.Equal(t, []BatchSizeChange{{start: 0, batchSize: 4}, {start: 8, batchSize: 3}},
		metadata.history.Changes())
	require.Equal(t, uint64(14), metadata.durableWatermark)
	expected := testFileNames(
		BatchDescriptor{0, 3}, BatchDescriptor{4, 7}, BatchDescriptor{8, 10}, BatchDescriptor{11, 13})
	require.Equal(t, expected, listTestFiles(t, storeBucket))

	iterator, err := openTestDataLakeReader(t, config).Iterator(ctx, 0)
	require.NoError(t, err)
	require.Equal(t, keyRange(0, 13), iterateTestKeys(t, iterator))
}

func TestDataLakeOpenSweepsFilesAboveTheDurableWatermark(t *testing.T) {
	config := newTestConfig(t)
	storeBucket := openTestStoreBucket(t, config)
	lake := openTestDataLake(t, config)
	putTestKeys(t, lake, 0, 7)
	require.NoError(t, lake.Close())

	// Batch files left by crashes: one committed before its metadata write, one of a batch size since abandoned.
	writeTestBatchFile(t, config, storeBucket, BatchDescriptor{8, 11})
	writeTestBatchFile(t, config, storeBucket, BatchDescriptor{8, 9})
	reopened := openTestDataLake(t, config)
	require.Equal(t, testFileNames(BatchDescriptor{0, 3}, BatchDescriptor{4, 7}), listTestFiles(t, storeBucket))
	require.Equal(t, uint64(8), reopened.GetDurableWatermark())
	putTestKeys(t, reopened, 8, 11)
	require.NoError(t, reopened.Close())
}

func TestDataLakeOpenSweepsTheFilesOfAStoreWithoutMetadata(t *testing.T) {
	config := newTestConfig(t)
	storeBucket := openTestStoreBucket(t, config)
	writeTestBatchFile(t, config, storeBucket, BatchDescriptor{100, 103})
	lake := openTestDataLake(t, config)
	require.Empty(t, listTestFiles(t, storeBucket))
	_, ok := lake.GetFirstKey()
	require.False(t, ok)
}

func TestDataLakeOpenRefusesToSweepForeignFiles(t *testing.T) {
	config := newTestConfig(t)
	storeBucket := openTestStoreBucket(t, config)
	require.NoError(t, storeBucket.bucket.WriteAll(context.Background(), "store/12345", []byte("x"), nil))
	_, err := NewDataLakeWriter(context.Background(), "store", config)
	require.ErrorContains(t, err, "did not write")
}

func TestDataLakeCatchUpComparesValuesPutAgain(t *testing.T) {
	ctx := context.Background()
	config := newTestConfig(t)
	lake := openTestDataLake(t, config)
	putTestKeys(t, lake, 0, 11)
	require.NoError(t, lake.Close())

	matching := openTestDataLake(t, config)
	putTestKeys(t, matching, 2, 11)
	putTestKeys(t, matching, 12, 15)
	require.NoError(t, matching.Close())
	require.Equal(t, uint64(16), readTestMetadata(t, openTestStoreBucket(t, config)).durableWatermark)

	mismatched := openTestDataLake(t, config)
	require.NoError(t, mismatched.Put(ctx, 6, testValue(6)))
	require.NoError(t, mismatched.Put(ctx, 7, []byte("a different value")), "a put is accepted before comparing")
	require.ErrorContains(t, mismatched.Close(), "key 7 was put again")
}

func TestDataLakeCatchUpSkipsPrunedKeys(t *testing.T) {
	ctx := context.Background()
	config := newTestConfig(t)
	lake := openTestDataLake(t, config)
	putTestKeys(t, lake, 0, 11)
	require.NoError(t, lake.Close())
	pruned := openTestDataLake(t, config)
	putTestKeys(t, pruned, 11, 11)
	require.NoError(t, pruned.PruneBelow(ctx, 8))
	require.NoError(t, pruned.Close())

	reopened := openTestDataLake(t, config)
	require.NoError(t, reopened.Put(ctx, 1, []byte("anything")), "a pruned key is not compared")
	require.NoError(t, reopened.Close())
}

func TestDataLakeCatchUpHoldsDeletesBelowTheKeysNotYetCompared(t *testing.T) {
	ctx := context.Background()
	faulty, config := newFaultyBucket(t)
	lake := openTestDataLake(t, config)
	putTestKeys(t, lake, 0, 15)
	require.NoError(t, lake.Close())

	// Holds the comparison of key 4 until released, by holding every read of its batch file.
	release := make(chan struct{})
	releaseHold := sync.OnceFunc(func() { close(release) })
	// A failed assertion must release the hold too, or closing the store waits on the comparison forever.
	defer releaseHold()
	heldFile := BatchDescriptor{4, 7}.FileName()
	faulty.SetHook(func(ctx context.Context, op string, key string) error {
		if op == "read" && strings.HasSuffix(key, heldFile) {
			select {
			case <-release:
			case <-ctx.Done():
				return ctx.Err()
			}
		}
		return nil
	})
	reopened := openTestDataLake(t, config)
	putTestKeys(t, reopened, 4, 10)
	require.NoError(t, reopened.PruneBelow(ctx, 12))
	require.Eventually(t, func() bool { return reopened.GetDeletionWatermark() == 4 },
		5*time.Second, time.Millisecond, "the batch below the key waiting to be compared is deleted")
	require.Never(t, func() bool { return reopened.GetDeletionWatermark() > 4 },
		100*time.Millisecond, time.Millisecond, "the batch of the key waiting to be compared is kept")
	releaseHold()
	require.NoError(t, reopened.Close())
	require.Equal(t, uint64(8), readTestMetadata(t, openTestStoreBucket(t, config)).deletionWatermark,
		"the deletes resume once the comparison is made")
}

func TestDataLakePruneBeforeTheFirstPutRemovesNothing(t *testing.T) {
	ctx := context.Background()
	config := newTestConfig(t)
	storeBucket := openTestStoreBucket(t, config)
	lake := openTestDataLake(t, config)
	putTestKeys(t, lake, 0, 11)
	require.NoError(t, lake.Close())

	reopened := openTestDataLake(t, config)
	require.NoError(t, reopened.PruneBelow(ctx, 8))
	first, ok := reopened.GetFirstKey()
	require.True(t, ok)
	require.Equal(t, uint64(0), first)
	require.NoError(t, reopened.Close())
	require.Equal(t, uint64(0), readTestMetadata(t, storeBucket).deletionWatermark)
	require.Equal(t, testFileNames(BatchDescriptor{0, 3}, BatchDescriptor{4, 7}, BatchDescriptor{8, 11}),
		listTestFiles(t, storeBucket))
}

func TestDataLakeCatchUpPruneStopsBelowTheKeyLastPutAgain(t *testing.T) {
	ctx := context.Background()
	config := newTestConfig(t)
	lake := openTestDataLake(t, config)
	putTestKeys(t, lake, 0, 23)
	require.NoError(t, lake.Close())

	reopened := openTestDataLake(t, config)
	putTestKeys(t, reopened, 4, 9)
	require.NoError(t, reopened.PruneBelow(ctx, 20))
	require.Eventually(t, func() bool { return reopened.GetDeletionWatermark() == 8 },
		5*time.Second, time.Millisecond, "the batches below the batch of the key last put again are deleted")
	// By now the values put again are compared, so no comparison waiting in the queue holds the deletes back.
	require.Never(t, func() bool { return reopened.GetDeletionWatermark() > 8 },
		100*time.Millisecond, time.Millisecond, "the batch of the key last put again is kept")
	putTestKeys(t, reopened, 10, 23)
	require.NoError(t, reopened.Close(), "the comparator reads every batch file past the key last put again")
}

func TestDataLakeCatchUpFailsAKeyPutAgainOutOfOrder(t *testing.T) {
	ctx := context.Background()
	config := newTestConfig(t)
	lake := openTestDataLake(t, config)
	putTestKeys(t, lake, 0, 11)
	require.NoError(t, lake.Close())

	reopened := openTestDataLake(t, config)
	require.NoError(t, reopened.Put(ctx, 6, testValue(6)))
	require.NoError(t, reopened.Put(ctx, 5, testValue(5)))
	require.ErrorContains(t, reopened.Close(), "keys put again must ascend")
}

func TestDataLakeValidatesPuts(t *testing.T) {
	ctx := context.Background()
	config := newTestConfig(t)
	config.MaxValueSize = 10
	lake := openTestDataLake(t, config)
	require.ErrorContains(t, lake.Put(ctx, ^uint64(0), nil), "not supported")
	require.ErrorContains(t, lake.Put(ctx, 1, make([]byte, 11)), "larger than the limit")
	putTestKeys(t, lake, 50, 53)
	require.ErrorContains(t, lake.Put(ctx, 55, nil), "gap")
	putTestKeys(t, lake, 54, 55)
	require.ErrorContains(t, lake.Put(ctx, 55, testValue(55)), "not yet durable")
	require.NoError(t, lake.Close())
	reopened := openTestDataLake(t, config)
	require.NoError(t, reopened.Put(ctx, 51, testValue(51)), "a durable key is caught up")
	require.NoError(t, reopened.Close())
}

func TestDataLakePrunesWholeBatches(t *testing.T) {
	ctx := context.Background()
	config := newTestConfig(t)
	storeBucket := openTestStoreBucket(t, config)
	lake := openTestDataLake(t, config)
	putTestKeys(t, lake, 0, 11)
	require.NoError(t, lake.Close())
	pruned := openTestDataLake(t, config)
	putTestKeys(t, pruned, 11, 11)
	require.NoError(t, pruned.PruneBelow(ctx, 6))
	require.ErrorContains(t, pruned.PruneBelow(ctx, 12), "highest key")
	require.NoError(t, pruned.Close())

	require.Equal(t, testFileNames(BatchDescriptor{4, 7}, BatchDescriptor{8, 11}),
		listTestFiles(t, storeBucket))
	require.Equal(t, uint64(4), readTestMetadata(t, storeBucket).deletionWatermark,
		"a prune inside a batch keeps the whole batch")
	reader := openTestDataLakeReader(t, config)
	first, ok := reader.GetFirstKey()
	require.True(t, ok)
	require.Equal(t, uint64(4), first)
	requireValue(t, reader, 3, nil)
	requireValue(t, reader, 5, testValue(5))
	iterator, err := reader.Iterator(ctx, 0)
	require.NoError(t, err)
	require.Equal(t, keyRange(4, 11), iterateTestKeys(t, iterator))

	reopened := openTestDataLake(t, config)
	putTestKeys(t, reopened, 11, 11)
	require.NoError(t, reopened.PruneBelow(ctx, 9))
	require.NoError(t, reopened.Close())
	require.Equal(t, testFileNames(BatchDescriptor{8, 11}), listTestFiles(t, storeBucket))
	require.Equal(t, uint64(8), readTestMetadata(t, storeBucket).deletionWatermark)
}

func TestDataLakePruneKeepsTheLastCommittedBatch(t *testing.T) {
	ctx := context.Background()
	config := newTestConfig(t)
	lake := openTestDataLake(t, config)
	putTestKeys(t, lake, 0, 5)
	require.NoError(t, lake.Close())

	reopened := openTestDataLake(t, config)
	putTestKeys(t, reopened, 6, 8)
	// Batch 4 to 7 is the last committed batch whether or not its write has landed: until it does, the partial
	// batch file of keys 4 and 5 is.
	require.NoError(t, reopened.PruneBelow(ctx, 8))
	first, ok := reopened.GetFirstKey()
	require.True(t, ok)
	require.Equal(t, uint64(4), first)
	require.NoError(t, reopened.Close())
}

func TestDataLakeCrashAfterAPruneIntoThePartialBatchLeavesAWorkingStore(t *testing.T) {
	ctx := context.Background()
	config := newTestConfig(t)
	storeBucket := openTestStoreBucket(t, config)
	lake := openTestDataLake(t, config)
	putTestKeys(t, lake, 0, 5)
	require.NoError(t, lake.Close())

	reopened := openTestDataLake(t, config)
	putTestKeys(t, reopened, 6, 6)
	require.NoError(t, reopened.PruneBelow(ctx, 6))
	// The metadata recording the prune while the durable watermark is still inside batch 4 to 7.
	var crashed []byte
	require.Eventually(t, func() bool {
		data, found, err := storeBucket.ReadMetadata(ctx)
		if err != nil || !found {
			return false
		}
		metadata, err := deserializeStoreMetadata(data)
		if err != nil {
			return false
		}
		crashed = data
		return metadata.scheduledDeletionWatermark > 0
	}, 5*time.Second, time.Millisecond)
	metadata, err := deserializeStoreMetadata(crashed)
	require.NoError(t, err)
	require.Equal(t, uint64(4), metadata.scheduledDeletionWatermark)
	require.Equal(t, uint64(6), metadata.durableWatermark)

	// A crash before the batch completes, which leaves that metadata in place.
	require.NoError(t, reopened.Close())
	require.NoError(t, storeBucket.WriteMetadata(ctx, crashed))

	recovered := openTestDataLake(t, config)
	putTestKeys(t, recovered, 6, 9)
	require.NoError(t, recovered.Close())
	iterator, err := openTestDataLakeReader(t, config).Iterator(ctx, 0)
	require.NoError(t, err)
	require.Equal(t, keyRange(4, 9), iterateTestKeys(t, iterator))
}

func TestDataLakePrunesTheHistory(t *testing.T) {
	ctx := context.Background()
	config := newTestConfig(t)
	storeBucket := openTestStoreBucket(t, config)
	lake := openTestDataLake(t, config)
	putTestKeys(t, lake, 0, 7)
	require.NoError(t, lake.Close())
	config.BatchSize = 2
	reopened := openTestDataLake(t, config)
	putTestKeys(t, reopened, 8, 11)
	require.NoError(t, reopened.Close())
	require.Len(t, readTestMetadata(t, storeBucket).history.Changes(), 2)

	pruned := openTestDataLake(t, config)
	putTestKeys(t, pruned, 11, 11)
	require.NoError(t, pruned.PruneBelow(ctx, 10))
	require.NoError(t, pruned.Close())
	require.Equal(t, []BatchSizeChange{{start: 8, batchSize: 2}},
		readTestMetadata(t, storeBucket).history.Changes())
	require.Equal(t, testFileNames(BatchDescriptor{10, 11}), listTestFiles(t, storeBucket))
}

func TestDataLakeForkRollback(t *testing.T) {
	ctx := context.Background()
	config := newTestConfig(t)
	storeBucket := openTestStoreBucket(t, config)
	lake := openTestDataLake(t, config)
	putTestKeys(t, lake, 0, 7)
	require.NoError(t, lake.Close())
	config.BatchSize = 2
	reopened := openTestDataLake(t, config)
	putTestKeys(t, reopened, 8, 11)
	require.NoError(t, reopened.Close())
	sequence := readTestMetadata(t, storeBucket).sequenceNumber

	require.NoError(t, RollBackDataLake(ctx, "store", config, 6))
	metadata := readTestMetadata(t, storeBucket)
	require.Equal(t, uint64(4), metadata.durableWatermark, "the keys below the start of the batch are kept")
	require.Equal(t, sequence+1, metadata.sequenceNumber)
	require.Equal(t, []BatchSizeChange{{start: 0, batchSize: 4}}, metadata.history.Changes())
	require.Equal(t, testFileNames(BatchDescriptor{0, 3}), listTestFiles(t, storeBucket))

	forked := openTestDataLake(t, config)
	require.NoError(t, forked.Put(ctx, 4, []byte("forked")), "the rolled back keys take new values")
	require.NoError(t, forked.Put(ctx, 5, []byte("forked")))
	require.NoError(t, forked.Close())
	requireValue(t, openTestDataLakeReader(t, config), 4, []byte("forked"))
	require.Equal(t, []BatchSizeChange{{start: 0, batchSize: 4}, {start: 4, batchSize: 2}},
		readTestMetadata(t, storeBucket).history.Changes())
}

func TestDataLakeRollbackRestoresPrunedKeysWhoseFilesRemain(t *testing.T) {
	ctx := context.Background()
	config := newTestConfig(t)
	storeBucket := openTestStoreBucket(t, config)
	lake := openTestDataLake(t, config)
	putTestKeys(t, lake, 0, 27)
	require.NoError(t, lake.Close())
	pruned := openTestDataLake(t, config)
	putTestKeys(t, pruned, 27, 27)
	require.NoError(t, pruned.PruneBelow(ctx, 20))
	require.NoError(t, pruned.Close())
	// The batch files of pruned keys that a lagging deleter has not yet deleted.
	for _, batch := range []BatchDescriptor{{8, 11}, {12, 15}, {16, 19}} {
		writeTestBatchFile(t, config, storeBucket, batch)
	}

	require.NoError(t, RollBackDataLake(ctx, "store", config, 26))
	metadata := readTestMetadata(t, storeBucket)
	require.Equal(t, uint64(24), metadata.durableWatermark)
	require.Equal(t, uint64(8), metadata.scheduledDeletionWatermark)
	require.Equal(t, uint64(8), metadata.deletionWatermark, "no batch file is left pending deletion")
	require.Equal(t, testFileNames(BatchDescriptor{8, 11}, BatchDescriptor{12, 15}, BatchDescriptor{16, 19},
		BatchDescriptor{20, 23}), listTestFiles(t, storeBucket))
	reader := openTestDataLakeReader(t, config)
	requireValue(t, reader, 7, nil)
	iterator, err := reader.Iterator(ctx, 0)
	require.NoError(t, err)
	require.Equal(t, keyRange(8, 23), iterateTestKeys(t, iterator))
}

func TestDataLakeRollbackDeletesEveryFileOutsideTheKeptBatches(t *testing.T) {
	ctx := context.Background()
	config := newTestConfig(t)
	storeBucket := openTestStoreBucket(t, config)
	lake := openTestDataLake(t, config)
	putTestKeys(t, lake, 0, 27)
	require.NoError(t, lake.Close())
	pruned := openTestDataLake(t, config)
	putTestKeys(t, pruned, 27, 27)
	require.NoError(t, pruned.PruneBelow(ctx, 20))
	require.NoError(t, pruned.Close())
	// Batch files below a missing one, as an earlier restart leaves, and one of a batch size since abandoned.
	writeTestBatchFile(t, config, storeBucket, BatchDescriptor{8, 11})
	writeTestBatchFile(t, config, storeBucket, BatchDescriptor{4, 5})

	require.NoError(t, RollBackDataLake(ctx, "store", config, 17))
	metadata := readTestMetadata(t, storeBucket)
	require.Equal(t, uint64(16), metadata.durableWatermark)
	require.Equal(t, uint64(16), metadata.scheduledDeletionWatermark)
	require.Equal(t, uint64(16), metadata.deletionWatermark)
	require.Empty(t, listTestFiles(t, storeBucket))

	restarted := openTestDataLake(t, config)
	putTestKeys(t, restarted, 16, 19)
	require.NoError(t, restarted.Close())
	require.Equal(t, testFileNames(BatchDescriptor{16, 19}), listTestFiles(t, storeBucket))
	require.Equal(t, uint64(16), readTestMetadata(t, storeBucket).deletionWatermark)
}

func TestDataLakeForkRollbackBelowTheFirstKeyEmptiesTheStore(t *testing.T) {
	ctx := context.Background()
	config := newTestConfig(t)
	lake := openTestDataLake(t, config)
	putTestKeys(t, lake, 20, 27)
	require.NoError(t, lake.Close())

	require.NoError(t, RollBackDataLake(ctx, "store", config, 3))
	emptied := openTestDataLake(t, config)
	_, ok := emptied.GetFirstKey()
	require.False(t, ok)
	putTestKeys(t, emptied, 5, 8)
	require.NoError(t, emptied.Close())
	requireValue(t, openTestDataLakeReader(t, config), 5, testValue(5))
	require.NoError(t, RollBackDataLake(ctx, "missing", config, 3), "a store never written is left alone")
}

func TestDataLakeBatchWriteFailureFailsTheStore(t *testing.T) {
	ctx := context.Background()
	faulty, config := newFaultyBucket(t)
	lake := openTestDataLake(t, config)
	faulty.SetHook(func(_ context.Context, op string, key string) error {
		if op == "commit" && !strings.HasSuffix(key, lakecommon.MetadataObjectName) {
			return &injectedError{code: gcerrors.Unknown}
		}
		return nil
	})
	putTestKeys(t, lake, 0, 3)
	require.ErrorContains(t, lake.Close(), "commit batch")
	require.Error(t, lake.Put(ctx, 4, nil))
	faulty.SetHook(nil)
	require.Empty(t, listTestFiles(t, openTestStoreBucket(t, config)), "a failed batch leaves no batch file")
}

func TestDataLakeReportsAMissingFileAsCorruption(t *testing.T) {
	ctx := context.Background()
	config := newTestConfig(t)
	lake := openTestDataLake(t, config)
	putTestKeys(t, lake, 0, 7)
	require.NoError(t, lake.Close())
	require.NoError(t, openTestStoreBucket(t, config).DeleteFile(ctx, BatchDescriptor{4, 7}.FileName()))

	_, _, err := openTestDataLakeReader(t, config).Get(ctx, 5)
	require.ErrorContains(t, err, "possible data corruption")
	reopened := openTestDataLake(t, config)
	require.NoError(t, reopened.Put(ctx, 5, testValue(5)), "a put is accepted before comparing")
	require.ErrorContains(t, reopened.Close(), "possible data corruption")
}

func TestDataLakeReaderExplainsMissingFiles(t *testing.T) {
	ctx := context.Background()
	config := newTestConfig(t)
	lake := openTestDataLake(t, config)
	putTestKeys(t, lake, 0, 11)
	require.NoError(t, lake.Close())
	reader := openTestDataLakeReader(t, config)

	pruned := openTestDataLake(t, config)
	putTestKeys(t, pruned, 11, 11)
	require.NoError(t, pruned.PruneBelow(ctx, 4))
	require.NoError(t, pruned.Close())
	_, _, err := reader.Get(ctx, 2)
	require.ErrorContains(t, err, "key 2 has been pruned")

	require.NoError(t, RollBackDataLake(ctx, "store", config, 8))
	_, _, err = reader.Get(ctx, 9)
	require.ErrorContains(t, err, "key 9 has been rolled back")

	stale := openTestDataLakeReader(t, config)
	older := readTestMetadata(t, openTestStoreBucket(t, config))
	older.sequenceNumber = 1
	require.NoError(t, openTestStoreBucket(t, config).WriteMetadata(ctx, older.Serialize()))
	require.NoError(t, openTestStoreBucket(t, config).DeleteFile(ctx, BatchDescriptor{4, 7}.FileName()))
	_, _, err = stale.Get(ctx, 5)
	require.ErrorContains(t, err, "went backwards")
}

func TestDataLakeReaderReadsTheDurableKeys(t *testing.T) {
	ctx := context.Background()
	config := newTestConfig(t)
	_, found, err := OpenDataLakeReader(ctx, "store", config)
	require.NoError(t, err)
	require.False(t, found)

	lake := openTestDataLake(t, config)
	putTestKeys(t, lake, 3, 13)
	require.NoError(t, lake.Close())

	reader := openTestDataLakeReader(t, config)
	first, ok := reader.GetFirstKey()
	require.True(t, ok)
	require.Equal(t, uint64(3), first)
	highest, ok := reader.GetHighestKey()
	require.True(t, ok)
	require.Equal(t, uint64(13), highest)
	value, ok, err := reader.Get(ctx, 9)
	require.NoError(t, err)
	require.True(t, ok)
	require.Equal(t, testValue(9), value)
	has, err := reader.Has(ctx, 9)
	require.NoError(t, err)
	require.True(t, has)
	iterator, err := reader.Iterator(ctx, 0)
	require.NoError(t, err)
	require.Equal(t, keyRange(3, 13), iterateTestKeys(t, iterator))

	stores, err := ListStores(ctx, config)
	require.NoError(t, err)
	require.Equal(t, []string{"store"}, stores)
}

func TestReadBatchHistoryReportsTheRecordedBatches(t *testing.T) {
	ctx := context.Background()
	config := newTestConfig(t)
	_, found, err := ReadBatchHistory(ctx, "store", config)
	require.NoError(t, err)
	require.False(t, found)

	lake := openTestDataLake(t, config)
	putTestKeys(t, lake, 3, 13)
	require.NoError(t, lake.Close())

	history, found, err := ReadBatchHistory(ctx, "store", config)
	require.NoError(t, err)
	require.True(t, found)
	batch, ok := history.BatchOf(5)
	require.True(t, ok)
	require.Equal(t, BatchDescriptor{3, 6}, batch)
	_, ok = history.BatchOf(2)
	require.False(t, ok, "no batch holds a key below the first")
	size, ok := history.LastBatchSize()
	require.True(t, ok)
	require.Equal(t, uint64(4), size)
}

func TestDataLakeMetadataSequenceIncreasesWithEachWrite(t *testing.T) {
	config := newTestConfig(t)
	storeBucket := openTestStoreBucket(t, config)
	lake := openTestDataLake(t, config)
	putTestKeys(t, lake, 0, 3)
	require.NoError(t, lake.Close())
	first := readTestMetadata(t, storeBucket).sequenceNumber
	reopened := openTestDataLake(t, config)
	putTestKeys(t, reopened, 4, 7)
	require.NoError(t, reopened.Close())
	require.Greater(t, readTestMetadata(t, storeBucket).sequenceNumber, first)
}

func TestDataLakeRefusesTheMetadataOfASparseStore(t *testing.T) {
	ctx := context.Background()
	config := newTestConfig(t)
	metadata := storeMetadata{sequenceNumber: 1}.Serialize()
	metadata[7] = 2
	require.NoError(t, openTestStoreBucket(t, config).WriteMetadata(ctx, metadata))
	_, err := NewDataLakeWriter(ctx, "store", config)
	require.ErrorContains(t, err, "not of a sequential store")
}

func TestDataLakeRefusesInvalidNamesAndDisabledConfigs(t *testing.T) {
	ctx := context.Background()
	config := newTestConfig(t)
	_, err := NewDataLakeWriter(ctx, "a/b", config)
	require.ErrorContains(t, err, "invalid store name")
	config.Enabled = false
	_, err = NewDataLakeWriter(ctx, "store", config)
	require.ErrorContains(t, err, "disabled")
	require.ErrorContains(t, RollBackDataLake(ctx, "store", config, 0), "disabled")
	_, _, err = OpenDataLakeReader(ctx, "store", config)
	require.ErrorContains(t, err, "disabled")
}

func TestDataLakeCallsFailAfterClose(t *testing.T) {
	ctx := context.Background()
	lake := openTestDataLake(t, newTestConfig(t))
	putTestKeys(t, lake, 0, 5)
	require.NoError(t, lake.Close())
	require.NoError(t, lake.Close(), "closing again returns the same outcome")
	require.ErrorContains(t, lake.Put(ctx, 6, nil), "closed")
	require.ErrorContains(t, lake.PruneBelow(ctx, 1), "closed")
}

func TestDataLakeIteratorStartsInsideABatch(t *testing.T) {
	ctx := context.Background()
	config := newTestConfig(t)
	config.BatchSize = 64
	lake := openTestDataLake(t, config)
	for key := uint64(0); key < 64; key++ {
		require.NoError(t, lake.Put(ctx, key, bytes.Repeat(testValue(key), 50)))
	}
	require.NoError(t, lake.Close())
	iterator, err := openTestDataLakeReader(t, config).Iterator(ctx, 30)
	require.NoError(t, err)
	defer func() { require.NoError(t, iterator.Close()) }()
	for key := uint64(30); key < 64; key++ {
		ok, err := iterator.Next(ctx)
		require.NoError(t, err)
		require.True(t, ok)
		value, err := iterator.Value(ctx)
		require.NoError(t, err)
		require.Equal(t, bytes.Repeat(testValue(key), 50), value)
	}
}

func TestDataLakeGetReadsOnlyTheKeysValue(t *testing.T) {
	ctx := context.Background()
	config := newTestConfig(t)
	storeBucket := openTestStoreBucket(t, config)
	lake := openTestDataLake(t, config)
	putTestKeys(t, lake, 0, 3)
	require.NoError(t, lake.Close())

	// Corrupt the stored length of key 1's value, which a read streaming the batch file to a later key trips on.
	batch := BatchDescriptor{0, 3}
	stream, size, found, err := storeBucket.OpenBatch(ctx, batch, 0)
	require.NoError(t, err)
	require.True(t, found)
	file, err := io.ReadAll(stream)
	require.NoError(t, err)
	require.NoError(t, stream.Close())
	offset, length, err := locateIndexEntries(size, batch.Len(), 1)
	require.NoError(t, err)
	start, _, err := parseValueBounds(file[offset:offset+length], size, batch.Len(), 1)
	require.NoError(t, err)
	binary.BigEndian.PutUint64(file[start:], math.MaxUint32)
	writer, err := storeBucket.NewBatchWriter(ctx, batch)
	require.NoError(t, err)
	_, err = writer.Write(file)
	require.NoError(t, err)
	require.NoError(t, writer.Close())

	reader := openTestDataLakeReader(t, config)
	for _, key := range []uint64{0, 2, 3} {
		requireValue(t, reader, key, testValue(key))
	}
	_, _, err = reader.Get(ctx, 1)
	require.ErrorContains(t, err, "but the index gives it")
	iterator, err := reader.Iterator(ctx, 0)
	require.NoError(t, err)
	defer func() { require.NoError(t, iterator.Close()) }()
	ok, err := iterator.Next(ctx)
	require.NoError(t, err)
	require.True(t, ok)
	_, err = iterator.Next(ctx)
	require.ErrorContains(t, err, "larger than the limit", "a read streaming past the value trips on it")
}

// setUpRewrittenPartialBatch leaves the store with keys 0 to 5, the last two in a partial batch file of batch 4 to 7
// stored without compression. It returns that batch file's key in the bucket and the bytes of the rewrite of it the
// next writer commits: zstd compressed, holding keys 4 to 6, under the next nonce.
func setUpRewrittenPartialBatch(t *testing.T, config DataLakeConfig) (key string, rewritten []byte) {
	ctx := context.Background()
	storeBucket := openTestStoreBucket(t, config)
	key = storeBucket.batchFileKey(BatchDescriptor{4, 7})
	config.Compression = lakecommon.CompressionNone
	lake := openTestDataLake(t, config)
	putTestKeys(t, lake, 0, 5)
	require.NoError(t, lake.Close())
	original, err := storeBucket.bucket.ReadAll(ctx, key)
	require.NoError(t, err)
	metadata, found, err := storeBucket.ReadMetadata(ctx)
	require.NoError(t, err)
	require.True(t, found)

	config.Compression = lakecommon.CompressionZstd
	rewriter := openTestDataLake(t, config)
	putTestKeys(t, rewriter, 6, 6)
	require.NoError(t, rewriter.Close())
	rewritten, err = storeBucket.bucket.ReadAll(ctx, key)
	require.NoError(t, err)
	require.NotEqual(t, len(original), len(rewritten))

	require.NoError(t, storeBucket.bucket.WriteAll(ctx, key, original, nil))
	require.NoError(t, storeBucket.WriteMetadata(ctx, metadata))
	return key, rewritten
}

// replaceOnRead makes the provided faulty bucket replace the object at key with the provided bytes just before the
// read of it numbered read, counting from 1.
func replaceOnRead(faulty *faultyBucket, key string, read int64, replacement []byte) {
	var reads atomic.Int64
	faulty.SetHook(func(ctx context.Context, op string, objectKey string) error {
		if op == "read" && objectKey == key && reads.Add(1) == read {
			return faulty.inner.WriteAll(ctx, key, replacement, nil)
		}
		return nil
	})
}

func TestDataLakeGetSurvivesARewriteOfThePartialBatch(t *testing.T) {
	// A Get of a key in the batch the view ends inside reads the header, the index, the value and the header again.
	for _, read := range []int64{2, 3, 4} {
		t.Run(fmt.Sprintf("before read %d", read), func(t *testing.T) {
			faulty, config := newFaultyBucket(t)
			key, rewritten := setUpRewrittenPartialBatch(t, config)
			reader := openTestDataLakeReader(t, config)
			replaceOnRead(faulty, key, read, rewritten)
			requireValue(t, reader, 5, testValue(5))
		})
	}
}

func TestDataLakeGetOfAWholeBatchReadsItsHeaderOnce(t *testing.T) {
	faulty, config := newFaultyBucket(t)
	setUpRewrittenPartialBatch(t, config)
	reader := openTestDataLakeReader(t, config)
	wholeBatchKey := openTestStoreBucket(t, config).batchFileKey(BatchDescriptor{0, 3})
	var reads atomic.Int64
	faulty.SetHook(func(_ context.Context, op string, objectKey string) error {
		if op == "read" && objectKey == wholeBatchKey {
			reads.Add(1)
		}
		return nil
	})
	requireValue(t, reader, 1, testValue(1))
	require.Equal(t, int64(3), reads.Load(), "the header, the index and the value")
}

func TestDataLakeIteratorSurvivesARewriteOfThePartialBatch(t *testing.T) {
	ctx := context.Background()
	// An iterator starting inside the batch the view ends inside reads the header and the index, opens its read of
	// the values, then reads the header again.
	for _, read := range []int64{2, 3, 4} {
		t.Run(fmt.Sprintf("from key 5, before read %d", read), func(t *testing.T) {
			faulty, config := newFaultyBucket(t)
			key, rewritten := setUpRewrittenPartialBatch(t, config)
			reader := openTestDataLakeReader(t, config)
			replaceOnRead(faulty, key, read, rewritten)
			iterator, err := reader.Iterator(ctx, 5)
			require.NoError(t, err)
			require.Equal(t, []uint64{5}, iterateTestKeys(t, iterator))
		})
	}
	t.Run("from key 4, after its read opens", func(t *testing.T) {
		faulty, config := newFaultyBucket(t)
		key, rewritten := setUpRewrittenPartialBatch(t, config)
		reader := openTestDataLakeReader(t, config)
		// The read opened at the batch file's start stays on the version it opened.
		replaceOnRead(faulty, key, 2, rewritten)
		iterator, err := reader.Iterator(ctx, 4)
		require.NoError(t, err)
		require.Equal(t, []uint64{4, 5}, iterateTestKeys(t, iterator))
	})
}

func TestDataLakeGetChecksTheValueSizeBeforeReadingIt(t *testing.T) {
	ctx := context.Background()
	config := newTestConfig(t)
	config.Compression = lakecommon.CompressionNone
	lake := openTestDataLake(t, config)
	require.NoError(t, lake.Put(ctx, 0, bytes.Repeat([]byte{1}, 1000)))
	require.NoError(t, lake.Close())

	// The index gives the value more bytes than this reader's limit allows, as a corrupted index would.
	config.MaxValueSize = 100
	_, _, err := openTestDataLakeReader(t, config).Get(ctx, 0)
	require.ErrorContains(t, err, "the index gives its value")
	require.ErrorContains(t, err, "larger than the limit")
}

func TestDataLakeReadsCheckTheDecodedValueSize(t *testing.T) {
	ctx := context.Background()
	config := newTestConfig(t)
	lake := openTestDataLake(t, config)
	require.NoError(t, lake.Put(ctx, 0, bytes.Repeat([]byte{1}, 1000)))
	require.NoError(t, lake.Close())

	// The value compresses to fewer stored bytes than the limit allows, so only its decoded size exceeds it.
	config.MaxValueSize = 100
	reader := openTestDataLakeReader(t, config)
	_, _, err := reader.Get(ctx, 0)
	require.ErrorContains(t, err, "larger than the limit")
	iterator, err := reader.Iterator(ctx, 0)
	require.NoError(t, err)
	defer func() { require.NoError(t, iterator.Close()) }()
	_, err = iterator.Next(ctx)
	require.ErrorContains(t, err, "larger than the limit")
}

func TestDataLakeMetadataIsCapped(t *testing.T) {
	ctx := context.Background()
	config := newTestConfig(t)
	storeBucket := openTestStoreBucket(t, config)
	oversized := make([]byte, lakecommon.MaxMetadataObjectSize+1)
	require.ErrorContains(t, storeBucket.WriteMetadata(ctx, oversized), "more than the limit")

	err := storeBucket.bucket.WriteAll(ctx, storeBucket.prefix+lakecommon.MetadataObjectName, oversized, nil)
	require.NoError(t, err)
	_, _, err = OpenDataLakeReader(ctx, "store", config)
	require.ErrorContains(t, err, "more than the limit")
}
