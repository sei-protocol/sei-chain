package sparselake

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"gocloud.dev/gcerrors"
)

// newTestKeyDeleter returns a running deleter of the store named "store" in the bucket config names, closed when the
// test ends, along with that store's keys 1 through 5.
func newTestKeyDeleter(t *testing.T, config SparseDataLakeConfig) (*keyDeleter, *storeBucket) {
	storeBucket := openTestStoreBucket(t, config, "store")
	for key := uint64(1); key <= 5; key++ {
		putTestValueFile(t, storeBucket, key, testValue(key))
	}
	deleter := newKeyDeleter(storeBucket)
	t.Cleanup(deleter.Close)
	return deleter, storeBucket
}

func TestKeyDeleterDeletesTheKeysItIsHanded(t *testing.T) {
	deleter, storeBucket := newTestKeyDeleter(t, DefaultTestSparseDataLakeConfig(t.TempDir()))

	require.NoError(t, deleter.Drain([]uint64{1, 3, 5}))
	for key := uint64(1); key <= 5; key++ {
		requireValueFileExists(t, storeBucket, key, key%2 == 0)
	}
	_, found := deleter.LowestUndeleted()
	require.False(t, found)
}

func TestKeyDeleterTakesKeysOnlyWhileItHoldsNone(t *testing.T) {
	faulty, config := newFaultyBucket(t)
	deleter, storeBucket := newTestKeyDeleter(t, config)

	// Every delete blocks until released.
	release := make(chan struct{})
	faulty.SetHook(func(_ context.Context, op string, _ string) error {
		if op == "delete" {
			<-release
		}
		return nil
	})
	// The deletion goroutine may not yet be waiting for keys.
	require.Eventually(t, func() bool { return deleter.Offer([]uint64{2, 4}) }, 5*time.Second, time.Millisecond)
	lowest, found := deleter.LowestUndeleted()
	require.True(t, found)
	require.Equal(t, uint64(2), lowest, "the keys handed over are accounted for as soon as Offer() returns")
	require.False(t, deleter.Offer([]uint64{1}))

	close(release)
	require.NoError(t, deleter.Drain([]uint64{1}))
	for key := uint64(1); key <= 5; key++ {
		requireValueFileExists(t, storeBucket, key, key == 3 || key == 5)
	}
}

func TestKeyDeleterReportsFailures(t *testing.T) {
	faulty, config := newFaultyBucket(t)
	deleter, _ := newTestKeyDeleter(t, config)
	faulty.SetHook(func(_ context.Context, op string, _ string) error {
		if op == "delete" {
			return &injectedError{code: gcerrors.PermissionDenied}
		}
		return nil
	})

	require.Eventually(t, func() bool { return deleter.Offer([]uint64{1}) }, 5*time.Second, time.Millisecond)
	require.ErrorContains(t, <-deleter.Failure(), "PermissionDenied")
	lowest, found := deleter.LowestUndeleted()
	require.True(t, found)
	require.Equal(t, uint64(1), lowest)
}
