package cdkdatalake

import (
	"context"
	"io/fs"
	"math"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
	"gocloud.dev/blob"

	datalaketypes "github.com/sei-protocol/sei-chain/sei-db/datalake/types"
)

// openTestReadOnlyDataLake opens a store for reading, closed when the test ends. The store must exist.
func openTestReadOnlyDataLake(t *testing.T, storeName string, config DataLakeConfig) *ReadOnlyDataLake {
	lake, found, err := OpenReadOnlyDataLake(context.Background(), storeName, config)
	require.NoError(t, err)
	require.True(t, found)
	t.Cleanup(func() { require.NoError(t, lake.Close()) })
	return lake
}

// iteratedKeys returns every key iterator visits, in order, and closes it.
func iteratedKeys(t *testing.T, iterator datalaketypes.DataLakeIterator) []uint64 {
	var keys []uint64
	for {
		ok, err := iterator.Next(context.Background())
		require.NoError(t, err)
		if !ok {
			break
		}
		keys = append(keys, iterator.Key())
	}
	require.NoError(t, iterator.Close())
	return keys
}

// bucketContents returns the content of every file under dir, keyed by path.
func bucketContents(t *testing.T, dir string) map[string][]byte {
	contents := map[string][]byte{}
	err := filepath.WalkDir(dir, func(path string, entry fs.DirEntry, err error) error {
		if err != nil || entry.IsDir() {
			return err
		}
		data, err := os.ReadFile(path) //nolint:gosec // path is under the test's own temp dir.
		if err != nil {
			return err
		}
		contents[path] = data
		return nil
	})
	require.NoError(t, err)
	return contents
}

func TestReadOnlyDataLakeReportsTheStoreItsMetadataRecords(t *testing.T) {
	ctx := context.Background()
	config := DefaultTestDataLakeConfig(t.TempDir())
	writer := openTestDataLake(t, "store", false, config)
	putTestKeys(t, writer, keyRange(10, 19)...)
	require.NoError(t, writer.Flush(ctx))

	lake := openTestReadOnlyDataLake(t, "store", config)
	first, ok := lake.GetFirstKey()
	require.True(t, ok)
	require.Equal(t, uint64(10), first)
	highest, ok := lake.GetHighestKey()
	require.True(t, ok)
	require.Equal(t, uint64(19), highest)
	require.False(t, lake.GapsAllowed())

	exists, err := lake.Has(ctx, 15)
	require.NoError(t, err)
	require.True(t, exists)

	iterator, err := lake.Iterator(ctx, 0, true, false)
	require.NoError(t, err)
	for key := uint64(10); key <= 19; key++ {
		ok, err := iterator.Next(ctx)
		require.NoError(t, err)
		require.True(t, ok)
		require.Equal(t, key, iterator.Key())
		value, err := iterator.Value(ctx)
		require.NoError(t, err)
		require.Equal(t, testValue(key), value)
	}
	ok, err = iterator.Next(ctx)
	require.NoError(t, err)
	require.False(t, ok)
	require.NoError(t, iterator.Close())
}

func TestReadOnlyDataLakeOfAStoreWithoutMetadataIsNotFound(t *testing.T) {
	config := DefaultTestDataLakeConfig(t.TempDir())
	lake, found, err := OpenReadOnlyDataLake(context.Background(), "store", config)
	require.NoError(t, err)
	require.False(t, found)
	require.Nil(t, lake)
}

func TestReadOnlyDataLakeRejectsInvalidStoreNames(t *testing.T) {
	config := DefaultTestDataLakeConfig(t.TempDir())
	_, _, err := OpenReadOnlyDataLake(context.Background(), "bad/name", config)
	require.Error(t, err)
}

func TestReadOnlyDataLakeIteratesTheKeysTheWriterIterates(t *testing.T) {
	ctx := context.Background()
	for _, allowGaps := range []bool{false, true} {
		config := DefaultTestDataLakeConfig(t.TempDir())
		writer := openTestDataLake(t, "store", allowGaps, config)
		if allowGaps {
			putTestKeys(t, writer, 3, 7, 8, 20, 21, 40)
			require.NoError(t, writer.Delete(ctx, 8))
			require.NoError(t, writer.PruneBelow(ctx, 7))
		} else {
			putTestKeys(t, writer, keyRange(3, 40)...)
			require.NoError(t, writer.PruneBelow(ctx, 7))
		}
		require.NoError(t, writer.Flush(ctx))

		lake := openTestReadOnlyDataLake(t, "store", config)
		require.Equal(t, allowGaps, lake.GapsAllowed())
		writerFirst, writerOK := writer.GetFirstKey()
		first, ok := lake.GetFirstKey()
		require.Equal(t, writerOK, ok)
		require.Equal(t, writerFirst, first)
		highest, ok := lake.GetHighestKey()
		require.True(t, ok)
		require.Equal(t, uint64(40), highest)

		for _, startKey := range []uint64{0, 7, 8, 9, 25, 40, 41, math.MaxUint64} {
			for _, reverse := range []bool{false, true} {
				expectedIterator, err := writer.Iterator(ctx, startKey, false, reverse)
				require.NoError(t, err)
				expected := iteratedKeys(t, expectedIterator)
				iterator, err := lake.Iterator(ctx, startKey, false, reverse)
				require.NoError(t, err)
				require.Equal(t, expected, iteratedKeys(t, iterator),
					"allowGaps %t, start %d, reverse %t", allowGaps, startKey, reverse)
			}
		}
	}
}

func TestReadOnlyDataLakeTreatsObjectsAboveTheDurableWatermarkAsAbsent(t *testing.T) {
	ctx := context.Background()
	config := DefaultTestDataLakeConfig(t.TempDir())
	writer, err := newCDKDataLake(ctx, "store", false, config)
	require.NoError(t, err)
	putTestKeys(t, writer, keyRange(0, 9)...)
	require.NoError(t, writer.Close())
	storeBucket := openTestStoreBucket(t, config, "store")
	require.NoError(t, storeBucket.Put(ctx, 10, testValue(10)))
	require.NoError(t, storeBucket.Put(ctx, 12, testValue(12)))

	lake := openTestReadOnlyDataLake(t, "store", config)
	highest, ok := lake.GetHighestKey()
	require.True(t, ok)
	require.Equal(t, uint64(9), highest)
	iterator, err := lake.Iterator(ctx, 0, false, false)
	require.NoError(t, err)
	require.Equal(t, keyRange(0, 9), iteratedKeys(t, iterator))
}

func TestReadOnlyDataLakeHonorsAPendingRollback(t *testing.T) {
	ctx := context.Background()
	config := DefaultTestDataLakeConfig(t.TempDir())
	writer, err := newCDKDataLake(ctx, "store", false, config)
	require.NoError(t, err)
	putTestKeys(t, writer, keyRange(0, 9)...)
	require.NoError(t, writer.Close())
	storeBucket := openTestStoreBucket(t, config, "store")
	metadata := readMetadata(t, storeBucket)
	require.NoError(t, metadata.StartRollback(5))
	require.NoError(t, storeBucket.WriteMetadata(ctx, metadata.Serialize()))

	lake := openTestReadOnlyDataLake(t, "store", config)
	highest, ok := lake.GetHighestKey()
	require.True(t, ok)
	require.Equal(t, uint64(4), highest)
	iterator, err := lake.Iterator(ctx, 0, false, false)
	require.NoError(t, err)
	require.Equal(t, keyRange(0, 4), iteratedKeys(t, iterator))
}

func TestReadOnlyDataLakeHasReportsAnObjectDeletedByHand(t *testing.T) {
	ctx := context.Background()
	config := DefaultTestDataLakeConfig(t.TempDir())
	writer, err := newCDKDataLake(ctx, "store", false, config)
	require.NoError(t, err)
	putTestKeys(t, writer, keyRange(0, 9)...)
	require.NoError(t, writer.Close())
	storeBucket := openTestStoreBucket(t, config, "store")
	require.NoError(t, storeBucket.Delete(ctx, 5))

	lake := openTestReadOnlyDataLake(t, "store", config)
	exists, err := lake.Has(ctx, 5)
	require.NoError(t, err)
	require.False(t, exists)
	exists, err = lake.Has(ctx, 6)
	require.NoError(t, err)
	require.True(t, exists)
	iterator, err := lake.Iterator(ctx, 0, false, false)
	require.NoError(t, err)
	require.Equal(t, keyRange(0, 9), iteratedKeys(t, iterator))
}

func TestReadOnlyDataLakeNeverWrites(t *testing.T) {
	ctx := context.Background()
	for _, allowGaps := range []bool{false, true} {
		dir := t.TempDir()
		config := DefaultTestDataLakeConfig(dir)
		writer, err := newCDKDataLake(ctx, "store", allowGaps, config)
		require.NoError(t, err)
		putTestKeys(t, writer, keyRange(0, 9)...)
		require.NoError(t, writer.Close())
		storeBucket := openTestStoreBucket(t, config, "store")
		require.NoError(t, storeBucket.Put(ctx, 11, testValue(11)))
		metadata := readMetadata(t, storeBucket)
		require.NoError(t, metadata.StartRollback(5))
		require.NoError(t, storeBucket.WriteMetadata(ctx, metadata.Serialize()))
		before := bucketContents(t, dir)

		lake, found, err := OpenReadOnlyDataLake(ctx, "store", config)
		require.NoError(t, err)
		require.True(t, found)
		lake.GetFirstKey()
		lake.GetHighestKey()
		_, err = lake.Has(ctx, 3)
		require.NoError(t, err)
		iterator, err := lake.Iterator(ctx, 0, true, false)
		require.NoError(t, err)
		iteratedKeys(t, iterator)
		require.NoError(t, lake.Close())
		_, err = ListStores(ctx, config)
		require.NoError(t, err)

		require.Equal(t, before, bucketContents(t, dir), "allowGaps %t", allowGaps)
	}
}

func TestListStoresListsTheStoresWithMetadata(t *testing.T) {
	ctx := context.Background()
	config := DefaultTestDataLakeConfig(t.TempDir())
	for _, name := range []string{"b_store", "a-store"} {
		writer, err := newCDKDataLake(ctx, name, false, config)
		require.NoError(t, err)
		putTestKeys(t, writer, 1)
		require.NoError(t, writer.Close())
	}
	neverWritten, err := newCDKDataLake(ctx, "never_written", false, config)
	require.NoError(t, err)
	require.NoError(t, neverWritten.Close())
	bucket, err := blob.OpenBucket(ctx, config.BucketURL)
	require.NoError(t, err)
	defer func() { require.NoError(t, bucket.Close()) }()
	require.NoError(t, bucket.WriteAll(ctx, "bad.name/metadata", []byte("x"), nil))
	require.NoError(t, bucket.WriteAll(ctx, "no_metadata/00000000000000000001", []byte("x"), nil))
	require.NoError(t, bucket.WriteAll(ctx, "root_object", []byte("x"), nil))

	stores, err := ListStores(ctx, config)
	require.NoError(t, err)
	require.Equal(t, []string{"a-store", "b_store"}, stores)
}

func TestListStoresOfAnEmptyBucket(t *testing.T) {
	stores, err := ListStores(context.Background(), DefaultTestDataLakeConfig(t.TempDir()))
	require.NoError(t, err)
	require.Empty(t, stores)
}

func TestObjectNameInvertsTheKey(t *testing.T) {
	require.Equal(t, "18446744073709551615", ObjectName(0))
	require.Equal(t, "18446744073708017385", ObjectName(1534230))
	require.Equal(t, "00000000000000000001", ObjectName(math.MaxUint64-1))
	for _, key := range []uint64{0, 9, 10, 99, 100, 1534230, math.MaxUint64 - 1} {
		key2, err := ParseObjectName(ObjectName(key))
		require.NoError(t, err)
		require.Equal(t, key, key2)
		require.Equal(t, "store/"+ObjectName(key), newStoreBucket(nil, "store").dataObjectKey(key))
	}
	_, err := ParseObjectName("1534230")
	require.Error(t, err)
	_, err = ParseObjectName("metadata")
	require.Error(t, err)
}
