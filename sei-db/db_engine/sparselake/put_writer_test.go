package sparselake

import (
	"context"
	"errors"
	"testing"

	"github.com/stretchr/testify/require"
	"gocloud.dev/gcerrors"
)

// newTestPutWriter returns a running put writer of the store named "store" in the bucket config names. The caller must
// Close() it.
func newTestPutWriter(t *testing.T, config SparseDataLakeConfig) (*putWriter, *storeBucket) {
	metrics, err := newDataLakeMetrics(t.Name())
	require.NoError(t, err)
	storeBucket := openTestStoreBucket(t, config, "store")
	return newPutWriter(storeBucket, config, metrics), storeBucket
}

func TestPutWriterWritesValueFiles(t *testing.T) {
	writer, storeBucket := newTestPutWriter(t, DefaultTestSparseDataLakeConfig(t.TempDir()))
	defer writer.Close()

	for key := uint64(1); key <= 3; key++ {
		stream := newTestStream(testValue(key))
		require.NoError(t, writer.PutStream(key, stream).Wait())
		require.True(t, stream.closed)
	}
	for key := uint64(1); key <= 3; key++ {
		require.Equal(t, testValue(key), readTestValueFile(t, storeBucket, key))
	}
}

func TestPutWriterReportsBucketFailures(t *testing.T) {
	faulty, config := newFaultyBucket(t)
	faulty.SetHook(func(_ context.Context, op string, _ string) error {
		if op == "write" {
			return &injectedError{code: gcerrors.PermissionDenied}
		}
		return nil
	})
	writer, _ := newTestPutWriter(t, config)
	defer writer.Close()

	stream := newTestStream(testValue(1))
	require.ErrorContains(t, writer.PutStream(1, stream).Wait(), "PermissionDenied")
	require.True(t, stream.closed)
}

func TestPutWriterReportsStreamFailures(t *testing.T) {
	writer, storeBucket := newTestPutWriter(t, DefaultTestSparseDataLakeConfig(t.TempDir()))
	defer writer.Close()

	stream := newTestStream([]byte("value"))
	stream.readErr = errors.New("disk on fire")
	require.ErrorContains(t, writer.PutStream(1, stream).Wait(), "disk on fire")
	require.True(t, stream.closed)
	requireValueFileExists(t, storeBucket, 1, false)
}

func TestPutWriterCloseFailsTheUnfinishedPut(t *testing.T) {
	faulty, config := newFaultyBucket(t)
	faulty.SetHook(func(hookCtx context.Context, op string, _ string) error {
		if op == "write" {
			// Block the write until the writer is closed.
			<-hookCtx.Done()
			return hookCtx.Err()
		}
		return nil
	})
	writer, _ := newTestPutWriter(t, config)

	stream := newTestStream([]byte("value"))
	put := writer.PutStream(1, stream)
	_, done := put.Check()
	require.False(t, done)

	writer.Close()
	require.Error(t, put.Wait())
	require.True(t, stream.closed)
}
