package seqlake

import (
	"context"
	"fmt"
)

// batchCursor reads values at ascending keys on its caller's goroutine, keeping the object it reads open between
// calls, so that reading consecutive keys reads each object once. Not goroutine safe.
type batchCursor struct {
	// What the cursor reads.
	view readView

	// The reader of the object holding the key read last, or nil.
	current *batchObjectReader
}

// Returns a cursor over the provided view.
func newBatchCursor(view readView) *batchCursor {
	return &batchCursor{view: view}
}

// Returns the value for the provided key. Reading a key above the one read last continues the open object; any other
// key opens its object again.
func (c *batchCursor) ValueAt(ctx context.Context, key uint64) (
	value []byte,
	// True if the key's object is missing because the key has been pruned, in which case err describes it.
	pruned bool,
	err error,
) {
	if c.current != nil && (key < c.current.NextKey() || key > c.current.Batch().Last) {
		_ = c.current.Close()
		c.current = nil
	}
	if c.current == nil {
		batch, ok := c.view.history.BatchOf(key)
		if !ok {
			return nil, false, fmt.Errorf("no batch holds key %d", key)
		}
		reader, found, err := openBatchObjectReader(
			ctx, c.view.reader, c.view.decoder, c.view.config, batch, key)
		if err != nil {
			return nil, false, fmt.Errorf("read key %d: %w", key, err)
		}
		if !found {
			pruned, err := explainMissingObject(ctx, c.view.reader, key, c.view.minSequenceNumber)
			return nil, pruned, fmt.Errorf("read key %d: %w", key, err)
		}
		c.current = reader
	}
	for {
		readKey, value, ok, err := c.current.Next(ctx)
		if err != nil {
			return nil, false, fmt.Errorf("read key %d: %w", key, err)
		}
		if !ok {
			batch := c.current.Batch()
			return nil, false, fmt.Errorf("batch %s ends before key %d", batch.ObjectName(), key)
		}
		if readKey == key {
			return value, false, nil
		}
	}
}

// Close closes the object the cursor has open, if any.
func (c *batchCursor) Close() error {
	if c.current == nil {
		return nil
	}
	err := c.current.Close()
	c.current = nil
	if err != nil {
		return fmt.Errorf("close cursor: %w", err)
	}
	return nil
}
