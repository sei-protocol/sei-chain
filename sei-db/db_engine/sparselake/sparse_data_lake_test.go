package sparselake

import (
	"bytes"
	"context"
	"encoding/binary"
	"fmt"
	"io"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"gocloud.dev/blob"

	datalaketypes "github.com/sei-protocol/sei-chain/sei-db/datalake/types"
	"github.com/sei-protocol/sei-chain/sei-db/db_engine/seqlake/lakecommon"
)

// openTestDataLake opens a store with config, closed when the test ends.
func openTestDataLake(t *testing.T, storeName string, config SparseDataLakeConfig) *sparseDataLakeWriter {
	opened, err := NewSparseDataLakeWriter(context.Background(), storeName, config)
	require.NoError(t, err)
	lake := opened.(*sparseDataLakeWriter)
	t.Cleanup(func() { _ = lake.Close() })
	return lake
}

// openTestDataLakeReader opens the store with config for reading, closed when the test ends.
func openTestDataLakeReader(
	t *testing.T,
	storeName string,
	config SparseDataLakeConfig,
) datalaketypes.SparseDataLakeReader {
	lake, found, err := OpenSparseDataLakeReader(context.Background(), storeName, config)
	require.NoError(t, err)
	require.True(t, found)
	t.Cleanup(func() { require.NoError(t, lake.Close()) })
	return lake
}

// openTestStoreBucket opens a second handle on the bucket config names, for reading and writing a store's objects
// without going through the store. The handle is closed when the test ends.
func openTestStoreBucket(t *testing.T, config SparseDataLakeConfig, storeName string) *storeBucket {
	bucket, err := blob.OpenBucket(context.Background(), config.BucketURL)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, bucket.Close()) })
	return newStoreBucket(bucket, storeName)
}

// putTestObject writes the data object holding value at key, bypassing the store.
func putTestObject(t *testing.T, storeBucket *storeBucket, key uint64, value []byte) {
	stream, err := newDataObjectPutStream(newTestStream(value), DefaultSparseDataLakeConfig())
	require.NoError(t, err)
	_, _, err = storeBucket.PutStream(context.Background(), key, stream, false)
	require.NoError(t, err)
}

// testValue returns the value tests write at key.
func testValue(key uint64) []byte {
	return []byte(fmt.Sprintf("value-%d", key))
}

// putTestKeys writes testValue() at each key.
func putTestKeys(t *testing.T, lake datalaketypes.SparseDataLakeWriter, keys ...uint64) {
	for _, key := range keys {
		require.NoError(t, lake.Put(context.Background(), key, testValue(key)))
	}
}

// requireObjectExists checks whether the object holding key exists in the bucket, bypassing the store.
func requireObjectExists(t *testing.T, storeBucket *storeBucket, key uint64, expected bool) {
	exists, err := storeBucket.Has(context.Background(), key)
	require.NoError(t, err)
	require.Equal(t, expected, exists, "object for key %d", key)
}

// iterateTestKeys returns the keys an iterator from startKey visits, checking each value.
func iterateTestKeys(
	t *testing.T,
	reader datalaketypes.SparseDataLakeReader,
	startKey uint64,
	reverse bool,
) []uint64 {
	ctx := context.Background()
	iterator, err := reader.Iterator(ctx, startKey, reverse)
	require.NoError(t, err)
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
		require.Equal(t, testValue(iterator.Key()), value)
		keys = append(keys, iterator.Key())
	}
}

// deserializeTestMetadata reads and deserializes a store's metadata object, bypassing the store.
func deserializeTestMetadata(t *testing.T, storeBucket *storeBucket) *storeMetadata {
	data, found, err := storeBucket.ReadMetadata(context.Background())
	require.NoError(t, err)
	require.True(t, found)
	metadata, err := deserializeStoreMetadata(data)
	require.NoError(t, err)
	return metadata
}

// testStoreMetadata returns metadata with the given watermarks.
func testStoreMetadata(t *testing.T, scheduledDeletion uint64, deletion uint64, durable uint64) *storeMetadata {
	metadata := newStoreMetadata()
	require.NoError(t, metadata.SetWatermarks(scheduledDeletion, deletion, durable))
	return metadata
}

// readTestObject returns the value of the data object holding key, bypassing the store.
func readTestObject(t *testing.T, storeBucket *storeBucket, key uint64) []byte {
	object, ok, err := storeBucket.GetStream(context.Background(), key)
	require.NoError(t, err)
	require.True(t, ok)
	stream, err := openDataObjectGetStream(object, DefaultSparseDataLakeConfig())
	require.NoError(t, err)
	defer func() { require.NoError(t, stream.Close()) }()
	value, err := io.ReadAll(stream)
	require.NoError(t, err)
	return value
}

// testStream is a datalaketypes.DataLakeStream over bytes held in memory, which records its resets and closing.
type testStream struct {
	// The stream's content.
	data []byte

	// Reads the content from the current position.
	reader *bytes.Reader

	// If set, every read fails with it.
	readErr error

	// The number of calls to Reset().
	resets int

	// True once Close() has been called.
	closed bool
}

// newTestStream returns a stream over data.
func newTestStream(data []byte) *testStream {
	return &testStream{data: data, reader: bytes.NewReader(data)}
}

func (s *testStream) Read(p []byte) (int, error) {
	if s.readErr != nil {
		return 0, s.readErr
	}
	// io.Reader callers compare against io.EOF directly, so the reader's error must pass through unwrapped.
	return s.reader.Read(p)
}

func (s *testStream) Reset() error {
	s.resets++
	s.reader = bytes.NewReader(s.data)
	return nil
}

func (s *testStream) Close() error {
	s.closed = true
	return nil
}

func TestSparseDataLakePutGetRoundTrip(t *testing.T) {
	ctx := context.Background()
	config := DefaultTestSparseDataLakeConfig(t.TempDir())
	lake := openTestDataLake(t, "store", config)
	putTestKeys(t, lake, 3, 7, 100)
	require.NoError(t, lake.Close())
	reader := openTestDataLakeReader(t, "store", config)

	for _, key := range []uint64{3, 7, 100} {
		value, ok, err := reader.Get(ctx, key)
		require.NoError(t, err)
		require.True(t, ok)
		require.Equal(t, testValue(key), value)

		stream, ok, err := reader.GetStream(ctx, key)
		require.NoError(t, err)
		require.True(t, ok)
		streamed, err := io.ReadAll(stream)
		require.NoError(t, err)
		require.NoError(t, stream.Close())
		require.Equal(t, testValue(key), streamed)

		has, err := reader.Has(ctx, key)
		require.NoError(t, err)
		require.True(t, has)
	}
	_, ok, err := reader.Get(ctx, 4)
	require.NoError(t, err)
	require.False(t, ok, "a skipped key is absent")

	reopened := openTestDataLake(t, "store", config)
	require.Equal(t, uint64(101), reopened.GetDurableWatermark())
	reader = openTestDataLakeReader(t, "store", config)
	require.Equal(t, []uint64{3, 7, 100}, iterateTestKeys(t, reader, 0, false))
}

func TestSparseDataLakeStreamsLargeValues(t *testing.T) {
	ctx := context.Background()
	for _, compression := range testCompressions {
		config := DefaultTestSparseDataLakeConfig(t.TempDir())
		config.Compression = compression
		lake := openTestDataLake(t, "store", config)
		for i, value := range testValues() {
			require.NoError(t, lake.PutStream(ctx, uint64(i), newTestStream(value)))
		}
		require.NoError(t, lake.Close())
		reader := openTestDataLakeReader(t, "store", config)
		for i, value := range testValues() {
			stream, ok, err := reader.GetStream(ctx, uint64(i))
			require.NoError(t, err)
			require.True(t, ok)
			read, err := io.ReadAll(stream)
			require.NoError(t, err)
			require.NoError(t, stream.Close())
			require.True(t, bytes.Equal(value, read), "compression %d, value %d", compression, i)
		}
	}
}

func TestSparseDataLakeRequiresIncreasingKeys(t *testing.T) {
	ctx := context.Background()
	lake := openTestDataLake(t, "store", DefaultTestSparseDataLakeConfig(t.TempDir()))
	putTestKeys(t, lake, 10, 20)
	require.ErrorContains(t, lake.Put(ctx, 20, nil), "not above")
	require.ErrorContains(t, lake.Put(ctx, 15, nil), "not above")
	stream := newTestStream(nil)
	require.ErrorContains(t, lake.PutStream(ctx, 5, stream), "not above")
	require.True(t, stream.closed, "a rejected stream is closed")
	require.ErrorContains(t, lake.Put(ctx, ^uint64(0), nil), "not supported")
	putTestKeys(t, lake, 21)
}

func TestSparseDataLakeRefusesInvalidNamesAndDisabledConfigs(t *testing.T) {
	ctx := context.Background()
	config := DefaultTestSparseDataLakeConfig(t.TempDir())
	for _, name := range []string{"", "a/b", "a.b"} {
		_, err := NewSparseDataLakeWriter(ctx, name, config)
		require.ErrorContains(t, err, "invalid store name")
	}
	config.Enabled = false
	_, err := NewSparseDataLakeWriter(ctx, "store", config)
	require.ErrorContains(t, err, "disabled")
	require.ErrorContains(t, RollBackSparseDataLake(ctx, "store", config, 0), "disabled")
	_, _, err = OpenSparseDataLakeReader(ctx, "store", config)
	require.ErrorContains(t, err, "disabled")
}

func TestSparseDataLakeDeletesAndPrunes(t *testing.T) {
	ctx := context.Background()
	config := DefaultTestSparseDataLakeConfig(t.TempDir())
	lake := openTestDataLake(t, "store", config)
	storeBucket := openTestStoreBucket(t, config, "store")
	putTestKeys(t, lake, 1, 3, 5, 7, 9)

	require.ErrorContains(t, lake.Delete(ctx, 9), "highest key")
	require.NoError(t, lake.Delete(ctx, 5))
	require.NoError(t, lake.Delete(ctx, 4), "an absent key")
	require.NoError(t, lake.PruneBelow(ctx, 3))
	require.ErrorContains(t, lake.PruneBelow(ctx, 10), "highest key")
	require.NoError(t, lake.Close())

	for _, key := range []uint64{1, 5} {
		requireObjectExists(t, storeBucket, key, false)
	}
	for _, key := range []uint64{3, 7, 9} {
		requireObjectExists(t, storeBucket, key, true)
	}
	reopened := openTestDataLake(t, "store", config)
	first, ok := reopened.GetFirstKey()
	require.True(t, ok)
	require.Equal(t, uint64(3), first)
	require.Equal(t, uint64(3), reopened.GetDeletionWatermark())
	require.ErrorContains(t, reopened.Put(ctx, 5, nil), "not above")

	require.Equal(t, []uint64{3, 7, 9}, iterateTestKeys(t, openTestDataLakeReader(t, "store", config), 0, false))
}

func TestSparseDataLakeRunsOnePutAtATime(t *testing.T) {
	faulty, config := newFaultyBucket(t)
	lake := openTestDataLake(t, "store", config)
	putTestKeys(t, lake, 1)
	require.Eventually(t, func() bool { return lake.GetDurableWatermark() == 2 }, 5*time.Second, 5*time.Millisecond)

	// Every data object write blocks until released, counting how many run at once.
	var running atomic.Int64
	var mostRunning atomic.Int64
	release := make(chan struct{})
	faulty.SetHook(func(ctx context.Context, op string, key string) error {
		if op != "write" || strings.HasSuffix(key, lakecommon.MetadataObjectName) {
			return nil
		}
		now := running.Add(1)
		defer running.Add(-1)
		if now > mostRunning.Load() {
			mostRunning.Store(now)
		}
		<-release
		return nil
	})
	putTestKeys(t, lake, 2, 3, 4)
	require.Equal(t, uint64(2), lake.GetDurableWatermark(), "no put after the blocked one is durable")
	close(release)
	require.NoError(t, lake.Close())
	require.Equal(t, int64(1), mostRunning.Load())
	faulty.SetHook(nil)
	require.Equal(t, uint64(5), openTestDataLake(t, "store", config).GetDurableWatermark())
}

func TestSparseDataLakeReopenRecoversKeysByListing(t *testing.T) {
	ctx := context.Background()
	config := DefaultTestSparseDataLakeConfig(t.TempDir())
	lake := openTestDataLake(t, "store", config)
	putTestKeys(t, lake, 1, 2)
	require.NoError(t, lake.Close())

	// An object written before a crash that the metadata does not cover is still one of the store's keys.
	putTestObject(t, openTestStoreBucket(t, config, "store"), 50, testValue(50))
	reopened := openTestDataLake(t, "store", config)
	require.Equal(t, uint64(51), reopened.GetDurableWatermark())
	require.Equal(t, []uint64{1, 2, 50}, iterateTestKeys(t, openTestDataLakeReader(t, "store", config), 0, false))
	require.ErrorContains(t, reopened.Put(ctx, 49, nil), "not above")
}

func TestSparseDataLakeOpenFailsWithDataButNoMetadata(t *testing.T) {
	config := DefaultTestSparseDataLakeConfig(t.TempDir())
	putTestObject(t, openTestStoreBucket(t, config, "store"), 7, nil)
	_, err := NewSparseDataLakeWriter(context.Background(), "store", config)
	require.ErrorContains(t, err, "no metadata object")
}

func TestSparseDataLakeOpenFailsOnAnotherStoreKind(t *testing.T) {
	ctx := context.Background()
	config := DefaultTestSparseDataLakeConfig(t.TempDir())
	metadata := newStoreMetadata().Serialize()
	binary.BigEndian.PutUint32(metadata[4:8], 1)
	require.NoError(t, openTestStoreBucket(t, config, "store").WriteMetadata(ctx, metadata))
	_, err := NewSparseDataLakeWriter(ctx, "store", config)
	require.ErrorContains(t, err, "not of a sparse store")
}

func TestSparseDataLakeRollBack(t *testing.T) {
	ctx := context.Background()
	config := DefaultTestSparseDataLakeConfig(t.TempDir())
	lake := openTestDataLake(t, "store", config)
	putTestKeys(t, lake, 1, 5, 9, 13)
	require.NoError(t, lake.Close())

	require.NoError(t, RollBackSparseDataLake(ctx, "store", config, 9))
	storeBucket := openTestStoreBucket(t, config, "store")
	requireObjectExists(t, storeBucket, 9, false)
	requireObjectExists(t, storeBucket, 13, false)
	reopened := openTestDataLake(t, "store", config)
	require.Equal(t, []uint64{1, 5}, iterateTestKeys(t, openTestDataLakeReader(t, "store", config), 0, false))
	putTestKeys(t, reopened, 6)
}

func TestSparseDataLakeOpenFinishesAnInterruptedRollback(t *testing.T) {
	ctx := context.Background()
	config := DefaultTestSparseDataLakeConfig(t.TempDir())
	lake := openTestDataLake(t, "store", config)
	putTestKeys(t, lake, 1, 5, 9, 13)
	require.NoError(t, lake.Close())

	// A rollback that recorded itself and deleted only some of its keys before a crash.
	storeBucket := openTestStoreBucket(t, config, "store")
	metadata := deserializeTestMetadata(t, storeBucket)
	require.NoError(t, metadata.StartRollback(5))
	require.NoError(t, storeBucket.WriteMetadata(ctx, metadata.Serialize()))
	require.NoError(t, storeBucket.Delete(ctx, 13))

	reopened := openTestDataLake(t, "store", config)
	require.Equal(t, []uint64{1}, iterateTestKeys(t, openTestDataLakeReader(t, "store", config), 0, false))
	requireObjectExists(t, storeBucket, 9, false)
	require.Equal(t, uint64(2), reopened.GetDurableWatermark())
}

func TestSparseDataLakeIteratesInBothDirections(t *testing.T) {
	config := DefaultTestSparseDataLakeConfig(t.TempDir())
	lake := openTestDataLake(t, "store", config)
	putTestKeys(t, lake, 2, 4, 8, 16)
	require.NoError(t, lake.Close())
	reader := openTestDataLakeReader(t, "store", config)

	require.Equal(t, []uint64{2, 4, 8, 16}, iterateTestKeys(t, reader, 0, false))
	require.Equal(t, []uint64{8, 16}, iterateTestKeys(t, reader, 5, false))
	require.Equal(t, []uint64{4, 2}, iterateTestKeys(t, reader, 7, true))
	require.Equal(t, []uint64{16, 8, 4, 2}, iterateTestKeys(t, reader, ^uint64(0), true))
	require.Empty(t, iterateTestKeys(t, reader, 1, true))
}

func TestSparseDataLakeReaderViewIsFixedAtOpen(t *testing.T) {
	ctx := context.Background()
	config := DefaultTestSparseDataLakeConfig(t.TempDir())
	_, found, err := OpenSparseDataLakeReader(ctx, "store", config)
	require.NoError(t, err)
	require.False(t, found)

	lake := openTestDataLake(t, "store", config)
	putTestKeys(t, lake, 1, 2, 3)
	require.NoError(t, lake.Close())
	reader := openTestDataLakeReader(t, "store", config)
	reopened := openTestDataLake(t, "store", config)
	putTestKeys(t, reopened, 4)
	require.NoError(t, reopened.Delete(ctx, 1))
	require.NoError(t, reopened.Close())

	first, ok := reader.GetFirstKey()
	require.True(t, ok)
	require.Equal(t, uint64(1), first)
	highest, ok := reader.GetHighestKey()
	require.True(t, ok)
	require.Equal(t, uint64(3), highest)
	_, ok, err = reader.Get(ctx, 4)
	require.NoError(t, err)
	require.False(t, ok, "a key put after the lake opened is outside its view")
	_, ok, err = reader.Get(ctx, 1)
	require.NoError(t, err)
	require.False(t, ok, "a key deleted after the lake opened is absent")
	require.Equal(t, []uint64{2, 3}, iterateTestKeys(t, reader, 2, false))
}

func TestSparseDataLakeReaderLeavesOutPrunedAndRolledBackKeys(t *testing.T) {
	ctx := context.Background()
	config := DefaultTestSparseDataLakeConfig(t.TempDir())
	lake := openTestDataLake(t, "store", config)
	putTestKeys(t, lake, 1, 5, 9, 13)
	require.NoError(t, lake.PruneBelow(ctx, 5))
	require.NoError(t, lake.Close())

	// A pruned key whose object remains, and a rollback that recorded itself before deleting any key.
	storeBucket := openTestStoreBucket(t, config, "store")
	putTestObject(t, storeBucket, 2, testValue(2))
	metadata := deserializeTestMetadata(t, storeBucket)
	require.NoError(t, metadata.StartRollback(9))
	require.NoError(t, storeBucket.WriteMetadata(ctx, metadata.Serialize()))

	reader := openTestDataLakeReader(t, "store", config)
	require.Equal(t, []uint64{5}, iterateTestKeys(t, reader, 0, false))
	has, err := reader.Has(ctx, 9)
	require.NoError(t, err)
	require.False(t, has)
	requireObjectExists(t, storeBucket, 9, true)
}

func TestSparseDataLakeReportsItsKeys(t *testing.T) {
	ctx := context.Background()
	faulty, config := newFaultyBucket(t)
	lake := openTestDataLake(t, "store", config)
	keys, err := lake.GetKeys(ctx)
	require.NoError(t, err)
	require.Empty(t, keys)

	putTestKeys(t, lake, 1, 3, 5, 7, 9)
	require.NoError(t, lake.Delete(ctx, 5))
	require.NoError(t, lake.PruneBelow(ctx, 3))
	require.Eventually(t, func() bool {
		return lake.GetDurableWatermark() == 10
	}, 5*time.Second, 5*time.Millisecond)

	// Every data object write blocks until released, so the next put is accepted without being durable.
	release := make(chan struct{})
	faulty.SetHook(func(_ context.Context, op string, key string) error {
		if op == "write" && !strings.HasSuffix(key, lakecommon.MetadataObjectName) {
			<-release
		}
		return nil
	})
	putTestKeys(t, lake, 11)
	keys, err = lake.GetKeys(ctx)
	require.NoError(t, err)
	require.Equal(t, []uint64{3, 7, 9, 11}, keys)
	close(release)
	require.NoError(t, lake.Close())

	require.Equal(t, []uint64{3, 7, 9, 11}, openTestDataLakeReader(t, "store", config).GetKeys())
}

func TestSparseDataLakeValueSizeLimit(t *testing.T) {
	ctx := context.Background()
	config := DefaultTestSparseDataLakeConfig(t.TempDir())
	config.MaxValueSize = 100
	lake := openTestDataLake(t, "store", config)

	require.ErrorContains(t, lake.Put(ctx, 1, make([]byte, 101)), "larger than the limit")
	require.NoError(t, lake.Put(ctx, 1, make([]byte, 100)))

	// A stream's size is known only as it is read, so a stream above the limit fails the store.
	require.NoError(t, lake.PutStream(ctx, 2, newTestStream(make([]byte, 101))))
	require.ErrorContains(t, lake.Close(), "larger than the limit")
}
