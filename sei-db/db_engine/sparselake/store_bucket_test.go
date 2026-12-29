package sparselake

import (
	"context"
	"math"
	"strings"
	"testing"

	"github.com/sei-protocol/sei-chain/sei-db/db_engine/seqlake/lakecommon"
	"github.com/stretchr/testify/require"
	"gocloud.dev/blob/memblob"
)

// listTestKeys lists every key in a store's part of a bucket.
func listTestKeys(t *testing.T, storeBucket *storeBucket) []uint64 {
	keys, err := storeBucket.ListKeys(context.Background())
	require.NoError(t, err)
	return keys
}

func TestStoreBucketListsKeysFromLowestToHighest(t *testing.T) {
	ctx := context.Background()
	bucket := memblob.OpenBucket(nil)
	defer func() { require.NoError(t, bucket.Close()) }()
	storeBucket := newStoreBucket(bucket, "store")

	keys := []uint64{9, 0, 10, 12345, math.MaxUint64 - 1, 1}
	for _, key := range keys {
		putTestValueFile(t, storeBucket, key, []byte{byte(key)})
	}
	require.NoError(t, storeBucket.WriteMetadata(ctx, newStoreMetadata().Serialize()))

	require.Equal(t, []uint64{0, 1, 9, 10, 12345, math.MaxUint64 - 1}, listTestKeys(t, storeBucket))
}

func TestStoreBucketPutStreamReturnsValueFileSize(t *testing.T) {
	ctx := context.Background()
	bucket := memblob.OpenBucket(nil)
	defer func() { require.NoError(t, bucket.Close()) }()
	storeBucket := newStoreBucket(bucket, "store")

	value := []byte(strings.Repeat("snapshot", 1000))
	stream, err := newValueFilePutStream(newTestStream(value), testCompressionConfig(lakecommon.CompressionNone))
	require.NoError(t, err)
	size, err := storeBucket.PutStream(ctx, 1, stream)
	require.NoError(t, err)
	require.Equal(t, int64(ValueFileHeaderSize+len(value)), size)

	attributes, err := bucket.Attributes(ctx, storeBucket.valueFileKey(1))
	require.NoError(t, err)
	require.Equal(t, attributes.Size, size)
}

func TestStoreBucketListsKeysAcrossPages(t *testing.T) {
	bucket := memblob.OpenBucket(nil)
	defer func() { require.NoError(t, bucket.Close()) }()
	storeBucket := newStoreBucket(bucket, "store")
	keyCount := uint64(2*lakecommon.ListPageSize + lakecommon.ListPageSize/2)
	expected := make([]uint64, 0, keyCount)
	for key := uint64(1); key <= keyCount; key++ {
		putTestValueFile(t, storeBucket, key, nil)
		expected = append(expected, key)
	}

	require.Equal(t, expected, listTestKeys(t, storeBucket))
}

func TestStoreBucketAreIsolatedByStoreName(t *testing.T) {
	bucket := memblob.OpenBucket(nil)
	defer func() { require.NoError(t, bucket.Close()) }()
	first := newStoreBucket(bucket, "a")
	second := newStoreBucket(bucket, "ab")
	putTestValueFile(t, first, 1, []byte("a"))
	putTestValueFile(t, second, 2, []byte("ab"))

	require.Equal(t, []uint64{1}, listTestKeys(t, first))
}

func TestParseValueFileNameRejectsMalformedNames(t *testing.T) {
	malformed := []string{"", "123", "1844674407370955161x", "184467440737095516150", "99999999999999999999"}
	for _, name := range malformed {
		_, err := parseValueFileName(name)
		require.Error(t, err, name)
	}
	key, err := parseValueFileName("00000000000000000001")
	require.NoError(t, err)
	require.Equal(t, uint64(1), key)
}
