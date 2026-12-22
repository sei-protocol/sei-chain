package sparselake

import (
	"context"
	"math"
	"strings"
	"testing"

	"github.com/sei-protocol/sei-chain/sei-db/db_engine/seqlake/lakecommon"
	"github.com/stretchr/testify/require"
	"gocloud.dev/blob"
	"gocloud.dev/blob/memblob"
)

// listTestKeys lists every key in a store's part of a bucket, page by page.
func listTestKeys(t *testing.T, storeBucket *storeBucket) []uint64 {
	var keys []uint64
	pageToken := blob.FirstPageToken
	for len(pageToken) > 0 {
		names, nextPageToken, err := storeBucket.ListPage(context.Background(), pageToken)
		require.NoError(t, err)
		for _, name := range names {
			key, err := parseObjectName(name)
			require.NoError(t, err)
			keys = append(keys, key)
		}
		pageToken = nextPageToken
	}
	return keys
}

func TestStoreBucketListsKeysFromLowestToHighest(t *testing.T) {
	ctx := context.Background()
	bucket := memblob.OpenBucket(nil)
	defer func() { require.NoError(t, bucket.Close()) }()
	storeBucket := newStoreBucket(bucket, "store")

	keys := []uint64{9, 0, 10, 12345, math.MaxUint64 - 1, 1}
	for _, key := range keys {
		putTestObject(t, storeBucket, key, []byte{byte(key)})
	}
	require.NoError(t, storeBucket.WriteMetadata(ctx, newStoreMetadata().Serialize()))

	require.Equal(t, []uint64{0, 1, 9, 10, 12345, math.MaxUint64 - 1}, listTestKeys(t, storeBucket))
}

func TestStoreBucketPutStreamReturnsObjectSize(t *testing.T) {
	ctx := context.Background()
	bucket := memblob.OpenBucket(nil)
	defer func() { require.NoError(t, bucket.Close()) }()
	storeBucket := newStoreBucket(bucket, "store")

	value := []byte(strings.Repeat("snapshot", 1000))
	stream, err := newDataObjectPutStream(newTestStream(value), testCompressionConfig(lakecommon.CompressionNone))
	require.NoError(t, err)
	written, streamFailed, err := storeBucket.PutStream(ctx, 1, stream, false)
	require.NoError(t, err)
	require.False(t, streamFailed)
	require.Equal(t, int64(DataObjectHeaderSize+len(value)), written)

	attributes, err := bucket.Attributes(ctx, storeBucket.dataObjectKey(1))
	require.NoError(t, err)
	require.Equal(t, attributes.Size, written)
}

func TestStoreBucketAreIsolatedByStoreName(t *testing.T) {
	bucket := memblob.OpenBucket(nil)
	defer func() { require.NoError(t, bucket.Close()) }()
	first := newStoreBucket(bucket, "a")
	second := newStoreBucket(bucket, "ab")
	putTestObject(t, first, 1, []byte("a"))
	putTestObject(t, second, 2, []byte("ab"))

	require.Equal(t, []uint64{1}, listTestKeys(t, first))
}

func TestParseObjectNameRejectsMalformedNames(t *testing.T) {
	malformed := []string{"", "123", "1844674407370955161x", "184467440737095516150", "99999999999999999999"}
	for _, name := range malformed {
		_, err := parseObjectName(name)
		require.Error(t, err, name)
	}
	key, err := parseObjectName("00000000000000000001")
	require.NoError(t, err)
	require.Equal(t, uint64(1), key)
}
