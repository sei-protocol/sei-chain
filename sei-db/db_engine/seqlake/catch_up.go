package seqlake

import (
	"bytes"
	"context"
	"fmt"
	"sync"
)

// catchUpComparator compares, on a goroutine of its own, the values put again below the durable watermark with the
// stored ones, in the order they were put. It records the first mismatch or failed read. Not goroutine safe.
type catchUpComparator struct {
	// Reads the stored values.
	cursor *batchCursor

	// Values to compare and barriers, in the order they were put.
	items chan catchUpItem

	// Receives the comparator's failure, once.
	failure chan error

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

// Returns a comparator reading stored values through the provided view, with room for bufferSize items waiting for its
// goroutine.
func newCatchUpComparator(view readView, bufferSize int) *catchUpComparator {
	ctx, cancel := context.WithCancel(context.Background())
	c := &catchUpComparator{
		cursor:  newBatchCursor(view),
		items:   make(chan catchUpItem, bufferSize),
		failure: make(chan error, 1),
		ctx:     ctx,
		cancel:  cancel,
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
	c.items <- catchUpItem{key: key, value: value}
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
	_ = c.cursor.Close()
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
		}
	}
}

// compare compares the value of item with the stored value at its key. A key pruned since it was put is not compared.
func (c *catchUpComparator) compare(item catchUpItem) error {
	stored, pruned, err := c.cursor.ValueAt(c.ctx, item.key)
	if pruned {
		return nil
	}
	if err != nil {
		if c.ctx.Err() != nil {
			return fmt.Errorf("comparison of key %d abandoned: %w", item.key, c.ctx.Err())
		}
		return fmt.Errorf("read the stored value of key %d to compare the value put again: %w", item.key, err)
	}
	if !bytes.Equal(stored, item.value) {
		return fmt.Errorf("key %d was put again with a %d byte value that differs from the %d byte value "+
			"stored", item.key, len(item.value), len(stored))
	}
	return nil
}
