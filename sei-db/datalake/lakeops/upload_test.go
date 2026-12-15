package lakeops

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/sei-protocol/sei-chain/sei-db/db_engine/seqlake"
)

// planUpload runs PlanStoreUpload for the store named "store" from dir, failing the test on an error.
func planUpload(
	t *testing.T,
	config seqlake.DataLakeConfig,
	dir string,
	from uint64,
	to uint64,
) UploadPlan {
	plan, err := PlanStoreUpload(context.Background(), config, "store", dir, from, to)
	require.NoError(t, err)
	return plan
}

func TestPlanStoreUploadForANewStore(t *testing.T) {
	config := newTestBucket(t)
	dir := t.TempDir()
	writeKeyFiles(t, dir, "store", keysFrom(1, 5)...)

	plan := planUpload(t, config, dir, 0, ^uint64(0))
	require.Equal(t, UploadPlan{
		StoreName: "store",
		Dir:       filepath.Join(dir, "store"),
		BatchSize: config.BatchSize,
		Keys:      keysFrom(1, 5),
	}, plan)
}

func TestPlanStoreUploadRefusesAGap(t *testing.T) {
	dir := t.TempDir()
	writeKeyFiles(t, dir, "store", 1, 2, 4)

	_, err := PlanStoreUpload(
		context.Background(), newTestBucket(t), "store", dir, 0, ^uint64(0))
	require.Error(t, err)
}

func TestPlanStoreUploadRefusesAFileNotNamedByAKey(t *testing.T) {
	for _, name := range []string{"notes.txt", "01", "-1", "metadata"} {
		dir := t.TempDir()
		writeKeyFiles(t, dir, "store", 1, 2)
		require.NoError(t, os.WriteFile(filepath.Join(dir, "store", name), []byte("x"), 0o600))

		_, err := PlanStoreUpload(
			context.Background(), newTestBucket(t), "store", dir, 0, ^uint64(0))
		require.Error(t, err, name)
	}
}

func TestPlanStoreUploadIgnoresTmpFiles(t *testing.T) {
	dir := t.TempDir()
	writeKeyFiles(t, dir, "store", 1, 2)
	require.NoError(t, os.WriteFile(filepath.Join(dir, "store", "3.tmp"), []byte("x"), 0o600))

	plan := planUpload(t, newTestBucket(t), dir, 0, ^uint64(0))
	require.Equal(t, []uint64{1, 2}, plan.Keys)
}

func TestPlanStoreUploadTakesARange(t *testing.T) {
	dir := t.TempDir()
	writeKeyFiles(t, dir, "store", keysFrom(1, 8)...)

	plan := planUpload(t, newTestBucket(t), dir, 3, 5)
	require.Equal(t, []uint64{3, 4, 5}, plan.Keys)
}

func TestPlanStoreUploadSkipsKeysTheStoreHolds(t *testing.T) {
	config := newTestBucket(t)
	writeStore(t, config, "store", keysFrom(1, 5)...)
	dir := t.TempDir()
	writeKeyFiles(t, dir, "store", keysFrom(1, 8)...)

	plan := planUpload(t, config, dir, 0, ^uint64(0))
	require.Equal(t, []uint64{6, 7, 8}, plan.Keys)
	require.Equal(t, uint64(5), plan.Skipped)
}

func TestPlanStoreUploadRefusesKeysBelowTheStore(t *testing.T) {
	config := newTestBucket(t)
	writeStore(t, config, "store", keysFrom(5, 8)...)
	dir := t.TempDir()
	writeKeyFiles(t, dir, "store", keysFrom(1, 8)...)

	_, err := PlanStoreUpload(context.Background(), config, "store", dir, 0, ^uint64(0))
	require.Error(t, err)
}

func TestPlanStoreUploadRefusesAGapAfterTheStore(t *testing.T) {
	config := newTestBucket(t)
	writeStore(t, config, "store", keysFrom(1, 5)...)
	dir := t.TempDir()
	writeKeyFiles(t, dir, "store", 8, 9)

	_, err := PlanStoreUpload(context.Background(), config, "store", dir, 0, ^uint64(0))
	require.Error(t, err)
}

func TestUploadStoreWritesThePlannedKeys(t *testing.T) {
	ctx := context.Background()
	config := newTestBucket(t)
	dir := t.TempDir()
	writeKeyFiles(t, dir, "store", keysFrom(1, 8)...)

	plan := planUpload(t, config, dir, 0, 5)
	err := UploadStore(ctx, config, plan, NoProgress{})
	require.NoError(t, err)
	requireStoreKeys(t, config, "store", someKeys(1, 5))
	require.Equal(t, testValues(keysFrom(1, 5)...), storeValues(t, config, "store"))

	plan = planUpload(t, config, dir, 0, ^uint64(0))
	require.Equal(t, []uint64{6, 7, 8}, plan.Keys)
	err = UploadStore(ctx, config, plan, NoProgress{})
	require.NoError(t, err)
	requireStoreKeys(t, config, "store", someKeys(1, 8))
	require.Equal(t, testValues(keysFrom(1, 8)...), storeValues(t, config, "store"))
}

func TestUploadStoreWithNoKeysStillRecoversTheStore(t *testing.T) {
	config := newTestBucket(t)
	writeStore(t, config, "store", keysFrom(1, 5)...)
	dir := t.TempDir()
	writeKeyFiles(t, dir, "store", keysFrom(1, 5)...)
	// Only the store's open-time sweep deletes an object above the durable watermark.
	writeObject(t, config, "store", 8, testValue(8))

	plan := planUpload(t, config, dir, 0, ^uint64(0))
	require.Empty(t, plan.Keys)
	err := UploadStore(context.Background(), config, plan, NoProgress{})
	require.NoError(t, err)
	requireObjectsExist(t, config, "store", false, 8)
	requireStoreKeys(t, config, "store", someKeys(1, 5))
	require.Equal(t, testValues(keysFrom(1, 5)...), storeValues(t, config, "store"))
}

func TestDownloadThenUploadReproducesEveryStore(t *testing.T) {
	ctx := context.Background()
	source := newTestBucket(t)
	populateLake(t, source, 1, 10)
	destination := newTestBucket(t)
	dir := t.TempDir()

	for _, dataType := range DataTypes() {
		_, _, err := DownloadStoreObjects(ctx, source, dataType.StoreName, dir, 0, ^uint64(0), NoProgress{})
		require.NoError(t, err)
		plan, err := PlanStoreUpload(ctx, destination, dataType.StoreName, dir, 0, ^uint64(0))
		require.NoError(t, err)
		err = UploadStore(ctx, destination, plan, NoProgress{})
		require.NoError(t, err)
		require.Equal(t,
			storeValues(t, source, dataType.StoreName), storeValues(t, destination, dataType.StoreName))
	}
}
