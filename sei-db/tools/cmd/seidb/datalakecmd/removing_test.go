package datalakecmd

import (
	"context"
	"strconv"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/sei-protocol/sei-chain/sei-db/db_engine/cdkdatalake"
)

// requireObjectExists checks whether the object holding key exists in the store named storeName.
func requireObjectExists(
	t *testing.T,
	config cdkdatalake.DataLakeConfig,
	storeName string,
	key uint64,
	expected bool,
) {
	ctx := context.Background()
	lake, found, err := cdkdatalake.OpenReadOnlyDataLake(ctx, storeName, config)
	require.NoError(t, err)
	require.True(t, found)
	defer func() { require.NoError(t, lake.Close()) }()
	exists, err := lake.Has(ctx, key)
	require.NoError(t, err)
	require.Equal(t, expected, exists, "%s key %d", storeName, key)
}

func TestPruneBelowPrunesEveryDataType(t *testing.T) {
	config := newTestBucket(t)
	populateLake(t, config, 1, 21)

	stdout, _, err := runDataLakeCmd(t, testEnvironment(true), "prune-below", config.BucketURL, "5")
	require.NoError(t, err)
	require.Contains(t, stdout, "1..4")
	for _, storeName := range []string{"blocks", "app_qcs"} {
		requireStoreBounds(t, config, storeName, 5, 20)
		requireObjectExists(t, config, storeName, 4, false)
		requireObjectExists(t, config, storeName, 5, true)
	}
}

func TestPruneBelowRefusesABlockAboveAnyStoresHighest(t *testing.T) {
	config := newTestBucket(t)
	populateLake(t, config, 1, 21)
	env := testEnvironment(true)
	_, _, err := runDataLakeCmd(t, env, "rollback-raw", config.BucketURL, "app_qcs", "15")
	require.NoError(t, err)

	_, _, err = runDataLakeCmd(t, env, "prune-below", config.BucketURL, "17")
	require.Error(t, err)
	requireStoreBounds(t, config, "blocks", 1, 20)
	requireStoreBounds(t, config, "app_qcs", 1, 15)
}

func TestPruneBelowRawAtOrBelowTheFirstKeyDoesNothing(t *testing.T) {
	config := newTestBucket(t)
	populateLake(t, config, 3, 10)

	stdout, _, err := runDataLakeCmd(t, testEnvironment(true), "prune-below-raw", config.BucketURL, "blocks", "3")
	require.NoError(t, err)
	require.Contains(t, stdout, "nothing to prune")
	requireStoreBounds(t, config, "blocks", 3, 9)
}

func TestDeclinedPruneChangesNothing(t *testing.T) {
	config := newTestBucket(t)
	populateLake(t, config, 1, 10)

	stdout, _, err := runDataLakeCmd(t, testEnvironment(false), "prune-below-raw", config.BucketURL, "blocks", "5")
	require.NoError(t, err)
	require.Contains(t, stdout, "nothing was changed")
	requireStoreBounds(t, config, "blocks", 1, 9)
	requireObjectExists(t, config, "blocks", 1, true)
}

func TestRollbackRollsBackEveryDataType(t *testing.T) {
	config := newTestBucket(t)
	populateLake(t, config, 1, 21)

	stdout, _, err := runDataLakeCmd(t, testEnvironment(true), "rollback", config.BucketURL, "15")
	require.NoError(t, err)
	require.Contains(t, stdout, "16..20")
	for _, storeName := range []string{"blocks", "app_qcs"} {
		requireStoreBounds(t, config, storeName, 1, 15)
		requireObjectExists(t, config, storeName, 16, false)
		requireObjectExists(t, config, storeName, 15, true)
	}
}

func TestRollbackRawKeepsTheKey(t *testing.T) {
	config := newTestBucket(t)
	populateLake(t, config, 1, 21)

	_, _, err := runDataLakeCmd(t, testEnvironment(true), "rollback-raw", config.BucketURL, "blocks", "15")
	require.NoError(t, err)
	requireStoreBounds(t, config, "blocks", 1, 15)
	requireStoreBounds(t, config, "app_qcs", 1, 20)
}

func TestRollbackRawToTheHighestPossibleKeyRemovesNothing(t *testing.T) {
	config := newTestBucket(t)
	populateLake(t, config, 1, 10)

	stdout, _, err := runDataLakeCmd(t, testEnvironment(true),
		"rollback-raw", config.BucketURL, "blocks", strconv.FormatUint(^uint64(0), 10))
	require.NoError(t, err)
	require.Contains(t, stdout, "nothing to roll back")
	requireStoreBounds(t, config, "blocks", 1, 9)
}

func TestRollbackRawBelowTheFirstKeyEmptiesTheStore(t *testing.T) {
	config := newTestBucket(t)
	populateLake(t, config, 3, 10)

	stdout, _, err := runDataLakeCmd(t, testEnvironment(true), "rollback-raw", config.BucketURL, "blocks", "1")
	require.NoError(t, err)
	require.Contains(t, stdout, "empties the store")
	lake, found, err := cdkdatalake.OpenReadOnlyDataLake(context.Background(), "blocks", config)
	require.NoError(t, err)
	require.True(t, found)
	_, ok := lake.GetFirstKey()
	require.False(t, ok)
	require.NoError(t, lake.Close())
}

func TestWritingCommandsRefuseALiveWriter(t *testing.T) {
	ctx := context.Background()
	config := newTestBucket(t)
	populateLake(t, config, 1, 10)
	writer, err := cdkdatalake.NewCDKDataLake(ctx, "blocks", false, config)
	require.NoError(t, err)
	written := make(chan error, 1)
	go func() {
		time.Sleep(100 * time.Millisecond)
		if err := writer.Put(ctx, 10, []byte("value")); err != nil {
			written <- err
			return
		}
		written <- writer.Flush(ctx)
	}()
	env := testEnvironment(true)
	env.liveWriterCheckInterval = time.Second

	_, _, err = runDataLakeCmd(t, env, "prune-below-raw", config.BucketURL, "blocks", "5")
	require.ErrorContains(t, err, "something is writing it")
	require.NoError(t, <-written)
	require.NoError(t, writer.Close())
	requireStoreBounds(t, config, "blocks", 1, 10)
}
