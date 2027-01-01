package seqlake

import (
	"bytes"
	"context"
	"fmt"
	"sync"
)

// catchUpComparator checks, in the background, that values put again below the durable watermark match the stored
// ones. Keys must be put again in ascending order. Not goroutine safe.
type catchUpComparator struct {
	// Reads the stored values, from the first key put again. Used only by the comparator's goroutine.
	iterator *storeIterator

	// Values to compare and barriers, in the order they were put.
	items chan catchUpItem

	// Receives the comparator's failure, once.
	failure chan error

	// Holds one above the highest key compared, replaced after each comparison.
	progress chan uint64

	// No queued key below it is waiting to be compared. Used only by the caller's goroutine.
	uncompared uint64

	// One above the highest key queued. Used only by the caller's goroutine.
	queuedEnd uint64

	// Ends the comparisons when the comparator closes.
	ctx context.Context

	// Cancels ctx.
	cancel context.CancelFunc

	// Tracks the comparator's goroutine.
	goroutineCount sync.WaitGroup
}

// catchUpItem is a value to compare or, when barrier is set, a barrier.
type catchUpItem struct {
	// The key put again.
	key uint64

	// The value put again.
	value []byte

	// For a barrier, closed once every item before it has been handled.
	barrier chan struct{}
}

// Returns a running comparator that reads stored values through the provided iterator, which it takes ownership of.
// Compare() and Barrier() block while bufferSize values are waiting. The caller must Close() it.
func newCatchUpComparator(
	// Bounds the comparator's lifetime: once it ends, the comparison fails.
	ctx context.Context,
	// Visits the stored values from startKey.
	iterator *storeIterator,
	// The first key that will be queued.
	startKey uint64,
	bufferSize int,
) *catchUpComparator {
	ctx, cancel := context.WithCancel(ctx)
	c := &catchUpComparator{
		iterator:   iterator,
		items:      make(chan catchUpItem, bufferSize),
		failure:    make(chan error, 1),
		progress:   make(chan uint64, 1),
		uncompared: startKey,
		queuedEnd:  startKey,
		ctx:        ctx,
		cancel:     cancel,
	}
	c.goroutineCount.Add(1)
	go func() {
		defer c.goroutineCount.Done()
		c.compareGoroutine()
	}()
	return c
}

// Queues the provided value, put again for the provided key, for comparison with the stored value, waiting while the
// queue is full.
func (c *catchUpComparator) Compare(key uint64, value []byte) {
	c.queuedEnd = max(c.queuedEnd, key+1)
	c.items <- catchUpItem{key: key, value: value}
}

// LowestUncompared returns a key no higher than any queued key still waiting to be compared, and false if every queued
// key has been compared.
func (c *catchUpComparator) LowestUncompared() (uint64, bool) {
	select {
	case next := <-c.progress:
		c.uncompared = next
	default:
	}
	return c.uncompared, c.uncompared < c.queuedEnd
}

// Barrier returns a channel closed once every value queued before the call has been compared, or abandoned.
func (c *catchUpComparator) Barrier() <-chan struct{} {
	barrier := make(chan struct{})
	c.items <- catchUpItem{barrier: barrier}
	return barrier
}

// Failure returns a channel that receives the first mismatch or failed read, once.
func (c *catchUpComparator) Failure() <-chan error {
	return c.failure
}

// Close stops the comparator, abandoning the comparisons not yet made. Nothing may be queued during or after the call.
func (c *catchUpComparator) Close() {
	c.cancel()
	close(c.items)
	c.goroutineCount.Wait()
	_ = c.iterator.Close()
}

// compareGoroutine handles queued items until the comparator closes, stopping its comparisons at the first failure.
func (c *catchUpComparator) compareGoroutine() {
	failed := false
	for item := range c.items {
		if item.barrier != nil {
			close(item.barrier)
			continue
		}
		if failed || c.ctx.Err() != nil {
			continue
		}
		if err := c.compare(item); err != nil {
			failed = true
			c.failure <- err
			continue
		}
		// This goroutine is the only sender, so once any progress not yet received is taken, the send cannot
		// block.
		select {
		case <-c.progress:
		default:
		}
		c.progress <- item.key + 1
	}
}

// compare compares the value of item with the stored value at its key, moving the iterator past any keys before it.
func (c *catchUpComparator) compare(item catchUpItem) error {
	for {
		ok, err := c.iterator.Next(c.ctx)
		if err != nil {
			if c.ctx.Err() != nil {
				return fmt.Errorf("comparison of key %d abandoned: %w", item.key, c.ctx.Err())
			}
			return fmt.Errorf("read the stored value of key %d to compare the value put again: %w",
				item.key, err)
		}
		if !ok {
			return fmt.Errorf("key %d was put again, but no stored value remains at or above it", item.key)
		}
		if c.iterator.Key() >= item.key {
			break
		}
	}
	if c.iterator.Key() > item.key {
		return fmt.Errorf("key %d was put again after a higher key, but keys put again must ascend", item.key)
	}
	stored, err := c.iterator.Value(c.ctx)
	if err != nil {
		return fmt.Errorf("read the stored value of key %d to compare the value put again: %w", item.key, err)
	}
	if !bytes.Equal(stored, item.value) {
		return fmt.Errorf("key %d was put again with a %d byte value that differs from the %d byte value "+
			"stored", item.key, len(item.value), len(stored))
	}
	return nil
}
