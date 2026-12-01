package lakeops

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/sei-protocol/sei-chain/sei-db/db_engine/cdkdatalake"
)

// planPrune runs PlanStorePrune for the store named "store", failing the test on an error.
func planPrune(t *testing.T, config cdkdatalake.DataLakeConfig, key uint64) PrunePlan {
	plan, err := PlanStorePrune(context.Background(), config, "store", key)
	require.NoError(t, err)
	return plan
}

func TestPlanStorePruneOfAMissingStore(t *testing.T) {
	_, err := PlanStorePrune(context.Background(), newTestBucket(t), "store", 5)
	require.Error(t, err)
}

func TestPlanStorePruneRefusesAKeyAboveTheHighest(t *testing.T) {
	config := newTestBucket(t)
	writeStore(t, config, "store", false, keysFrom(1, 9)...)

	_, err := PlanStorePrune(context.Background(), config, "store", 10)
	require.Error(t, err)
	require.True(t, planPrune(t, config, 9).RemovesAnything())
}

func TestPrunePlanRemovesAnything(t *testing.T) {
	config := newTestBucket(t)
	writeStore(t, config, "store", false, keysFrom(3, 9)...)
	for key, removes := range map[uint64]bool{0: false, 2: false, 3: false, 4: true, 9: true} {
		require.Equal(t, removes, planPrune(t, config, key).RemovesAnything(), "key %d", key)
	}

	empty := newTestBucket(t)
	writeStore(t, empty, "store", false, keysFrom(3, 9)...)
	require.NoError(t, cdkdatalake.RollBackCDKDataLake(context.Background(), "store", false, empty, 1))
	require.False(t, planPrune(t, empty, 5).RemovesAnything())
}

func TestPruneStoreDeletesEveryKeyBelow(t *testing.T) {
	config := newTestBucket(t)
	writeStore(t, config, "store", false, keysFrom(1, 20)...)

	require.NoError(t, PruneStore(context.Background(), config, planPrune(t, config, 5), NoProgress{}))
	requireStoreKeys(t, config, "store", someKeys(5, 20))
	requireObjectsExist(t, config, "store", false, keysFrom(1, 4)...)
	requireObjectsExist(t, config, "store", true, keysFrom(5, 20)...)
}

func TestPruneStoreThatRemovesNothingStillRecoversTheStore(t *testing.T) {
	config := newTestBucket(t)
	writeStore(t, config, "store", false, keysFrom(3, 9)...)
	// Only the store's open-time recovery deletes an object above a gap past the durable watermark.
	writeObject(t, config, "store", 12, testValue(12))

	plan := planPrune(t, config, 3)
	require.False(t, plan.RemovesAnything())
	require.NoError(t, PruneStore(context.Background(), config, plan, NoProgress{}))
	requireObjectsExist(t, config, "store", false, 12)
	requireStoreKeys(t, config, "store", someKeys(3, 9))
	requireObjectsExist(t, config, "store", true, keysFrom(3, 9)...)
}

func TestPruneStoreOfAStoreWithGaps(t *testing.T) {
	config := newTestBucket(t)
	writeStore(t, config, "store", true, 2, 6, 10, 14)

	require.NoError(t, PruneStore(context.Background(), config, planPrune(t, config, 10), NoProgress{}))
	requireStoreKeys(t, config, "store", someKeys(10, 14))
	requireObjectsExist(t, config, "store", false, 2, 6)
	requireObjectsExist(t, config, "store", true, 10, 14)
}
