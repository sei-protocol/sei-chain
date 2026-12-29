package sparselake

import (
	"context"
	"errors"
	"fmt"
	"io"
	"slices"

	"gocloud.dev/blob"

	datalaketypes "github.com/sei-protocol/sei-chain/sei-db/datalake/types"
	"github.com/sei-protocol/sei-chain/sei-db/db_engine/seqlake/lakecommon"
)

var _ datalaketypes.SparseDataLakeReader = (*sparseDataLakeReader)(nil)

// sparseDataLakeReader is a datalaketypes.SparseDataLakeReader over one sparse store's part of a bucket, whose view of
// the store is the keys listed when it was opened.
type sparseDataLakeReader struct {
	// The bucket named by the config.
	bucket *blob.Bucket

	// The store's part of the bucket.
	storeBucket *storeBucket

	// The store's configuration.
	config SparseDataLakeConfig

	// The keys in the reader's view, in ascending order.
	keys []uint64
}

// Opens the sparse store named storeName in the bucket the provided config names, for reading. Its view is the store's
// keys at or above the scheduled deletion watermark, leaving out the keys a rollback in progress is removing.
func OpenSparseDataLakeReader(
	ctx context.Context,
	// Names the store within the bucket. Must match ^[a-zA-Z0-9_-]+$.
	storeName string,
	config SparseDataLakeConfig,
) (
	lake datalaketypes.SparseDataLakeReader,
	// False if the store has no metadata file, in which case no reader is returned.
	found bool,
	err error,
) {
	if !lakecommon.StoreNameRegex.MatchString(storeName) {
		return nil, false, fmt.Errorf("invalid store name %q, must match %s",
			storeName, lakecommon.StoreNameRegex)
	}
	bucket, err := openBucket(ctx, config)
	if err != nil {
		return nil, false, fmt.Errorf("open the bucket of store %q: %w", storeName, err)
	}
	storeBucket := newStoreBucket(bucket, storeName)
	defer func() {
		if lake == nil {
			if closeErr := bucket.Close(); closeErr != nil {
				err = errors.Join(err, fmt.Errorf("close bucket: %w", closeErr))
			}
		}
	}()

	metadata, found, err := loadStoreMetadata(ctx, storeBucket)
	if err != nil {
		return nil, false, fmt.Errorf("read store %q: %w", storeName, err)
	}
	if !found {
		return nil, false, nil
	}
	keys, err := storeBucket.ListKeys(ctx)
	if err != nil {
		return nil, false, fmt.Errorf("list the keys of store %q: %w", storeName, err)
	}
	first, _ := slices.BinarySearch(keys, metadata.ScheduledDeletionWatermark())
	end := len(keys)
	if metadata.RollbackInProgress() {
		end, _ = slices.BinarySearch(keys, metadata.RollbackWatermark())
	}
	lake = &sparseDataLakeReader{
		bucket:      bucket,
		storeBucket: storeBucket,
		config:      config,
		keys:        keys[first:max(first, end)],
	}
	return lake, true, nil
}

// GetFirstKey returns the lowest key in the reader's view. See datalaketypes.SparseDataLakeReader.
func (l *sparseDataLakeReader) GetFirstKey() (uint64, bool) {
	if len(l.keys) == 0 {
		return 0, false
	}
	return l.keys[0], true
}

// GetHighestKey returns the highest key in the reader's view. See datalaketypes.SparseDataLakeReader.
func (l *sparseDataLakeReader) GetHighestKey() (uint64, bool) {
	if len(l.keys) == 0 {
		return 0, false
	}
	return l.keys[len(l.keys)-1], true
}

// Returns every key in the reader's view, in ascending order. See datalaketypes.SparseDataLakeReader.
func (l *sparseDataLakeReader) GetKeys() []uint64 {
	return slices.Clone(l.keys)
}

// Returns the value for the provided key, read whole. See datalaketypes.SparseDataLakeReader.
func (l *sparseDataLakeReader) Get(ctx context.Context, key uint64) ([]byte, bool, error) {
	if !l.inView(key) {
		return nil, false, nil
	}
	value, ok, err := readValue(ctx, l.storeBucket, key, l.config)
	if err != nil {
		return nil, false, fmt.Errorf("get key %d: %w", key, err)
	}
	return value, ok, nil
}

// Returns a reader over the value for the provided key. See datalaketypes.SparseDataLakeReader.
func (l *sparseDataLakeReader) GetStream(ctx context.Context, key uint64) (io.ReadCloser, bool, error) {
	if !l.inView(key) {
		return nil, false, nil
	}
	value, ok, err := openValueStream(ctx, l.storeBucket, key, l.config)
	if err != nil {
		return nil, false, fmt.Errorf("get stream of key %d: %w", key, err)
	}
	return value, ok, nil
}

// Reports whether the provided key exists. See datalaketypes.SparseDataLakeReader.
func (l *sparseDataLakeReader) Has(ctx context.Context, key uint64) (bool, error) {
	if !l.inView(key) {
		return false, nil
	}
	exists, err := l.storeBucket.Has(ctx, key)
	if err != nil {
		return false, fmt.Errorf("has key %d: %w", key, err)
	}
	return exists, nil
}

// Iterator returns an iterator over the reader's view. See datalaketypes.SparseDataLakeReader.
func (l *sparseDataLakeReader) Iterator(
	_ context.Context,
	startKey uint64,
	reverse bool,
) (datalaketypes.DataLakeIterator, error) {
	return newStoreIterator(l.storeBucket, l.config, l.keys, startKey, reverse), nil
}

// Close closes the bucket. See datalaketypes.SparseDataLakeReader.
func (l *sparseDataLakeReader) Close() error {
	if err := l.bucket.Close(); err != nil {
		return fmt.Errorf("close bucket: %w", err)
	}
	return nil
}

// Reports whether the provided key is one of the keys in the reader's view.
func (l *sparseDataLakeReader) inView(key uint64) bool {
	_, found := slices.BinarySearch(l.keys, key)
	return found
}
