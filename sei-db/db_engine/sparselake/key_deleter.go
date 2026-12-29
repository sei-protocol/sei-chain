package sparselake

import (
	"context"
	"errors"
	"fmt"
	"math"
	"sync/atomic"
)

// keyDeleter deletes, on its own goroutine, the value files of the keys it is handed, one batch of keys at a time.
// Goroutine safe.
type keyDeleter struct {
	// The store's part of the bucket.
	storeBucket *storeBucket

	// Hands a batch to the deletion goroutine, which receives only while it holds no keys.
	batches chan deleteBatch

	// Receives a value once the deletion goroutine has taken a batch and published its lowest key.
	taken chan struct{}

	// The lowest key handed to the deleter whose value file may still exist, or math.MaxUint64 if there is none.
	// Written only by the deletion goroutine.
	lowestUndeleted atomic.Uint64

	// Receives the failure that stopped the deletion goroutine.
	failure chan error

	// The context of every delete. Cancelled by Close().
	ctx context.Context

	// Cancels ctx.
	cancel context.CancelFunc

	// Closed when the deletion goroutine exits.
	done chan struct{}
}

// deleteBatch is a batch of keys whose value files are to be deleted.
type deleteBatch struct {
	// The keys, in ascending order.
	keys []uint64

	// Receives the outcome once every key is deleted. Nil unless the batch was sent by Drain().
	drained chan error
}

// newKeyDeleter returns a running deleter holding no keys. The caller must Close() it.
func newKeyDeleter(storeBucket *storeBucket) *keyDeleter {
	ctx, cancel := context.WithCancel(context.Background())
	d := &keyDeleter{
		storeBucket: storeBucket,
		batches:     make(chan deleteBatch),
		taken:       make(chan struct{}),
		failure:     make(chan error, 1),
		ctx:         ctx,
		cancel:      cancel,
		done:        make(chan struct{}),
	}
	d.lowestUndeleted.Store(math.MaxUint64)
	go d.deletionGoroutine()
	return d
}

// Offer hands the deleter the provided keys, given in ascending order, if it holds no keys, and reports whether it
// took them. Never waits for a delete.
func (d *keyDeleter) Offer(keys []uint64) bool {
	select {
	case d.batches <- deleteBatch{keys: keys}:
		<-d.taken
		return true
	default:
		return false
	}
}

// Drain hands the deleter the provided keys, given in ascending order, and waits until every key it holds is deleted.
func (d *keyDeleter) Drain(keys []uint64) error {
	batch := deleteBatch{keys: keys, drained: make(chan error, 1)}
	select {
	case d.batches <- batch:
		<-d.taken
	case <-d.done:
		return d.stoppedError()
	}
	select {
	case err := <-batch.drained:
		return err
	case <-d.done:
		return d.stoppedError()
	}
}

// LowestUndeleted returns the lowest key handed to the deleter whose value file may still exist, and false if
// there is none.
func (d *keyDeleter) LowestUndeleted() (uint64, bool) {
	key := d.lowestUndeleted.Load()
	return key, key != math.MaxUint64
}

// Failure returns a channel that receives the failure that stopped the deleter.
func (d *keyDeleter) Failure() <-chan error {
	return d.failure
}

// Close stops the deleter, abandoning the delete in progress.
func (d *keyDeleter) Close() {
	d.cancel()
	<-d.done
}

// stoppedError returns why the deletion goroutine exited.
func (d *keyDeleter) stoppedError() error {
	select {
	case err := <-d.failure:
		return fmt.Errorf("the deleter failed: %w", err)
	default:
		return errors.New("the deleter is closed")
	}
}

// deletionGoroutine deletes each batch it takes, until the deleter is closed or a delete fails.
func (d *keyDeleter) deletionGoroutine() {
	defer close(d.done)
	for {
		select {
		case <-d.ctx.Done():
			return
		case batch := <-d.batches:
			// Published before the sender continues, so no key it handed over goes unaccounted for.
			if len(batch.keys) > 0 {
				d.lowestUndeleted.Store(batch.keys[0])
			}
			d.taken <- struct{}{}
			err := d.deleteKeys(batch.keys)
			if batch.drained != nil {
				batch.drained <- err
			}
			if err != nil {
				d.failure <- err
				return
			}
		}
	}
}

// deleteKeys deletes the value files of the provided keys, in ascending order.
func (d *keyDeleter) deleteKeys(keys []uint64) error {
	for i, key := range keys {
		if err := d.storeBucket.Delete(d.ctx, key); err != nil {
			return fmt.Errorf("delete key %d: %w", key, err)
		}
		next := uint64(math.MaxUint64)
		if i+1 < len(keys) {
			next = keys[i+1]
		}
		d.lowestUndeleted.Store(next)
	}
	return nil
}
