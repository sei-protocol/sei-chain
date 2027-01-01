// Package types defines the interfaces of a data lake.
package types

import (
	"context"
)

// This object can be used to write to a data lake, whose keys form one contiguous range. A DataLakeReader reads the
// values back.
//
// A writer is meant to stay open for as long as keys are written to it. Put() may return before its write is crash
// durable. Every key below GetDurableWatermark() is crash durable. The caller is responsible for the crash durability
// of every key at or above GetDurableWatermark(), and, after a crash, for rewriting every key from the reopened
// writer's GetDurableWatermark() onward. Close() blocks until every accepted write is crash durable.
//
// Treat any error a method returns as fatal.
//
// There is no Flush(). Objects in the backing store can be replaced but not appended to, so each flush would rewrite
// the open batch's file in full.
//
// All methods are safe to call concurrently. Byte slices passed to its methods are not safe to modify.
type DataLakeWriter interface {
	// Writes the value for the provided key. Keys must be written sequentially without gaps. At restart, it is
	// permitted to re-write keys already written as long as the writes within a single session are written
	// sequentially without gaps. When keys are rewritten in this way, it is critical that the value is identical to
	// the previous value. The first key written to a new data lake may be any key. Returns once the write is
	// accepted; the write becomes crash durable later.
	Put(
		ctx context.Context,
		key uint64,
		value []byte,
	) error

	// Removes every key below the provided key. A crash before Close() returns may restore the removed keys. A
	// writer may remove only some of those keys or none, so callers prune again with later keys.
	PruneBelow(
		ctx context.Context,
		// The lowest key to keep. Must not exceed the highest key.
		key uint64,
	) error

	// Returns the durable watermark: every key strictly less than it is crash durable.
	GetDurableWatermark(ctx context.Context) (uint64, error)

	// Returns the deletion watermark: the lowest key whose value may still exist in the backing store.
	GetDeletionWatermark(ctx context.Context) (uint64, error)

	// Returns the lowest key in the data lake, whether or not it is crash durable yet.
	GetFirstKey(ctx context.Context) (
		key uint64,
		// False if the data lake is empty.
		ok bool,
		err error,
	)

	// Makes every write accepted before the call crash durable, then releases the writer's resources. Closing is
	// expensive: open a writer once and close it only when writing stops.
	Close(ctx context.Context) error
}

// This object can be used to read from a data lake. Its view of the data lake is fixed when it is opened: the keys
// from the first key up to the durable watermark at that time. Reading a single key may be slow, so an iterator is
// the efficient way to read many values.
//
// All methods are safe to call concurrently. Byte slices returned by its methods or its iterators are not safe to
// modify.
type DataLakeReader interface {
	// Returns the lowest key in the reader's view.
	GetFirstKey() (
		key uint64,
		// False if the view holds no key.
		ok bool,
	)

	// Returns the highest key in the reader's view.
	GetHighestKey() (
		key uint64,
		// False if the view holds no key.
		ok bool,
	)

	// Returns the value for the provided key. A key in the reader's view is found unless it has since been pruned
	// or rolled back, which fails the read; any other key is not found.
	Get(
		ctx context.Context,
		key uint64,
	) (
		value []byte,
		// False if the key was not found.
		ok bool,
		err error,
	)

	// Reports whether the value for the provided key is present in the backing store. Returns false for a key
	// outside the reader's view, and for a key whose value is missing.
	Has(
		ctx context.Context,
		key uint64,
	) (bool, error)

	// Returns an iterator, in ascending key order, over the keys in the reader's view from startKey. It reads and
	// decodes values in the background ahead of its position.
	Iterator(
		ctx context.Context,
		// The first key visited if present, otherwise the next present key.
		startKey uint64,
	) (DataLakeIterator, error)

	// Releases the reader's resources.
	Close() error
}
