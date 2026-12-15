package seqlake

import (
	"context"
	"errors"
	"fmt"
	"sync"

	datalaketypes "github.com/sei-protocol/sei-chain/sei-db/datalake/types"
)

var _ datalaketypes.DataLakeIterator = (*storeIterator)(nil)

// storeIterator visits a store's keys in ascending order, from a start key up to the end of its view. With
// prefetching, goroutines of its own read and decode the values of the next keys ahead of it, opening as many objects
// as it takes to hold the prefetch depth of values ready. Without, it reads each value when asked for it.
type storeIterator struct {
	// What the iterator reads.
	view readView

	// The number of values read ahead, or 0 to read each value when asked for it.
	prefetchDepth int

	// The next key Next() visits, without prefetching.
	nextKey uint64

	// Reads values when asked for them, without prefetching.
	cursor *batchCursor

	// The first key no fetch started so far covers, with prefetching.
	nextFetchKey uint64

	// The fetches started and not yet fully consumed, in key order, with prefetching.
	window []*batchFetch

	// The number of keys the fetches in window cover that have not been visited, with prefetching.
	pending uint64

	// Ends the fetches when the iterator closes.
	ctx context.Context

	// Cancels ctx.
	cancel context.CancelFunc

	// Tracks the fetch goroutines, which Close() waits for.
	fetchGoroutines sync.WaitGroup

	// The current key.
	key uint64

	// The current value, with prefetching.
	value []byte

	// True while the iterator is on a key.
	positioned bool
}

// batchFetch reads the values of consecutive keys of one batch on a goroutine of its own.
type batchFetch struct {
	// Receives the values in key order, and is closed once the last is sent or the fetch fails.
	values chan fetchedValue

	// The fetch's failure, if any. Set before values is closed.
	err error
}

// fetchedValue is one value a batchFetch read.
type fetchedValue struct {
	// The value's key.
	key uint64

	// The value.
	value []byte
}

// Returns an iterator over the provided view from startKey.
func newStoreIterator(
	view readView,
	// The first key visited. The history must cover it.
	startKey uint64,
	// The number of values read ahead, or 0 to read each value when asked for it.
	prefetchDepth int,
) *storeIterator {
	ctx, cancel := context.WithCancel(context.Background())
	return &storeIterator{
		view:          view,
		prefetchDepth: prefetchDepth,
		nextKey:       startKey,
		cursor:        newBatchCursor(view),
		nextFetchKey:  startKey,
		ctx:           ctx,
		cancel:        cancel,
	}
}

// Next advances to the next key. See datalaketypes.DataLakeIterator.
func (it *storeIterator) Next(ctx context.Context) (bool, error) {
	if err := ctx.Err(); err != nil {
		return false, fmt.Errorf("advance iterator: %w", err)
	}
	if it.prefetchDepth == 0 {
		it.positioned = it.nextKey < it.view.end
		if !it.positioned {
			return false, nil
		}
		it.key = it.nextKey
		it.nextKey++
		return true, nil
	}

	it.startFetches()
	for len(it.window) > 0 {
		head := it.window[0]
		select {
		case fetched, ok := <-head.values:
			if !ok {
				if head.err != nil {
					it.positioned = false
					return false, fmt.Errorf("advance iterator: %w", head.err)
				}
				it.window[0] = nil
				it.window = it.window[1:]
				it.startFetches()
				continue
			}
			it.pending--
			it.key = fetched.key
			it.value = fetched.value
			it.positioned = true
			it.startFetches()
			return true, nil
		case <-ctx.Done():
			return false, fmt.Errorf("advance iterator: %w", ctx.Err())
		}
	}
	it.positioned = false
	return false, nil
}

// Key returns the current key. See datalaketypes.DataLakeIterator.
func (it *storeIterator) Key() uint64 {
	return it.key
}

// Value returns the value at the current key. See datalaketypes.DataLakeIterator.
func (it *storeIterator) Value(ctx context.Context) ([]byte, error) {
	if !it.positioned {
		return nil, errors.New("iterator is not on a key")
	}
	if it.prefetchDepth != 0 {
		return it.value, nil
	}
	value, _, err := it.cursor.ValueAt(ctx, it.key)
	if err != nil {
		return nil, fmt.Errorf("read the iterator's value: %w", err)
	}
	return value, nil
}

// Close stops the iterator's fetches, waits for their goroutines to exit, and releases what it holds. See
// datalaketypes.DataLakeIterator.
func (it *storeIterator) Close() error {
	it.cancel()
	it.fetchGoroutines.Wait()
	it.window = nil
	if err := it.cursor.Close(); err != nil {
		return fmt.Errorf("close iterator: %w", err)
	}
	return nil
}

// startFetches starts fetches of the next batches until the fetches started cover at least the prefetch depth of keys
// not yet visited, or every key of the view.
func (it *storeIterator) startFetches() {
	depth := uint64(it.prefetchDepth) //nolint:gosec // validated positive
	for it.pending < depth && it.nextFetchKey < it.view.end {
		batch, ok := it.view.history.BatchOf(it.nextFetchKey)
		if !ok {
			// Unreachable: views start at keys the history covers.
			it.nextFetchKey = it.view.end
			return
		}
		last := min(batch.Last, it.view.end-1)
		count := last - it.nextFetchKey + 1
		fetch := &batchFetch{values: make(chan fetchedValue, min(count, depth))}
		it.fetchGoroutines.Add(1)
		go it.runFetch(fetch, batch, it.nextFetchKey, last)
		it.window = append(it.window, fetch)
		it.pending += count
		it.nextFetchKey = last + 1
	}
}

// Reads the batch's values for the provided range of keys into the provided fetch, closing fetch.values when done. It
// runs on a goroutine fetchGoroutines tracks.
func (it *storeIterator) runFetch(
	fetch *batchFetch,
	batch batchRange,
	// The first key read.
	first uint64,
	// The last key read.
	last uint64,
) {
	defer it.fetchGoroutines.Done()
	defer close(fetch.values)
	reader, found, err := openBatchObjectReader(it.ctx, it.view.reader, it.view.codec, it.view.config, batch, first)
	if err != nil {
		fetch.err = fmt.Errorf("read key %d: %w", first, err)
		return
	}
	if !found {
		_, err := explainMissingObject(it.ctx, it.view.reader, first, it.view.minSequenceNumber)
		fetch.err = fmt.Errorf("read key %d: %w", first, err)
		return
	}
	defer func() { _ = reader.Close() }()
	for {
		key, value, ok, err := reader.Next(it.ctx)
		if err != nil {
			fetch.err = err
			return
		}
		if !ok {
			fetch.err = fmt.Errorf("batch %s ends before key %d", batch.ObjectName(), last)
			return
		}
		select {
		case fetch.values <- fetchedValue{key: key, value: value}:
		case <-it.ctx.Done():
			return
		}
		if key == last {
			return
		}
	}
}
