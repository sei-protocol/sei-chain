package lakeops

import (
	"context"
	"fmt"
	"strconv"

	"github.com/sei-protocol/sei-chain/sei-db/db_engine/cdkdatalake"
)

// StoreRange is a store's keys and settings, as its metadata records them.
type StoreRange struct {
	// False if the bucket holds no such store: it has no metadata object.
	Found bool

	// Whether the store holds any key.
	NonEmpty bool

	// The store's lowest key. Meaningless unless NonEmpty is true.
	First uint64

	// The store's highest key. Meaningless unless NonEmpty is true.
	Highest uint64

	// Whether the store allows gaps between its keys.
	GapsAllowed bool
}

// ReadStoreRange returns the range of the store named storeName.
func ReadStoreRange(ctx context.Context, config cdkdatalake.DataLakeConfig, storeName string) (StoreRange, error) {
	lake, found, err := cdkdatalake.OpenReadOnlyDataLake(ctx, storeName, config)
	if err != nil {
		return StoreRange{}, fmt.Errorf("open store %q: %w", storeName, err)
	}
	if !found {
		return StoreRange{}, nil
	}
	storeRange := StoreRange{Found: true, GapsAllowed: lake.GapsAllowed()}
	storeRange.First, storeRange.NonEmpty = lake.GetFirstKey()
	storeRange.Highest, _ = lake.GetHighestKey()
	if err := lake.Close(); err != nil {
		return StoreRange{}, fmt.Errorf("close store %q: %w", storeName, err)
	}
	return storeRange, nil
}

// CommonRange returns the keys every one of ranges holds.
func CommonRange(ranges []StoreRange) (
	first uint64,
	last uint64,
	// False if no key is held by every range.
	ok bool,
) {
	last = ^uint64(0)
	for _, storeRange := range ranges {
		if !storeRange.NonEmpty {
			return 0, 0, false
		}
		first = max(first, storeRange.First)
		last = min(last, storeRange.Highest)
	}
	if len(ranges) == 0 || first > last {
		return 0, 0, false
	}
	return first, last, true
}

// openExistingStore opens the store named storeName for reading. It fails if the bucket holds no such store. The
// caller closes it.
func openExistingStore(
	ctx context.Context,
	config cdkdatalake.DataLakeConfig,
	storeName string,
) (*cdkdatalake.ReadOnlyDataLake, error) {
	lake, found, err := cdkdatalake.OpenReadOnlyDataLake(ctx, storeName, config)
	if err != nil {
		return nil, fmt.Errorf("open store %q: %w", storeName, err)
	}
	if !found {
		return nil, fmt.Errorf("the bucket holds no store named %q", storeName)
	}
	return lake, nil
}

// keySpan describes the keys from first to last.
func keySpan(first uint64, last uint64) string {
	if first == last {
		return strconv.FormatUint(first, 10)
	}
	return fmt.Sprintf("%d..%d", first, last)
}
