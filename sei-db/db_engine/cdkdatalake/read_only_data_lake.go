package cdkdatalake

import (
	"context"
	"errors"
	"fmt"
	"math"
	"slices"
	"strings"

	"gocloud.dev/blob"

	"github.com/sei-protocol/sei-chain/sei-db/common/threading"
	datalaketypes "github.com/sei-protocol/sei-chain/sei-db/datalake/types"
	"github.com/sei-protocol/sei-chain/sei-tendermint/libs/utils"
)

// ReadOnlyDataLake reads one store's part of a bucket and never writes to it. Its view of the store is the metadata
// read when it was opened.
type ReadOnlyDataLake struct {
	// The bucket named by the config.
	bucket *blob.Bucket

	// Performs the reads, retrying transient failures.
	reader *bucketReader

	// Decompresses the values the reader gets whole.
	pool threading.Pool

	// Whether the lake created pool, in which case Close() closes it.
	ownsPool bool

	// The store's keys per the metadata read at open.
	topology keyTopology

	// The number of values a prefetching iterator fetches ahead of its position.
	prefetchDepth int
}

// OpenReadOnlyDataLake opens the store named storeName in the bucket named by config, for reading.
func OpenReadOnlyDataLake(
	ctx context.Context,
	// Names the store within the bucket. Must match ^[a-zA-Z0-9_-]+$.
	storeName string,
	config DataLakeConfig,
	// Decompresses the values got whole. Must stay open until Close() returns. When None, the lake runs a
	// single-worker pool of its own.
	pool utils.Option[threading.Pool],
) (
	lake *ReadOnlyDataLake,
	// False if the store has no metadata object, in which case lake is nil.
	found bool,
	err error,
) {
	if !storeNameRegex.MatchString(storeName) {
		return nil, false, fmt.Errorf("invalid store name %q, must match %s", storeName, storeNameRegex)
	}
	bucket, err := openBucket(ctx, config)
	if err != nil {
		return nil, false, fmt.Errorf("open the bucket of store %q: %w", storeName, err)
	}
	readPool, given := pool.Get()
	if !given {
		readPool = threading.NewFixedPool("cdkdatalake-compression", 1, 1)
	}
	codec, err := newDataObjectCodec(config, readPool)
	if err != nil {
		if !given {
			readPool.Close()
		}
		err = fmt.Errorf("create the codec of store %q: %w", storeName, err)
		return nil, false, errors.Join(err, bucket.Close())
	}
	reader := newBucketReader(context.Background(), newStoreBucket(bucket, storeName), config, codec)
	lake = &ReadOnlyDataLake{
		bucket:        bucket,
		reader:        reader,
		pool:          readPool,
		ownsPool:      !given,
		prefetchDepth: config.PrefetchDepth,
	}

	topology, found, err := loadReadOnlyTopology(ctx, reader)
	if err != nil {
		err = fmt.Errorf("read store %q: %w", storeName, err)
		return nil, false, errors.Join(err, lake.Close())
	}
	if !found {
		return nil, false, lake.Close()
	}
	lake.topology = topology
	return lake, true, nil
}

// loadReadOnlyTopology returns the store's keys per its metadata, as they will be once a pending rollback finishes.
// In a store that allows gaps, the keys are the objects listed within the metadata's range.
func loadReadOnlyTopology(
	ctx context.Context,
	reader *bucketReader,
) (
	topology keyTopology,
	// False if the store has no metadata object.
	found bool,
	err error,
) {
	metadata, found, err := loadStoreMetadata(ctx, reader)
	if err != nil {
		return keyTopology{}, false, fmt.Errorf("load metadata: %w", err)
	}
	if !found {
		return keyTopology{}, false, nil
	}
	if metadata.RollbackInProgress() {
		// Every key at or above the rollback watermark is treated as if it was deleted, even if the physical
		// object still awaits deletion.
		watermark := metadata.RollbackWatermark()
		view := newStoreMetadata(metadata.AllowGaps())
		err := view.SetWatermarks(
			min(metadata.ScheduledDeletionWatermark(), watermark),
			min(metadata.DeletionWatermark(), watermark),
			min(metadata.DurableWatermark(), watermark),
		)
		if err != nil {
			return keyTopology{}, false, fmt.Errorf("build the view of the pending rollback: %w", err)
		}
		metadata = view
	}
	topology = metadata.KeyTopology()
	if topology.IsComplete() {
		return topology, true, nil
	}

	first, last, _ := topology.Range()
	iterator, err := reader.Iterator(true, topology, last, true, 0)
	if err != nil {
		return keyTopology{}, false, fmt.Errorf("create key iterator: %w", err)
	}
	defer func() { _ = iterator.Close() }()
	var keys []uint64
	for {
		ok, err := iterator.Next(ctx)
		if err != nil {
			return keyTopology{}, false, fmt.Errorf("list keys: %w", err)
		}
		if !ok || iterator.Key() < first {
			break
		}
		keys = append(keys, iterator.Key())
	}
	// The listing visits keys from highest to lowest, and a topology's keys are ascending.
	slices.Reverse(keys)
	return topology.WithKeys(keys), true, nil
}

// GetFirstKey returns the lowest key in the store. See datalaketypes.DataLake.
func (l *ReadOnlyDataLake) GetFirstKey() (
	key uint64,
	// False if the store is empty.
	ok bool,
) {
	if l.topology.AllowGaps() {
		keys := l.topology.Keys()
		if len(keys) == 0 {
			return 0, false
		}
		return keys[0], true
	}
	first, _, ok := l.topology.Range()
	return first, ok
}

// GetHighestKey returns the highest key in the store.
func (l *ReadOnlyDataLake) GetHighestKey() (
	key uint64,
	// False if the store is empty.
	ok bool,
) {
	if l.topology.AllowGaps() {
		keys := l.topology.Keys()
		if len(keys) == 0 {
			return 0, false
		}
		return keys[len(keys)-1], true
	}
	_, last, ok := l.topology.Range()
	return last, ok
}

// GapsAllowed reports whether the store allows gaps between its keys.
func (l *ReadOnlyDataLake) GapsAllowed() bool {
	return l.topology.AllowGaps()
}

// Iterator returns an iterator over the store's keys. See datalaketypes.DataLake.
func (l *ReadOnlyDataLake) Iterator(
	ctx context.Context,
	// The first key visited if present, otherwise the next present key in the direction of iteration.
	startKey uint64,
	// If true, values are fetched in the background ahead of the iterator. If false, each value is fetched when
	// requested.
	prefetchValues bool,
	// If true, keys are visited in descending order, otherwise ascending.
	reverse bool,
) (datalaketypes.DataLakeIterator, error) {
	prefetchDepth := 0
	if prefetchValues {
		prefetchDepth = l.prefetchDepth
	}
	iterator, err := l.reader.Iterator(false, l.topology, startKey, reverse, prefetchDepth)
	if err != nil {
		return nil, fmt.Errorf("create iterator: %w", err)
	}
	return iterator, nil
}

// Has reports whether key's object exists in the bucket.
func (l *ReadOnlyDataLake) Has(ctx context.Context, key uint64) (bool, error) {
	exists, err := l.reader.Has(ctx, key)
	if err != nil {
		return false, fmt.Errorf("has key %d: %w", key, err)
	}
	return exists, nil
}

// Close stops the reads, closes the pool if the lake created it, and closes the bucket.
func (l *ReadOnlyDataLake) Close() error {
	l.reader.Close()
	if l.ownsPool {
		// After the reader stops, since it submits to the pool until then.
		l.pool.Close()
	}
	if err := l.bucket.Close(); err != nil {
		return fmt.Errorf("close bucket: %w", err)
	}
	return nil
}

// ListStores returns the names of the stores in the bucket named by config, in ascending order. A store without a
// metadata object is not listed.
func ListStores(ctx context.Context, config DataLakeConfig) (stores []string, err error) {
	bucket, err := openBucket(ctx, config)
	if err != nil {
		return nil, fmt.Errorf("open the bucket: %w", err)
	}
	defer func() {
		if closeErr := bucket.Close(); closeErr != nil {
			err = errors.Join(err, fmt.Errorf("close bucket: %w", closeErr))
		}
	}()

	// A delimiter listing of the bucket root returns each top-level prefix once, as a directory.
	options := &blob.ListOptions{Delimiter: "/"}
	for pageToken := blob.FirstPageToken; len(pageToken) > 0; {
		var objects []*blob.ListObject
		var nextPageToken []byte
		for retries := 0; ; retries++ {
			objects, nextPageToken, err = bucket.ListPage(ctx, pageToken, listPageSize, options)
			if err == nil || !mayRetryBucketRead(ctx, config, err, retries) {
				break
			}
		}
		if err != nil {
			return nil, fmt.Errorf("list the bucket: %w", err)
		}
		for _, object := range objects {
			name := strings.TrimSuffix(object.Key, "/")
			if !object.IsDir || !storeNameRegex.MatchString(name) {
				continue
			}
			var found bool
			for retries := 0; ; retries++ {
				_, found, err = newStoreBucket(bucket, name).ReadMetadata(ctx)
				if err == nil || !mayRetryBucketRead(ctx, config, err, retries) {
					break
				}
			}
			if err != nil {
				return nil, fmt.Errorf("read the metadata of store %q: %w", name, err)
			}
			if found {
				stores = append(stores, name)
			}
		}
		pageToken = nextPageToken
	}
	slices.Sort(stores)
	return stores, nil
}

// mayRetryBucketRead reports whether a read that failed with err after retries retries may be attempted again,
// sleeping the backoff first if so.
func mayRetryBucketRead(ctx context.Context, config DataLakeConfig, err error, retries int) bool {
	return isRetryableCDKError(err) && config.mayRetry(retries) && sleepBackoff(ctx, config)
}

// ObjectName returns the name, within its store, of the object holding key.
func ObjectName(key uint64) string {
	return fmt.Sprintf("%0*d", inverseKeyLength, uint64(math.MaxUint64)-key)
}

// ParseObjectName returns the key held by the object named name within its store.
func ParseObjectName(name string) (uint64, error) {
	return parseInverseKey(name)
}
