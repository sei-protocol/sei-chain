package seqlake

import (
	"context"
	"errors"
	"fmt"
	"sync"

	"github.com/klauspost/compress/zstd"
	datalaketypes "github.com/sei-protocol/sei-chain/sei-db/datalake/types"
	"github.com/sei-protocol/sei-chain/sei-db/db_engine/seqlake/lakecommon"
)

var _ datalaketypes.DataLakeIterator = (*storeIterator)(nil)

// storeIterator visits a store's keys in ascending order, from a start key up to an end key, reading up to
// config.IteratorQueueSize values ahead in the background.
type storeIterator struct {
	// The store's part of the bucket.
	storeBucket *storeBucket

	// Decompresses the batch files' zstd values.
	decoder *zstd.Decoder

	// The store's configuration.
	config DataLakeConfig

	// The batch size history covering every key the iterator may visit.
	history BatchHistory

	// One above the highest key the iterator visits.
	end uint64

	// The sequence number of the metadata the iterator's keys were read from.
	minSequenceNumber uint64

	// The decoded values ahead of the iterator, in key order, ending with the failure that ended the read if one
	// did.
	// Closed once the decode goroutine exits.
	values chan fetchedValue

	// Ends the goroutines when the iterator closes.
	ctx context.Context

	// Cancels ctx.
	cancel context.CancelFunc

	// Tracks the fetch and decode goroutines, which Close() waits for.
	goroutines sync.WaitGroup

	// The failure that ended the iteration, returned by every later call to Next(), or nil.
	failure error

	// The current key.
	key uint64

	// The current value.
	value []byte

	// True while the iterator is on a key.
	positioned bool
}

// storedValue is one value the fetch goroutine read, still stored with its batch file's compression, or the failure
// that ended the fetch.
type storedValue struct {
	// The value's key.
	key uint64

	// The value as stored.
	stored []byte

	// The compression of the batch file the value was read from.
	compression lakecommon.CompressionSchema

	// The failure that ended the fetch, in which case the other fields are unset.
	err error
}

// fetchedValue is one decoded value, or the failure that ended the iteration.
type fetchedValue struct {
	// The value's key.
	key uint64

	// The value.
	value []byte

	// The failure that ended the iteration, in which case the other fields are unset.
	err error
}

// Returns an iterator over the store's keys from startKey up to end, which starts reading ahead at once. The caller
// must Close() it.
func newStoreIterator(
	// Bounds the iterator's background reads: once it ends, the iteration fails.
	ctx context.Context,
	// The store's part of the bucket.
	storeBucket *storeBucket,
	// Decompresses the batch files' zstd values.
	decoder *zstd.Decoder,
	config DataLakeConfig,
	// Covers every key from startKey up to end.
	history BatchHistory,
	// One above the highest key visited.
	end uint64,
	// The sequence number of the metadata the keys were read from. A missing batch file is explained against it.
	minSequenceNumber uint64,
	// The first key visited.
	startKey uint64,
) *storeIterator {
	ctx, cancel := context.WithCancel(ctx)
	it := &storeIterator{
		storeBucket:       storeBucket,
		decoder:           decoder,
		config:            config,
		history:           history,
		end:               end,
		minSequenceNumber: minSequenceNumber,
		values:            make(chan fetchedValue, config.IteratorQueueSize),
		ctx:               ctx,
		cancel:            cancel,
	}
	storedValues := make(chan storedValue, 1)
	it.goroutines.Add(2)
	go func() {
		defer it.goroutines.Done()
		it.fetchGoroutine(startKey, storedValues)
	}()
	go func() {
		defer it.goroutines.Done()
		it.decodeGoroutine(storedValues)
	}()
	return it
}

// Next advances to the next key. See datalaketypes.DataLakeIterator.
func (it *storeIterator) Next(ctx context.Context) (bool, error) {
	if it.failure != nil {
		return false, fmt.Errorf("advance iterator: %w", it.failure)
	}
	if err := ctx.Err(); err != nil {
		return false, fmt.Errorf("advance iterator: %w", err)
	}
	select {
	case fetched, ok := <-it.values:
		it.positioned = false
		if !ok {
			return false, nil
		}
		if fetched.err != nil {
			it.failure = fetched.err
			return false, fmt.Errorf("advance iterator: %w", fetched.err)
		}
		it.key = fetched.key
		it.value = fetched.value
		it.positioned = true
		return true, nil
	case <-ctx.Done():
		return false, fmt.Errorf("advance iterator: %w", ctx.Err())
	}
}

// Key returns the current key. See datalaketypes.DataLakeIterator.
func (it *storeIterator) Key() uint64 {
	return it.key
}

// Value returns the value at the current key. See datalaketypes.DataLakeIterator.
func (it *storeIterator) Value(context.Context) ([]byte, error) {
	if !it.positioned {
		return nil, errors.New("iterator is not on a key")
	}
	return it.value, nil
}

// Close stops the iterator's background reads and waits for them to end. See datalaketypes.DataLakeIterator.
func (it *storeIterator) Close() error {
	it.cancel()
	it.goroutines.Wait()
	it.value = nil
	return nil
}

// fetchGoroutine reads the stored values of the view's keys from startKey, one batch file after another, into
// storedValues, followed by the failure that ends the read if one does. It closes storedValues when it exits.
func (it *storeIterator) fetchGoroutine(startKey uint64, storedValues chan<- storedValue) {
	defer close(storedValues)
	for key := startKey; key < it.end; {
		next, err := it.fetchBatch(key, storedValues)
		if err != nil {
			select {
			case storedValues <- storedValue{err: err}:
			case <-it.ctx.Done():
			}
			return
		}
		key = next
	}
}

// fetchBatch reads the stored values of the batch holding the provided key into storedValues, from that key to the
// batch's last key in the view, and returns the key after the last one read.
func (it *storeIterator) fetchBatch(first uint64, storedValues chan<- storedValue) (uint64, error) {
	batch, ok := it.history.BatchOf(first)
	if !ok {
		return 0, fmt.Errorf("no batch holds key %d", first)
	}
	last := min(batch.Last, it.end-1)
	reader, found, err := openBatchFileReader(it.ctx, it.storeBucket, it.config, batch, first)
	if err != nil {
		return 0, fmt.Errorf("read key %d: %w", first, err)
	}
	if !found {
		_, err := explainMissingBatchFile(it.ctx, it.storeBucket, first, it.minSequenceNumber)
		return 0, fmt.Errorf("read key %d: %w", first, err)
	}
	// The batch file is only read, so closing it cannot lose anything.
	defer func() { _ = reader.Close() }()
	for {
		key, stored, ok, err := reader.Next(it.ctx)
		if err != nil {
			return 0, fmt.Errorf("read key %d: %w", reader.NextKey(), err)
		}
		if !ok {
			return 0, fmt.Errorf("batch %s ends before key %d", batch.FileName(), last)
		}
		select {
		case storedValues <- storedValue{key: key, stored: stored, compression: reader.Compression()}:
		case <-it.ctx.Done():
			return 0, fmt.Errorf("read key %d: %w", key, it.ctx.Err())
		}
		if key == last {
			return last + 1, nil
		}
	}
}

// decodeGoroutine decompresses each value in storedValues into values, in order, stopping after the first failure. It
// closes values when it exits.
func (it *storeIterator) decodeGoroutine(storedValues <-chan storedValue) {
	defer close(it.values)
	for next := range storedValues {
		fetched := fetchedValue{key: next.key, err: next.err}
		if next.err == nil {
			value, err := decompressValue(it.decoder, next.compression, next.stored, it.config.MaxValueSize)
			if err != nil {
				fetched = fetchedValue{err: fmt.Errorf("decode key %d: %w", next.key, err)}
			} else {
				fetched.value = value
			}
		}
		select {
		case it.values <- fetched:
		case <-it.ctx.Done():
			return
		}
		if fetched.err != nil {
			return
		}
	}
}
