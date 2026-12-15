package lakeops

import (
	"context"
	"fmt"
	"strconv"

	"github.com/sei-protocol/sei-chain/sei-db/common/threading"
	datalaketypes "github.com/sei-protocol/sei-chain/sei-db/datalake/types"
	"github.com/sei-protocol/sei-chain/sei-db/db_engine/seqlake"
	"github.com/sei-protocol/sei-chain/sei-tendermint/libs/utils"
)

// StoreRange is a store's keys, as its metadata records them.
type StoreRange struct {
	// False if the bucket holds no such store: it has no metadata object.
	Found bool

	// The store's lowest and highest key, or None while it holds none.
	Keys utils.Option[KeyRun]
}

// KeyRun is the keys from First to Last, inclusive.
type KeyRun struct {
	// The lowest key.
	First uint64

	// The highest key.
	Last uint64
}

// ReadStoreRange returns the range of the store named storeName.
func ReadStoreRange(ctx context.Context, config seqlake.DataLakeConfig, storeName string) (StoreRange, error) {
	lake, found, err := seqlake.OpenDataLakeReader(ctx, storeName, config, utils.None[threading.Pool]())
	if err != nil {
		return StoreRange{}, fmt.Errorf("open store %q: %w", storeName, err)
	}
	if !found {
		return StoreRange{}, nil
	}
	storeRange := StoreRange{Found: true}
	if first, ok := lake.GetFirstKey(); ok {
		highest, _ := lake.GetHighestKey()
		storeRange.Keys = utils.Some(KeyRun{First: first, Last: highest})
	}
	if err := lake.Close(); err != nil {
		return StoreRange{}, fmt.Errorf("close store %q: %w", storeName, err)
	}
	return storeRange, nil
}

// Returns the first key of the batch holding the provided key in the store named storeName, or the provided key
// itself when no batch holds it.
func batchStart(ctx context.Context, config seqlake.DataLakeConfig, storeName string, key uint64) (uint64, error) {
	history, found, err := seqlake.ReadBatchHistory(ctx, storeName, config)
	if err != nil {
		return 0, fmt.Errorf("read the batch history of store %q: %w", storeName, err)
	}
	if !found {
		return 0, fmt.Errorf("the bucket holds no store named %q", storeName)
	}
	first, _, ok := history.BatchOf(key)
	if !ok {
		return key, nil
	}
	return first, nil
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
		keys, ok := storeRange.Keys.Get()
		if !ok {
			return 0, 0, false
		}
		first = max(first, keys.First)
		last = min(last, keys.Last)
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
	config seqlake.DataLakeConfig,
	storeName string,
) (datalaketypes.DataLakeReader, error) {
	lake, found, err := seqlake.OpenDataLakeReader(ctx, storeName, config, utils.None[threading.Pool]())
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
