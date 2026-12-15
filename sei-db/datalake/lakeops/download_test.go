package lakeops

import (
	"context"
	"os"
	"path/filepath"
	"strconv"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/sei-protocol/sei-chain/sei-db/db_engine/cdkdatalake"
)

// download runs DownloadStoreObjects on the store named "store" into dir, failing the test on an error.
func download(
	t *testing.T,
	config cdkdatalake.DataLakeConfig,
	dir string,
	from uint64,
	to uint64,
) (downloaded uint64, skipped uint64) {
	downloaded, skipped, err := DownloadStoreObjects(
		context.Background(), config, "store", dir, from, to, NoProgress{})
	require.NoError(t, err)
	return downloaded, skipped
}

// keyFileContents returns what dir/store/<key> holds for each of keys, as download-objects names files.
func keyFileContents(keys ...uint64) map[string][]byte {
	contents := map[string][]byte{}
	for _, key := range keys {
		contents[filepath.Join("store", strconv.FormatUint(key, 10))] = testValue(key)
	}
	return contents
}

func TestDownloadStoreObjectsWritesEachObjectByKey(t *testing.T) {
	config := newTestBucket(t)
	writeStore(t, config, "store", false, keysFrom(1, 9)...)
	dir := t.TempDir()

	downloaded, skipped := download(t, config, dir, 0, ^uint64(0))
	require.Equal(t, uint64(9), downloaded)
	require.Equal(t, uint64(0), skipped)
	require.Equal(t, keyFileContents(keysFrom(1, 9)...), directoryContents(t, dir))
}

func TestDownloadStoreObjectsDownloadsARange(t *testing.T) {
	config := newTestBucket(t)
	writeStore(t, config, "store", false, keysFrom(1, 9)...)
	dir := t.TempDir()

	downloaded, _ := download(t, config, dir, 3, 5)
	require.Equal(t, uint64(3), downloaded)
	require.Equal(t, keyFileContents(3, 4, 5), directoryContents(t, dir))
}

func TestDownloadStoreObjectsOfARangeOutsideTheStore(t *testing.T) {
	config := newTestBucket(t)
	writeStore(t, config, "store", false, keysFrom(1, 9)...)
	dir := t.TempDir()

	downloaded, skipped := download(t, config, dir, 20, 30)
	require.Equal(t, uint64(0), downloaded)
	require.Equal(t, uint64(0), skipped)
	require.Empty(t, directoryContents(t, dir))
}

func TestDownloadStoreObjectsOfAStoreWithGaps(t *testing.T) {
	config := newTestBucket(t)
	writeStore(t, config, "store", true, 4, 9, 30)
	dir := t.TempDir()

	downloaded, _ := download(t, config, dir, 0, ^uint64(0))
	require.Equal(t, uint64(3), downloaded)
	require.Equal(t, keyFileContents(4, 9, 30), directoryContents(t, dir))
}

func TestDownloadStoreObjectsSkipsFilesThatExist(t *testing.T) {
	config := newTestBucket(t)
	writeStore(t, config, "store", false, keysFrom(1, 9)...)
	dir := t.TempDir()
	download(t, config, dir, 0, ^uint64(0))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "store", "3"), []byte("kept"), 0o600))
	require.NoError(t, os.Remove(filepath.Join(dir, "store", "5")))

	downloaded, skipped := download(t, config, dir, 0, ^uint64(0))
	require.Equal(t, uint64(1), downloaded)
	require.Equal(t, uint64(8), skipped)
	expected := keyFileContents(keysFrom(1, 9)...)
	expected[filepath.Join("store", "3")] = []byte("kept")
	require.Equal(t, expected, directoryContents(t, dir))
}

func TestDownloadStoreObjectsReplacesALeftoverTmpFile(t *testing.T) {
	config := newTestBucket(t)
	writeStore(t, config, "store", false, keysFrom(1, 3)...)
	dir := t.TempDir()
	require.NoError(t, os.MkdirAll(filepath.Join(dir, "store"), 0o750))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "store", "2.tmp"), []byte("partial"), 0o600))

	downloaded, _ := download(t, config, dir, 0, ^uint64(0))
	require.Equal(t, uint64(3), downloaded)
	require.Equal(t, keyFileContents(1, 2, 3), directoryContents(t, dir))
}

func TestDownloadStoreObjectsFailsOnAMissingObject(t *testing.T) {
	config := newTestBucket(t)
	writeStore(t, config, "store", false, keysFrom(1, 9)...)
	deleteObject(t, config, "store", 5)

	_, _, err := DownloadStoreObjects(
		context.Background(), config, "store", t.TempDir(), 0, ^uint64(0), NoProgress{})
	require.ErrorContains(t, err, "key 5")
}

func TestDownloadStoreObjectsOfAMissingStore(t *testing.T) {
	_, _, err := DownloadStoreObjects(
		context.Background(), newTestBucket(t), "store", t.TempDir(), 0, ^uint64(0), NoProgress{})
	require.Error(t, err)
}
