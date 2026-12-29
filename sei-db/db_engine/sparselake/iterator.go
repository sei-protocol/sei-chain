package sparselake

import (
	"context"
	"errors"
	"fmt"
	"slices"

	datalaketypes "github.com/sei-protocol/sei-chain/sei-db/datalake/types"
)

var _ datalaketypes.DataLakeIterator = (*storeIterator)(nil)

// storeIterator visits a sorted list of a store's keys, reading a key's value from the bucket only when asked for it.
type storeIterator struct {
	// The store's part of the bucket.
	storeBucket *storeBucket

	// The store's configuration.
	config SparseDataLakeConfig

	// The keys visited, in ascending order.
	keys []uint64

	// The index in keys of the next key to visit.
	next int

	// If true, keys are visited in descending order.
	reverse bool

	// The current key.
	key uint64

	// True while the iterator is on a key.
	positioned bool
}

// Returns an iterator over the provided keys, given in ascending order, starting at startKey or the next key after it
// in the direction of iteration.
func newStoreIterator(
	storeBucket *storeBucket,
	config SparseDataLakeConfig,
	// The keys visited, in ascending order.
	keys []uint64,
	startKey uint64,
	// If true, keys are visited in descending order.
	reverse bool,
) *storeIterator {
	next, found := slices.BinarySearch(keys, startKey)
	if reverse && !found {
		next--
	}
	return &storeIterator{storeBucket: storeBucket, config: config, keys: keys, next: next, reverse: reverse}
}

// Next advances to the next key. See datalaketypes.DataLakeIterator.
func (it *storeIterator) Next(ctx context.Context) (bool, error) {
	if err := ctx.Err(); err != nil {
		return false, fmt.Errorf("advance iterator: %w", err)
	}
	if it.next < 0 || it.next >= len(it.keys) {
		it.positioned = false
		return false, nil
	}
	it.key = it.keys[it.next]
	it.positioned = true
	if it.reverse {
		it.next--
	} else {
		it.next++
	}
	return true, nil
}

// Key returns the current key. See datalaketypes.DataLakeIterator.
func (it *storeIterator) Key() uint64 {
	return it.key
}

// Value returns the value at the current key, read whole. See datalaketypes.DataLakeIterator.
func (it *storeIterator) Value(ctx context.Context) ([]byte, error) {
	if !it.positioned {
		return nil, errors.New("iterator is not on a key")
	}
	value, found, err := readValue(ctx, it.storeBucket, it.key, it.config)
	if err != nil {
		return nil, fmt.Errorf("read key %d: %w", it.key, err)
	}
	if !found {
		return nil, fmt.Errorf("key %d no longer exists", it.key)
	}
	return value, nil
}

// Close releases the iterator. See datalaketypes.DataLakeIterator.
func (it *storeIterator) Close() error {
	return nil
}
