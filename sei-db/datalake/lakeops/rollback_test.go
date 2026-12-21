package lakeops

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/sei-protocol/sei-chain/sei-db/db_engine/cdkdatalake"
)

// planRollback runs PlanStoreRollback for the store named "store", failing the test on an error.
func planRollback(t *testing.T, config cdkdatalake.DataLakeConfig, key uint64) RollbackPlan {
	plan, err := PlanStoreRollback(context.Background(), config, "store", key)
	require.NoError(t, err)
	return plan
}

func TestPlanStoreRollbackOfAMissingStore(t *testing.T) {
	_, err := PlanStoreRollback(context.Background(), newTestBucket(t), "store", 5)
	require.Error(t, err)
}

func TestRollbackPlanCases(t *testing.T) {
	config := newTestBucket(t)
	writeStore(t, config, "store", false, keysFrom(3, 9)...)
	for _, testCase := range []struct {
		key        uint64
		removes    bool
		emptiesAll bool
	}{
		{key: 0, removes: true, emptiesAll: true},
		{key: 2, removes: true, emptiesAll: true},
		{key: 3, removes: true, emptiesAll: false},
		{key: 8, removes: true, emptiesAll: false},
		{key: 9, removes: false, emptiesAll: false},
		{key: ^uint64(0), removes: false, emptiesAll: false},
	} {
		plan := planRollback(t, config, testCase.key)
		require.Equal(t, testCase.removes, plan.RemovesAnything(), "key %d", testCase.key)
		require.Equal(t, testCase.emptiesAll, plan.EmptiesStore(), "key %d", testCase.key)
	}

	empty := newTestBucket(t)
	writeStore(t, empty, "store", false, keysFrom(3, 9)...)
	require.NoError(t, cdkdatalake.RollBackCDKDataLake(context.Background(), "store", false, empty, 1))
	plan := planRollback(t, empty, 0)
	require.False(t, plan.RemovesAnything())
	require.False(t, plan.EmptiesStore())
}

func TestRollBackStoreKeepsTheKey(t *testing.T) {
	config := newTestBucket(t)
	writeStore(t, config, "store", false, keysFrom(1, 20)...)

	require.NoError(t, RollBackStore(context.Background(), config, planRollback(t, config, 15)))
	requireStoreKeys(t, config, "store", someKeys(1, 15))
	requireObjectsExist(t, config, "store", true, keysFrom(1, 15)...)
	requireObjectsExist(t, config, "store", false, keysFrom(16, 20)...)
}

func TestRollBackStoreEmptiesAStore(t *testing.T) {
	config := newTestBucket(t)
	writeStore(t, config, "store", false, keysFrom(3, 9)...)

	require.NoError(t, RollBackStore(context.Background(), config, planRollback(t, config, 1)))
	storeRange, err := ReadStoreRange(context.Background(), config, "store")
	require.NoError(t, err)
	require.Equal(t, StoreRange{Found: true}, storeRange)
	requireObjectsExist(t, config, "store", false, keysFrom(3, 9)...)
}

func TestRollBackStoreOfAStoreWithGaps(t *testing.T) {
	config := newTestBucket(t)
	writeStore(t, config, "store", true, 2, 6, 10, 14)

	require.NoError(t, RollBackStore(context.Background(), config, planRollback(t, config, 7)))
	requireStoreKeys(t, config, "store", someKeys(2, 6))
	requireObjectsExist(t, config, "store", true, 2, 6)
	requireObjectsExist(t, config, "store", false, 10, 14)
}

func TestRollBackStoreThatRemovesNothingStillRecoversTheStore(t *testing.T) {
	config := newTestBucket(t)
	writeStore(t, config, "store", false, keysFrom(3, 9)...)
	// Only the store's open-time recovery deletes an object above a gap past the durable watermark.
	writeObject(t, config, "store", 12, testValue(12))

	plan := planRollback(t, config, 9)
	require.False(t, plan.RemovesAnything())
	require.NoError(t, RollBackStore(context.Background(), config, plan))
	requireObjectsExist(t, config, "store", false, 12)
	requireStoreKeys(t, config, "store", someKeys(3, 9))
	requireObjectsExist(t, config, "store", true, keysFrom(3, 9)...)
}
