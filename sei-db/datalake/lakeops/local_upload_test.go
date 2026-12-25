package lakeops

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"

	dbutils "github.com/sei-protocol/sei-chain/sei-db/common/utils"
	"github.com/sei-protocol/sei-chain/sei-db/datalake/blocklake"
	"github.com/sei-protocol/sei-chain/sei-db/db_engine/cdkdatalake"
	"github.com/sei-protocol/sei-chain/sei-tendermint/autobahn/blockstore"
	"github.com/sei-protocol/sei-chain/sei-tendermint/autobahn/types"
	"github.com/sei-protocol/sei-chain/sei-tendermint/libs/utils"
)

// planLocalUpload runs PlanLocalStorageUpload for stateDir, failing the test on an error.
func planLocalUpload(t *testing.T, config cdkdatalake.DataLakeConfig, stateDir string) LocalUploadPlan {
	plan, err := PlanLocalStorageUpload(context.Background(), config, stateDir)
	require.NoError(t, err)
	return plan
}

// uploadLocal plans and carries out an upload from stateDir, failing the test on an error.
func uploadLocal(t *testing.T, config cdkdatalake.DataLakeConfig, stateDir string) {
	plan := planLocalUpload(t, config, stateDir)
	require.NoError(t, UploadLocalStorage(context.Background(), config, plan, NoProgress{}))
}

func TestPlanLocalStorageUploadIntoAnEmptyDataLake(t *testing.T) {
	stateDir := t.TempDir()
	writeLocalRoads(t, utils.TestRng(), stateDir, 1, 11)

	plan := planLocalUpload(t, newTestBucket(t), stateDir)
	require.Equal(t, LocalUploadPlan{
		BlockDBPath: dbutils.GetAutobahnBlockDBPath(stateDir),
		Stores: []LocalStoreUpload{
			{StoreName: blocklake.BlocksStoreName, NodeFirst: 1, NodeNext: 11, UploadFrom: 1},
			{StoreName: blocklake.AppQCsStoreName, NodeFirst: 1, NodeNext: 11, UploadFrom: 1},
		},
	}, plan)
	require.True(t, plan.UploadsAnything())
}

func TestPlanLocalStorageUploadIntoAPartialDataLake(t *testing.T) {
	config := newTestBucket(t)
	stateDir := t.TempDir()
	rng := utils.TestRng()
	writeLocalRoads(t, rng, stateDir, 1, 6)
	uploadLocal(t, config, stateDir)
	writeLocalRoads(t, rng, stateDir, 6, 11)

	plan := planLocalUpload(t, config, stateDir)
	for _, upload := range plan.Stores {
		require.Equal(t, utils.Some[uint64](5), upload.DataLakeHighest, upload.StoreName)
		require.Equal(t, uint64(6), upload.UploadFrom, upload.StoreName)
		require.Equal(t, uint64(11), upload.NodeNext, upload.StoreName)
		require.True(t, upload.UploadsAnything(), upload.StoreName)
	}
}

func TestPlanLocalStorageUploadWhenTheDataLakeIsAhead(t *testing.T) {
	config := newTestBucket(t)
	populateLake(t, config, 1, 21)
	stateDir := t.TempDir()
	writeLocalRoads(t, utils.TestRng(), stateDir, 1, 11)

	plan := planLocalUpload(t, config, stateDir)
	require.False(t, plan.UploadsAnything())
	for _, upload := range plan.Stores {
		require.Equal(t, utils.Some[uint64](20), upload.DataLakeHighest, upload.StoreName)
	}
	require.NoError(t, UploadLocalStorage(context.Background(), config, plan, NoProgress{}))
	requireStoreKeys(t, config, blocklake.BlocksStoreName, someKeys(1, 20))
}

func TestPlanLocalStorageUploadRefusesAHole(t *testing.T) {
	config := newTestBucket(t)
	populateLake(t, config, 1, 6)
	stateDir := t.TempDir()
	writeLocalRoads(t, utils.TestRng(), stateDir, 10, 21)

	_, err := PlanLocalStorageUpload(context.Background(), config, stateDir)
	require.Error(t, err)
}

func TestPlanLocalStorageUploadOfAnEmptyBlockDB(t *testing.T) {
	stateDir := t.TempDir()
	store := openBlockStore(t, dbutils.GetAutobahnBlockDBPath(stateDir))
	require.NoError(t, store.Close())

	plan := planLocalUpload(t, newTestBucket(t), stateDir)
	require.Empty(t, plan.Stores)
	require.False(t, plan.UploadsAnything())
}

func TestPlanLocalStorageUploadWithoutABlockDB(t *testing.T) {
	_, err := PlanLocalStorageUpload(context.Background(), newTestBucket(t), t.TempDir())
	require.Error(t, err)
}

func TestUploadLocalStorageUploadsTheNodesBytes(t *testing.T) {
	config := newTestBucket(t)
	stateDir := t.TempDir()
	writeLocalRoads(t, utils.TestRng(), stateDir, 1, 11)

	uploadLocal(t, config, stateDir)
	requireStoreKeys(t, config, blocklake.BlocksStoreName, someKeys(1, 10))
	requireStoreKeys(t, config, blocklake.AppQCsStoreName, someKeys(1, 10))
	store := openBlockStore(t, dbutils.GetAutobahnBlockDBPath(stateDir))
	defer func() { require.NoError(t, store.Close()) }()
	blocks := storeValues(t, config, blocklake.BlocksStoreName)
	appQCs := storeValues(t, config, blocklake.AppQCsStoreName)
	for road := types.RoadHeight(1); road <= 10; road++ {
		block, err := store.ReadBlockRecord(road)
		require.NoError(t, err)
		require.Equal(t, block.OrPanic("block"), blocks[uint64(road)], "block %d", road)
		appQC, err := store.ReadAppQCRecord(road)
		require.NoError(t, err)
		require.Equal(t, appQC.OrPanic("AppQC"), appQCs[uint64(road)], "AppQC %d", road)
	}
}

func TestUploadLocalStorageThatUploadsNothingStillRecoversTheStores(t *testing.T) {
	config := newTestBucket(t)
	stateDir := t.TempDir()
	writeLocalRoads(t, utils.TestRng(), stateDir, 1, 6)
	uploadLocal(t, config, stateDir)
	// Only a store's open-time recovery deletes an object above a gap past the durable watermark.
	writeObject(t, config, blocklake.BlocksStoreName, 8, testValue(8))
	writeObject(t, config, blocklake.AppQCsStoreName, 8, testValue(8))

	plan := planLocalUpload(t, config, stateDir)
	require.False(t, plan.UploadsAnything())
	require.NoError(t, UploadLocalStorage(context.Background(), config, plan, NoProgress{}))
	for _, storeName := range []string{blocklake.BlocksStoreName, blocklake.AppQCsStoreName} {
		requireObjectsExist(t, config, storeName, false, 8)
		requireStoreKeys(t, config, storeName, someKeys(1, 5))
	}
}

func TestPlanLocalStorageUploadOfASeededBlockDB(t *testing.T) {
	rng := utils.TestRng()
	stateDir := t.TempDir()
	seedQC := types.GenFullCommitQCAt(rng, 5, 1).QC()
	seedAppQC := types.GenAppQCFor(rng, types.GenAppProposalAt(rng, 5))
	storeCfg, err := blockstore.DefaultConfig(dbutils.GetAutobahnBlockDBPath(stateDir))
	require.NoError(t, err)
	storeCfg.Seed = utils.Some(blockstore.Seed{CommitQC: seedQC, AppQC: seedAppQC})
	store, err := blockstore.New(storeCfg)
	require.NoError(t, err)
	require.NoError(t, store.Close())
	writeLocalRoads(t, rng, stateDir, 6, 8)

	plan := planLocalUpload(t, newTestBucket(t), stateDir)
	require.Equal(t, LocalUploadPlan{
		BlockDBPath: dbutils.GetAutobahnBlockDBPath(stateDir),
		Stores: []LocalStoreUpload{
			{StoreName: blocklake.BlocksStoreName, NodeFirst: 6, NodeNext: 8, UploadFrom: 6},
			{StoreName: blocklake.AppQCsStoreName, NodeFirst: 6, NodeNext: 8, UploadFrom: 6},
		},
	}, plan)
}
