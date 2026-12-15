package types

import (
	"context"
	"io"
)

// This object can be used to write to a sparse data lake, whose keys ascend but may skip. A value can be written as
// a stream, so it need not fit in memory. A SparseDataLakeReader reads the values back.
//
// All methods are safe to call concurrently. Byte slices passed to its methods are not safe to modify.
type SparseDataLakeWriter interface {
	// Writes the value for the provided key. Returns once the write is accepted; the write becomes crash durable
	// later.
	Put(
		ctx context.Context,
		// Must be above every key in the data lake and every key deleted from it. A completed rollback forgets
		// every deletion above the highest key it leaves in the data lake, or, if it leaves none, every
		// deletion at or above its watermark.
		key uint64,
		value []byte,
	) error

	// Writes the bytes read from the provided stream as the value for the provided key. Returns once the write is
	// accepted; the write becomes crash durable later. A failure of the stream is a background write failure.
	PutStream(
		ctx context.Context,
		// Must be as Put() requires.
		key uint64,
		// Read in the background, possibly more than once: Reset() is called before each read after the first.
		// Closed by the data lake when it is done with it. Must not be used by the caller after the call.
		value DataLakeStream,
	) error

	// Removes the provided key. Deleting an absent key does nothing. A crash before Close() returns may restore the
	// key.
	Delete(
		ctx context.Context,
		// Must not be the highest key.
		key uint64,
	) error

	// Removes every key below the provided key. A crash before Close() returns may restore the removed keys.
	PruneBelow(
		ctx context.Context,
		// The lowest key to keep. Must not exceed the highest key.
		key uint64,
	) error

	// Returns the durable watermark: every accepted write to a key strictly less than it is crash durable.
	GetDurableWatermark() uint64

	// Returns the deletion watermark: the lowest key whose object may still exist in the backing store. Every
	// deleted key below it is gone from the backing store.
	GetDeletionWatermark() uint64

	// Returns the lowest key in the data lake, whether or not it is crash durable yet.
	GetFirstKey() (
		key uint64,
		// False if the data lake is empty.
		ok bool,
	)

	// Returns every key written and not deleted, in ascending order, whether or not it is crash durable yet.
	GetKeys(ctx context.Context) ([]uint64, error)

	// Makes every accepted write crash durable, then releases the writer's resources.
	Close() error
}

// This object can be used to read from a sparse data lake. Its view of the data lake is fixed when it is opened: the
// keys the data lake held at that time.
//
// All methods are safe to call concurrently. Byte slices returned by its methods or its iterators are not safe to
// modify.
type SparseDataLakeReader interface {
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

	// Returns every key in the reader's view, in ascending order.
	GetKeys() []uint64

	// Returns the value for the provided key, read whole. A key in the reader's view is found unless it has since
	// been deleted or pruned.
	Get(
		ctx context.Context,
		key uint64,
	) (
		value []byte,
		// False if the key was not found.
		ok bool,
		err error,
	)

	// Returns a reader over the value for the provided key, so the value need not fit in memory. A key in the
	// reader's view is found unless it has since been deleted or pruned.
	GetStream(
		ctx context.Context,
		key uint64,
	) (
		// Must be closed by the caller when the key was found.
		value io.ReadCloser,
		// False if the key was not found.
		ok bool,
		err error,
	)

	// Reports whether the provided key exists. A key in the reader's view exists unless it has since been deleted
	// or pruned.
	Has(
		ctx context.Context,
		key uint64,
	) (bool, error)

	// Returns an iterator, in key order, over the keys in the reader's view. It reads each value only when asked
	// for it.
	Iterator(
		ctx context.Context,
		// The first key visited if present, otherwise the next present key in the direction of iteration.
		startKey uint64,
		// If true, keys are visited in descending order, otherwise ascending.
		reverse bool,
	) (DataLakeIterator, error)

	// Releases the reader's resources.
	Close() error
}
