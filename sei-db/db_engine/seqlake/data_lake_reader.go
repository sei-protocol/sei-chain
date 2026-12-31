package seqlake

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"

	"gocloud.dev/blob"

	"github.com/klauspost/compress/zstd"
	datalaketypes "github.com/sei-protocol/sei-chain/sei-db/datalake/types"
	"github.com/sei-protocol/sei-chain/sei-db/db_engine/seqlake/lakecommon"
)

var _ datalaketypes.DataLakeReader = (*dataLakeReader)(nil)

// dataLakeReader is a datalaketypes.DataLakeReader over one store's part of a bucket, whose view of the store is the
// metadata read when it was opened.
type dataLakeReader struct {
	// The bucket named by the config.
	bucket *blob.Bucket

	// The store's part of the bucket.
	storeBucket *storeBucket

	// Decompresses zstd values.
	decoder *zstd.Decoder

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
) (
	lake datalaketypes.DataLakeReader,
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
	defer func() {
		if lake == nil {
			if closeErr := bucket.Close(); closeErr != nil {
				err = errors.Join(err, fmt.Errorf("close bucket: %w", closeErr))
			}
		}
	}()
	decoder, err := zstd.NewReader(nil, config.Zstd.DecoderOptions(config.MaxValueSize)...)
	if err != nil {
		return nil, false, fmt.Errorf("create the zstd decoder of store %q: %w", storeName, err)
	}
	storeBucket := newStoreBucket(bucket, storeName)
	metadata, found, err := loadStoreMetadata(ctx, storeBucket)
	if err != nil {
		return nil, false, fmt.Errorf("read store %q: %w", storeName, err)
	}
	if !found {
		return nil, false, nil
	}
	return &dataLakeReader{
		bucket:      bucket,
		storeBucket: storeBucket,
		decoder:     decoder,
		config:      config,
		metadata:    metadata,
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

// Returns the value for the provided key, scanning its batch file from the start. See datalaketypes.DataLakeReader.
func (l *dataLakeReader) Get(ctx context.Context, key uint64) (value []byte, ok bool, err error) {
	if key < l.metadata.ScheduledDeletionWatermark() || key >= l.metadata.DurableWatermark() {
		return nil, false, nil
	}
	batch, ok := l.metadata.History().BatchOf(key)
	if !ok {
		return nil, false, fmt.Errorf("get key %d: no batch holds it", key)
	}
	reader, found, err := openBatchFileReader(ctx, l.storeBucket, l.config, batch, key)
	if err != nil {
		return nil, false, fmt.Errorf("get key %d: %w", key, err)
	}
	if !found {
		_, err := explainMissingBatchFile(ctx, l.storeBucket, key, l.metadata.SequenceNumber())
		return nil, false, fmt.Errorf("get key %d: %w", key, err)
	}
	// The batch file is only read, so closing it cannot lose anything.
	defer func() { _ = reader.Close() }()
	_, stored, _, err := reader.Next(ctx)
	if err != nil {
		return nil, false, fmt.Errorf("get key %d: %w", key, err)
	}
	value, err = decompressValue(l.decoder, reader.Compression(), stored, l.config.MaxValueSize)
	if err != nil {
		return nil, false, fmt.Errorf("get key %d: decode its value in batch %s: %w",
			key, batch.FileName(), err)
	}
	return value, true, nil
}

// Iterator returns an iterator over the reader's view from startKey, which reads up to config.IteratorQueueSize values
// ahead. See datalaketypes.DataLakeReader.
func (l *dataLakeReader) Iterator(ctx context.Context, startKey uint64) (datalaketypes.DataLakeIterator, error) {
	startKey = max(startKey, l.metadata.ScheduledDeletionWatermark())
	return newStoreIterator(ctx, l.storeBucket, l.decoder, l.config, l.metadata.History(),
		l.metadata.DurableWatermark(), l.metadata.SequenceNumber(), startKey), nil
}

// Reports whether the batch file holding the provided key exists in the bucket. See datalaketypes.DataLakeReader.
func (l *dataLakeReader) Has(ctx context.Context, key uint64) (bool, error) {
	if key < l.metadata.ScheduledDeletionWatermark() || key >= l.metadata.DurableWatermark() {
		return false, nil
	}
	batch, ok := l.metadata.History().BatchOf(key)
	if !ok {
		return false, nil
	}
	exists, err := l.storeBucket.HasBatch(ctx, batch)
	if err != nil {
		return false, fmt.Errorf("has key %d: %w", key, err)
	}
	return exists, nil
}

// Close closes the bucket. See datalaketypes.DataLakeReader.
func (l *dataLakeReader) Close() error {
	if err := l.bucket.Close(); err != nil {
		return fmt.Errorf("close bucket: %w", err)
	}
	return nil
}

// Returns the names of the stores in the bucket the provided config names, in ascending order. A store without a
// metadata file is not listed.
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
		listing, nextPageToken, err := bucket.ListPage(ctx, pageToken, lakecommon.ListPageSize, options)
		if err != nil {
			return nil, fmt.Errorf("list the bucket: %w", err)
		}
		for _, listed := range listing {
			name := strings.TrimSuffix(listed.Key, "/")
			if !listed.IsDir || !lakecommon.StoreNameRegex.MatchString(name) {
				continue
			}
			_, found, err := newStoreBucket(bucket, name).ReadMetadata(ctx)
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
