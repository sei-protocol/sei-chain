package datalakecmd

import (
	"context"
	"os"
	"path/filepath"
	"strconv"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/sei-protocol/sei-chain/sei-db/db_engine/cdkdatalake"
)

// requireDownloadedFiles checks that dir holds exactly the objects of the store named storeName in config's bucket
// whose keys are in keys, each in a file named by its key.
func requireDownloadedFiles(
	t *testing.T,
	config cdkdatalake.DataLakeConfig,
	storeName string,
	dir string,
	keys []uint64,
) {
	values := storeValues(t, config, storeName)
	entries, err := os.ReadDir(filepath.Join(dir, storeName))
	require.NoError(t, err)
	require.Len(t, entries, len(keys), storeName)
	for _, key := range keys {
		data, err := os.ReadFile(filepath.Join(dir, storeName, strconv.FormatUint(key, 10)))
		require.NoError(t, err)
		require.Equal(t, values[key], data, "%s key %d", storeName, key)
	}
}

// keysFrom returns the keys from first to last, inclusive.
func keysFrom(first uint64, last uint64) []uint64 {
	var keys []uint64
	for key := first; key <= last; key++ {
		keys = append(keys, key)
	}
	return keys
}

func TestDownloadThenUploadReproducesEveryDataType(t *testing.T) {
	source := newTestBucket(t)
	populateLake(t, source, 1, 10)
	dir := t.TempDir()

	_, _, err := runDataLakeCmd(t, testEnvironment(false), "download-objects", source.BucketURL, dir)
	require.NoError(t, err)
	requireDownloadedFiles(t, source, "blocks", dir, keysFrom(1, 9))
	requireDownloadedFiles(t, source, "app_qcs", dir, keysFrom(1, 9))
	_, err = os.Stat(filepath.Join(dir, "blocks", "metadata"))
	require.ErrorIs(t, err, os.ErrNotExist)

	destination := newTestBucket(t)
	_, _, err = runDataLakeCmd(t, testEnvironment(true), "upload-objects", destination.BucketURL, dir)
	require.NoError(t, err)
	for _, storeName := range []string{"blocks", "app_qcs"} {
		require.Equal(t, storeValues(t, source, storeName), storeValues(t, destination, storeName), storeName)
	}
}

func TestDownloadObjectsResumes(t *testing.T) {
	config := newTestBucket(t)
	populateLake(t, config, 1, 10)
	dir := t.TempDir()
	_, _, err := runDataLakeCmd(t, testEnvironment(false), "download-objects", config.BucketURL, dir)
	require.NoError(t, err)
	kept := filepath.Join(dir, "blocks", "3")
	require.NoError(t, os.WriteFile(kept, []byte("kept"), 0o600))
	require.NoError(t, os.Remove(filepath.Join(dir, "blocks", "5")))

	_, stderr, err := runDataLakeCmd(t, testEnvironment(false), "download-objects", config.BucketURL, dir)
	require.NoError(t, err)
	data, err := os.ReadFile(kept) //nolint:gosec // kept is under the test's own temp dir.
	require.NoError(t, err)
	require.Equal(t, []byte("kept"), data)
	_, err = os.Stat(filepath.Join(dir, "blocks", "5"))
	require.NoError(t, err)
	require.Contains(t, stderr, "1 downloaded, 8 skipped")
}

func TestDownloadObjectsFetchesOneBlockOrOneKey(t *testing.T) {
	config := newTestBucket(t)
	populateLake(t, config, 1, 10)

	dir := t.TempDir()
	_, _, err := runDataLakeCmd(t, testEnvironment(false),
		"download-objects", config.BucketURL, dir, "--block", "4")
	require.NoError(t, err)
	requireDownloadedFiles(t, config, "blocks", dir, []uint64{4})
	requireDownloadedFiles(t, config, "app_qcs", dir, []uint64{4})

	dir = t.TempDir()
	_, _, err = runDataLakeCmd(t, testEnvironment(false),
		"download-objects-raw", config.BucketURL, "blocks", dir, "--from", "3", "--to", "5")
	require.NoError(t, err)
	requireDownloadedFiles(t, config, "blocks", dir, []uint64{3, 4, 5})

	_, _, err = runDataLakeCmd(t, testEnvironment(false),
		"download-objects-raw", config.BucketURL, "blocks", t.TempDir(), "--key", "99")
	require.Error(t, err)
	_, _, err = runDataLakeCmd(t, testEnvironment(false),
		"download-objects-raw", config.BucketURL, "blocks", t.TempDir(), "--key", "4", "--from", "3")
	require.Error(t, err)
}

// writeObjectFiles writes a file named by each key into dir/storeName, as download-objects does.
func writeObjectFiles(t *testing.T, dir string, storeName string, keys ...uint64) {
	require.NoError(t, os.MkdirAll(filepath.Join(dir, storeName), 0o750))
	for _, key := range keys {
		name := filepath.Join(dir, storeName, strconv.FormatUint(key, 10))
		require.NoError(t, os.WriteFile(name, []byte("value-"+strconv.FormatUint(key, 10)), 0o600))
	}
}

// requireNoStore checks that the bucket config names holds no store named storeName.
func requireNoStore(t *testing.T, config cdkdatalake.DataLakeConfig, storeName string) {
	_, found, err := cdkdatalake.OpenReadOnlyDataLake(context.Background(), storeName, config)
	require.NoError(t, err)
	require.False(t, found)
}

func TestUploadObjectsRawRefusesAGap(t *testing.T) {
	config := newTestBucket(t)
	dir := t.TempDir()
	writeObjectFiles(t, dir, "store", 1, 2, 4)

	_, _, err := runDataLakeCmd(t, testEnvironment(true), "upload-objects-raw", config.BucketURL, "store", dir)
	require.Error(t, err)
	requireNoStore(t, config, "store")
}

func TestUploadObjectsRawRefusesNamesThatAreNotKeys(t *testing.T) {
	config := newTestBucket(t)
	dir := t.TempDir()
	writeObjectFiles(t, dir, "store", 1, 2)
	require.NoError(t, os.WriteFile(filepath.Join(dir, "store", "notes.txt"), []byte("x"), 0o600))

	_, _, err := runDataLakeCmd(t, testEnvironment(true), "upload-objects-raw", config.BucketURL, "store", dir)
	require.Error(t, err)
	requireNoStore(t, config, "store")
}

func TestUploadObjectsRawSkipsKeysTheStoreHolds(t *testing.T) {
	config := newTestBucket(t)
	dir := t.TempDir()
	writeObjectFiles(t, dir, "store", keysFrom(1, 8)...)
	require.NoError(t, os.WriteFile(filepath.Join(dir, "store", "9.tmp"), []byte("x"), 0o600))
	env := testEnvironment(true)

	_, _, err := runDataLakeCmd(t, env, "upload-objects-raw", config.BucketURL, "store", dir, "--to", "5")
	require.NoError(t, err)
	requireStoreBounds(t, config, "store", 1, 5)

	_, stderr, err := runDataLakeCmd(t, env, "upload-objects-raw", config.BucketURL, "store", dir)
	require.NoError(t, err)
	require.Contains(t, stderr, "3 uploaded, 5 skipped")
	requireStoreBounds(t, config, "store", 1, 8)
	values := storeValues(t, config, "store")
	require.Equal(t, []byte("value-7"), values[7])
}

func TestUploadObjectsRawRefusesKeysBelowTheStore(t *testing.T) {
	config := newTestBucket(t)
	dir := t.TempDir()
	writeObjectFiles(t, dir, "store", keysFrom(1, 8)...)
	env := testEnvironment(true)

	_, _, err := runDataLakeCmd(t, env, "upload-objects-raw", config.BucketURL, "store", dir, "--from", "5")
	require.NoError(t, err)
	_, _, err = runDataLakeCmd(t, env, "upload-objects-raw", config.BucketURL, "store", dir)
	require.Error(t, err)
	requireStoreBounds(t, config, "store", 5, 8)
}

func TestUploadObjectsRawRefusesADifferentGapSetting(t *testing.T) {
	config := newTestBucket(t)
	dir := t.TempDir()
	writeObjectFiles(t, dir, "store", 1, 2)
	env := testEnvironment(true)

	_, _, err := runDataLakeCmd(t, env, "upload-objects-raw", config.BucketURL, "store", dir, "--to", "1")
	require.NoError(t, err)
	_, _, err = runDataLakeCmd(t, env, "upload-objects-raw", config.BucketURL, "store", dir, "--allow-gaps")
	require.Error(t, err)
	requireStoreBounds(t, config, "store", 1, 1)
}

func TestUploadObjectsRawIntoANewStoreThatAllowsGaps(t *testing.T) {
	config := newTestBucket(t)
	dir := t.TempDir()
	writeObjectFiles(t, dir, "store", 1, 5, 9)

	_, _, err := runDataLakeCmd(t, testEnvironment(true),
		"upload-objects-raw", config.BucketURL, "store", dir, "--allow-gaps")
	require.NoError(t, err)
	stdout, _, err := runDataLakeCmd(t, testEnvironment(false), "ls-keys-raw", config.BucketURL, "store")
	require.NoError(t, err)
	require.Equal(t, "1\n5\n9\n", stdout)
}

func TestDeclinedUploadChangesNothing(t *testing.T) {
	config := newTestBucket(t)
	dir := t.TempDir()
	writeObjectFiles(t, dir, "store", 1, 2)

	stdout, _, err := runDataLakeCmd(t, testEnvironment(false),
		"upload-objects-raw", config.BucketURL, "store", dir)
	require.NoError(t, err)
	require.Contains(t, stdout, "nothing was changed")
	requireNoStore(t, config, "store")
}
