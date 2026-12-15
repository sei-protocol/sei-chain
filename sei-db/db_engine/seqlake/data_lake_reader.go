package seqlake

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"

	"gocloud.dev/blob"

	"github.com/sei-protocol/sei-chain/sei-db/common/threading"
	datalaketypes "github.com/sei-protocol/sei-chain/sei-db/datalake/types"
	"github.com/sei-protocol/sei-chain/sei-tendermint/libs/utils"
)

var _ datalaketypes.DataLakeReader = (*dataLakeReader)(nil)

// dataLakeReader is a datalaketypes.DataLakeReader over one store's part of a bucket, whose view of the store is the
// metadata read when it was opened.
type dataLakeReader struct {
	// The bucket named by the config.
	bucket *blob.Bucket

	// Opens objects and reads metadata, retrying transient failures.
	reader *bucketReader

	// Decompresses frames.
	codec *frameCodec

	// Runs the codec's decompression.
	pool threading.Pool

	// Whether the reader created pool, in which case Close() closes it.
	ownsPool bool

	// The store's configuration.
	config DataLakeConfig

	// The store's metadata as read at open.
	metadata storeMetadata
}

// Opens the store named storeName in the bucket the provided config names, for reading.
func OpenDataLakeReader(
	ctx context.Context,
	// Names the store within the bucket. Must match ^[a-zA-Z0-9_-]+$.
	storeName string,
	config DataLakeConfig,
	// Decompresses the frames read. Must stay open until Close() returns. When None, the reader runs a
	// single-worker pool of its own.
	pool utils.Option[threading.Pool],
) (
	lake datalaketypes.DataLakeReader,
	// False if the store has no metadata object, in which case no reader is returned.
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
	defer func() {
		if lake == nil {
			if closeErr := bucket.Close(); closeErr != nil {
				err = errors.Join(err, fmt.Errorf("close bucket: %w", closeErr))
			}
		}
	}()
	readPool, given := pool.Get()
	if !given {
		readPool = threading.NewFixedPool("cdkdatalake-compression", 1, 1)
		// Deferred before the reader is created, so it runs after the reader stops.
		defer func() {
			if lake == nil {
				readPool.Close()
			}
		}()
	}
	codec, err := newFrameCodec(config, readPool)
	if err != nil {
		return nil, false, fmt.Errorf("create the codec of store %q: %w", storeName, err)
	}
	reader := newBucketReader(context.Background(), newStoreBucket(bucket, storeName), config)
	defer func() {
		if lake == nil {
			reader.Close()
		}
	}()

	metadata, found, err := loadStoreMetadata(ctx, reader)
	if err != nil {
		return nil, false, fmt.Errorf("read store %q: %w", storeName, err)
	}
	if !found {
		return nil, false, nil
	}
	return &dataLakeReader{
		bucket:   bucket,
		reader:   reader,
		codec:    codec,
		pool:     readPool,
		ownsPool: !given,
		config:   config,
		metadata: metadata,
	}, true, nil
}

// GetFirstKey returns the lowest key in the reader's view. See datalaketypes.DataLakeReader.
func (l *dataLakeReader) GetFirstKey() (uint64, bool) {
	return l.metadata.ScheduledDeletionWatermark(), !l.metadata.IsEmpty()
}

// GetHighestKey returns the highest key in the reader's view. See datalaketypes.DataLakeReader.
func (l *dataLakeReader) GetHighestKey() (uint64, bool) {
	if l.metadata.IsEmpty() {
		return 0, false
	}
	return l.metadata.DurableWatermark() - 1, true
}

// Returns the value for the provided key, reading up to the whole object holding it. See
// datalaketypes.DataLakeReader.
func (l *dataLakeReader) Get(ctx context.Context, key uint64) (value []byte, ok bool, err error) {
	if key < l.metadata.ScheduledDeletionWatermark() || key >= l.metadata.DurableWatermark() {
		return nil, false, nil
	}
	cursor := newBatchCursor(l.view())
	defer func() { _ = cursor.Close() }()
	value, _, err = cursor.ValueAt(ctx, key)
	if err != nil {
		return nil, false, fmt.Errorf("get key %d: %w", key, err)
	}
	return value, true, nil
}

// Iterator returns an iterator over the reader's view from startKey. With prefetching, it reads ahead the configured
// prefetch depth of values. See datalaketypes.DataLakeReader.
func (l *dataLakeReader) Iterator(
	_ context.Context,
	startKey uint64,
	prefetchValues bool,
) (datalaketypes.DataLakeIterator, error) {
	prefetchDepth := 0
	if prefetchValues {
		prefetchDepth = l.config.PrefetchDepth
	}
	startKey = max(startKey, l.metadata.ScheduledDeletionWatermark())
	return newStoreIterator(l.view(), startKey, prefetchDepth), nil
}

// Reports whether the object holding the provided key exists in the bucket. See datalaketypes.DataLakeReader.
func (l *dataLakeReader) Has(ctx context.Context, key uint64) (bool, error) {
	if key < l.metadata.ScheduledDeletionWatermark() || key >= l.metadata.DurableWatermark() {
		return false, nil
	}
	batch, ok := l.metadata.History().BatchOf(key)
	if !ok {
		return false, nil
	}
	exists, err := l.reader.HasBatch(ctx, batch)
	if err != nil {
		return false, fmt.Errorf("has key %d: %w", key, err)
	}
	return exists, nil
}

// Close stops the reads, closes the pool if the reader created it, and closes the bucket. See
// datalaketypes.DataLakeReader.
func (l *dataLakeReader) Close() error {
	l.reader.Close()
	if l.ownsPool {
		// After the reader stops, since reads decompress on the pool until then.
		l.pool.Close()
	}
	if err := l.bucket.Close(); err != nil {
		return fmt.Errorf("close bucket: %w", err)
	}
	return nil
}

// view returns what a read of the store reads.
func (l *dataLakeReader) view() readView {
	return readView{
		reader:            l.reader,
		codec:             l.codec,
		config:            l.config,
		history:           l.metadata.History(),
		end:               l.metadata.DurableWatermark(),
		minSequenceNumber: l.metadata.SequenceNumber(),
	}
}

// Returns the names of the stores in the bucket the provided config names, in ascending order. A store without a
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
