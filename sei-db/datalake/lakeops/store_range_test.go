package lakeops

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/sei-protocol/sei-chain/sei-db/db_engine/cdkdatalake"
	"github.com/sei-protocol/sei-chain/sei-tendermint/libs/utils"
)

func TestReadStoreRangeOfAMissingStore(t *testing.T) {
	storeRange, err := ReadStoreRange(context.Background(), newTestBucket(t), "store")
	require.NoError(t, err)
	require.Equal(t, StoreRange{}, storeRange)
}

func TestReadStoreRangeOfAStoreWithoutGaps(t *testing.T) {
	config := newTestBucket(t)
	writeStore(t, config, "store", false, keysFrom(3, 9)...)

	storeRange, err := ReadStoreRange(context.Background(), config, "store")
	require.NoError(t, err)
	require.Equal(t, StoreRange{Found: true, Keys: someKeys(3, 9), GapsAllowed: false}, storeRange)
}

func TestReadStoreRangeOfAStoreWithGaps(t *testing.T) {
	config := newTestBucket(t)
	writeStore(t, config, "store", true, 4, 9, 30)

	storeRange, err := ReadStoreRange(context.Background(), config, "store")
	require.NoError(t, err)
	require.Equal(t, StoreRange{Found: true, Keys: someKeys(4, 30), GapsAllowed: true}, storeRange)
}

func TestReadStoreRangeOfAnEmptiedStore(t *testing.T) {
	ctx := context.Background()
	config := newTestBucket(t)
	writeStore(t, config, "store", false, keysFrom(3, 9)...)
	require.NoError(t, cdkdatalake.RollBackCDKDataLake(ctx, "store", false, config, 1))

	storeRange, err := ReadStoreRange(ctx, config, "store")
	require.NoError(t, err)
	require.Equal(t, StoreRange{Found: true}, storeRange)
}

// presentRange returns the range of a store holding the keys from first to last.
func presentRange(first uint64, last uint64) StoreRange {
	return StoreRange{Found: true, Keys: someKeys(first, last)}
}

func TestCommonRange(t *testing.T) {
	none := utils.None[KeyRun]()
	for _, testCase := range []struct {
		name   string
		ranges []StoreRange
		common utils.Option[KeyRun]
	}{
		{name: "no ranges", ranges: nil, common: none},
		{name: "one range", ranges: []StoreRange{presentRange(3, 9)}, common: someKeys(3, 9)},
		{
			name:   "overlapping",
			ranges: []StoreRange{presentRange(3, 9), presentRange(5, 12)},
			common: someKeys(5, 9),
		},
		{
			name:   "touching",
			ranges: []StoreRange{presentRange(3, 9), presentRange(9, 12)},
			common: someKeys(9, 9),
		},
		{name: "disjoint", ranges: []StoreRange{presentRange(3, 4), presentRange(6, 9)}, common: none},
		{name: "one empty", ranges: []StoreRange{presentRange(3, 9), {Found: true}}, common: none},
		{name: "one missing", ranges: []StoreRange{presentRange(3, 9), {}}, common: none},
	} {
		first, last, ok := CommonRange(testCase.ranges)
		if expected, present := testCase.common.Get(); present {
			require.True(t, ok, testCase.name)
			require.Equal(t, expected, KeyRun{First: first, Last: last}, testCase.name)
		} else {
			require.False(t, ok, testCase.name)
		}
	}
}
