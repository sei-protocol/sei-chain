package datalakecmd

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/sei-protocol/sei-chain/sei-db/db_engine/cdkdatalake"
)

// writeRawStore writes keys to a new store named storeName, with any value.
func writeRawStore(
	t *testing.T,
	config cdkdatalake.DataLakeConfig,
	storeName string,
	allowGaps bool,
	keys ...uint64,
) {
	ctx := context.Background()
	lake, err := cdkdatalake.NewCDKDataLake(ctx, storeName, allowGaps, config)
	require.NoError(t, err)
	for _, key := range keys {
		require.NoError(t, lake.Put(ctx, key, []byte("value")))
	}
	require.NoError(t, lake.Close())
}

func TestShowRangeShowsEveryDataType(t *testing.T) {
	config := newTestBucket(t)
	populateLake(t, config, 1, 10)

	stdout, _, err := runDataLakeCmd(t, testEnvironment(false), "show-range", config.BucketURL)
	require.NoError(t, err)
	require.Regexp(t, `blocks\s+1\s+9\n`, stdout)
	require.Regexp(t, `app-qcs\s+1\s+9\n`, stdout)
	require.Contains(t, stdout, "every type holds blocks 1..9")
}

func TestShowRangeReportsADataTypeWithNoStore(t *testing.T) {
	config := newTestBucket(t)
	writeRawStore(t, config, "blocks", false, 1, 2, 3)

	stdout, _, err := runDataLakeCmd(t, testEnvironment(false), "show-range", config.BucketURL)
	require.NoError(t, err)
	require.Regexp(t, `blocks\s+1\s+3\n`, stdout)
	require.Regexp(t, `app-qcs\s+no store\n`, stdout)
	require.Contains(t, stdout, "no block is held by every type")
}

func TestShowRangeRawShowsOneStore(t *testing.T) {
	config := newTestBucket(t)
	writeRawStore(t, config, "sparse", true, 4, 9, 30)

	stdout, _, err := runDataLakeCmd(t, testEnvironment(false), "show-range-raw", config.BucketURL, "sparse")
	require.NoError(t, err)
	require.Regexp(t, `allows gaps\s+yes\n`, stdout)
	require.Regexp(t, `first\s+4\n`, stdout)
	require.Regexp(t, `last\s+30\n`, stdout)

	_, _, err = runDataLakeCmd(t, testEnvironment(false), "show-range-raw", config.BucketURL, "missing")
	require.Error(t, err)
}

func TestLsStoresListsTheStores(t *testing.T) {
	config := newTestBucket(t)
	populateLake(t, config, 1, 3)

	stdout, _, err := runDataLakeCmd(t, testEnvironment(false), "ls-stores", config.BucketURL)
	require.NoError(t, err)
	require.Equal(t, "app_qcs\nblocks\n", stdout)
}

func TestLsKeysRawListsKeys(t *testing.T) {
	config := newTestBucket(t)
	writeRawStore(t, config, "sparse", true, 4, 9, 30, 31)
	env := testEnvironment(false)

	stdout, stderr, err := runDataLakeCmd(t, env, "ls-keys-raw", config.BucketURL, "sparse")
	require.NoError(t, err)
	require.Equal(t, "4\n9\n30\n31\n", stdout)
	require.Contains(t, stderr, "listing complete")

	stdout, _, err = runDataLakeCmd(t, env, "ls-keys-raw", config.BucketURL, "sparse", "--from", "5", "--to", "30")
	require.NoError(t, err)
	require.Equal(t, "9\n30\n", stdout)

	stdout, stderr, err = runDataLakeCmd(t, env, "ls-keys-raw", config.BucketURL, "sparse", "--limit", "2")
	require.NoError(t, err)
	require.Equal(t, "4\n9\n", stdout)
	require.Contains(t, stderr, "more keys follow; continue with --from 30")

	stdout, stderr, err = runDataLakeCmd(t, env,
		"ls-keys-raw", config.BucketURL, "sparse", "--descending", "--limit", "3")
	require.NoError(t, err)
	require.Equal(t, "31\n30\n9\n", stdout)
	require.Contains(t, stderr, "more keys follow; continue with --to 4")

	stdout, stderr, err = runDataLakeCmd(t, env, "ls-keys-raw", config.BucketURL, "sparse", "--limit", "4")
	require.NoError(t, err)
	require.Equal(t, "4\n9\n30\n31\n", stdout)
	require.Contains(t, stderr, "listing complete")

	_, _, err = runDataLakeCmd(t, env, "ls-keys-raw", config.BucketURL, "sparse", "--limit", "0")
	require.Error(t, err)
}

func TestFindGapsFindsObjectsDeletedFromTheMiddle(t *testing.T) {
	config := newTestBucket(t)
	populateLake(t, config, 1, 31)
	for _, key := range []uint64{10, 11, 20} {
		deleteObject(t, config, "blocks", key)
	}
	env := testEnvironment(false)

	stdout, _, err := runDataLakeCmd(t, env, "find-gaps", config.BucketURL)
	require.Error(t, err)
	require.Contains(t, stdout, "2 runs, 3 keys")
	require.Contains(t, stdout, "10..11")
	require.Contains(t, stdout, "  20 ")
	require.Contains(t, stdout, "no missing keys")

	stdout, _, err = runDataLakeCmd(t, env, "find-gaps", config.BucketURL, "--max-runs", "1")
	require.Error(t, err)
	require.Contains(t, stdout, "10..11")
	require.Contains(t, stdout, "1 more run not shown; continue with --from 20")

	stdout, _, err = runDataLakeCmd(t, env, "find-gaps-raw", config.BucketURL, "blocks", "--from", "12")
	require.Error(t, err)
	require.Contains(t, stdout, "1 run, 1 key")
	require.NotContains(t, stdout, "10..11")

	_, _, err = runDataLakeCmd(t, env, "find-gaps-raw", config.BucketURL, "blocks", "--from", "21")
	require.NoError(t, err)
}

func TestFindGapsRawWarnsAboutAStoreThatAllowsGaps(t *testing.T) {
	config := newTestBucket(t)
	writeRawStore(t, config, "sparse", true, 4, 9, 30)

	_, stderr, err := runDataLakeCmd(t, testEnvironment(false), "find-gaps-raw", config.BucketURL, "sparse")
	require.NoError(t, err)
	require.Contains(t, stderr, "allows gaps")
}

func TestTranslatorsConvertBetweenKeysAndObjectNames(t *testing.T) {
	env := testEnvironment(false)
	stdout, _, err := runDataLakeCmd(t, env, "key-to-object-name", "1534230", "0")
	require.NoError(t, err)
	require.Equal(t, "18446744073708017385\n18446744073709551615\n", stdout)

	stdout, _, err = runDataLakeCmd(t, env,
		"object-name-to-key", "s3://bucket/blocks/18446744073708017385", "18446744073709551615")
	require.NoError(t, err)
	require.Equal(t, "1534230\n0\n", stdout)

	_, _, err = runDataLakeCmd(t, env, "object-name-to-key", "blocks/metadata")
	require.Error(t, err)
	_, _, err = runDataLakeCmd(t, env, "key-to-object-name", "-1")
	require.Error(t, err)
}
