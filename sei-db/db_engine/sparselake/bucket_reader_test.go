package sparselake

import (
	"context"
	"testing"
	"time"

	"github.com/sei-protocol/sei-chain/sei-db/db_engine/seqlake/lakecommon"
	"github.com/stretchr/testify/require"
	"gocloud.dev/gcerrors"
)

func TestBucketReaderRetriesTransientFailures(t *testing.T) {
	ctx := context.Background()
	faulty, config := newFaultyBucket(t)
	storeBucket := openTestStoreBucket(t, config, "store")
	putTestObject(t, storeBucket, 1, testValue(1))

	failures := 0
	faulty.SetHook(func(_ context.Context, op string, _ string) error {
		if op == "read" && failures < 3 {
			failures++
			return &injectedError{code: gcerrors.Unknown}
		}
		return nil
	})
	config.ReaderCount = 1
	reader := newBucketReader(ctx, storeBucket, config)
	defer reader.Close()

	value, found, err := reader.Get(ctx, 1).Value(ctx)
	require.NoError(t, err)
	require.True(t, found)
	require.Equal(t, testValue(1), value)
	require.Equal(t, 3, failures)
}

func TestBucketReaderGetStreamReturnsWhenItsContextEnds(t *testing.T) {
	ctx := context.Background()
	faulty, config := newFaultyBucket(t)
	storeBucket := openTestStoreBucket(t, config, "store")
	putTestObject(t, storeBucket, 1, testValue(1))

	faulty.SetHook(func(hookCtx context.Context, op string, _ string) error {
		if op == "read" {
			<-hookCtx.Done()
			return hookCtx.Err()
		}
		return nil
	})
	reader := newBucketReader(ctx, storeBucket, config)
	defer reader.Close()

	readCtx, cancel := context.WithTimeout(ctx, 10*time.Millisecond)
	defer cancel()
	_, _, err := reader.GetStream(readCtx, 1)
	require.ErrorIs(t, err, context.DeadlineExceeded)
}

func TestBucketReaderListKeysRetriesTransientFailures(t *testing.T) {
	ctx := context.Background()
	faulty, config := newFaultyBucket(t)
	storeBucket := openTestStoreBucket(t, config, "store")
	keyCount := uint64(2*lakecommon.ListPageSize + lakecommon.ListPageSize/2)
	expected := make([]uint64, 0, keyCount)
	for key := uint64(1); key <= keyCount; key++ {
		putTestObject(t, storeBucket, key, nil)
		expected = append(expected, key)
	}

	lists := 0
	failures := 0
	faulty.SetHook(func(_ context.Context, op string, _ string) error {
		if op != "list" {
			return nil
		}
		lists++
		if lists == 2 {
			// Fail the listing of the second page once.
			failures++
			return &injectedError{code: gcerrors.Unknown}
		}
		return nil
	})
	reader := newBucketReader(ctx, storeBucket, config)
	defer reader.Close()

	keys, err := reader.ListKeys(ctx)
	require.NoError(t, err)
	require.Equal(t, expected, keys)
	require.Equal(t, 1, failures)
}

func TestBucketReaderListKeysReportsPermanentFailures(t *testing.T) {
	ctx := context.Background()
	faulty, config := newFaultyBucket(t)
	storeBucket := openTestStoreBucket(t, config, "store")
	putTestObject(t, storeBucket, 1, nil)
	faulty.SetHook(func(_ context.Context, op string, _ string) error {
		if op == "list" {
			return &injectedError{code: gcerrors.PermissionDenied}
		}
		return nil
	})
	reader := newBucketReader(ctx, storeBucket, config)
	defer reader.Close()

	_, err := reader.ListKeys(ctx)
	require.ErrorContains(t, err, "PermissionDenied")
	require.ErrorContains(t, err, "key listing failed after 0 retries")
}
