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

// Returns the value for the provided key, reading only the parts of the batch file that locate and hold it. See
// datalaketypes.DataLakeReader.
func (l *dataLakeReader) Get(ctx context.Context, key uint64) (value []byte, ok bool, err error) {
	if key < l.metadata.ScheduledDeletionWatermark() || key >= l.metadata.DurableWatermark() {
		return nil, false, nil
	}
	batch, ok := l.metadata.History().BatchOf(key)
	if !ok {
		return nil, false, fmt.Errorf("get key %d: no batch holds it", key)
	}
	rewritable := mayBeRewritten(batch, l.metadata.DurableWatermark())
	var lengthAndValue []byte
	var location valueLocation
	for settled := false; !settled; {
		var found bool
		lengthAndValue, location, found, settled, err = l.readStoredValue(ctx, batch, key, rewritable)
		if err != nil {
			return nil, false, fmt.Errorf("get key %d: %w", key, err)
		}
		if !found {
			_, err := explainMissingBatchFile(ctx, l.storeBucket, key, l.metadata.SequenceNumber())
			return nil, false, fmt.Errorf("get key %d: %w", key, err)
		}
	}
	stored, err := parseValue(lengthAndValue, lakecommon.MaxStoredValueSize(l.config.MaxValueSize))
	if err != nil {
		return nil, false, fmt.Errorf("get key %d: parse its value at offset %d of batch %s: %w",
			key, location.start, batch.FileName(), err)
	}
	value, err = decompressValue(l.decoder, location.header.compression, stored, l.config.MaxValueSize)
	if err != nil {
		return nil, false, fmt.Errorf("get key %d: decode its value at offset %d of batch %s: %w",
			key, location.start, batch.FileName(), err)
	}
	return value, true, nil
}

// Reads the value of the provided key from the batch file holding the provided batch, still stored with the batch
// file's compression and preceded by its length, along with where the batch file holds it.
func (l *dataLakeReader) readStoredValue(
	ctx context.Context,
	batch BatchDescriptor,
	key uint64,
	// True if the batch file may be rewritten during the read. See mayBeRewritten().
	rewritable bool,
) (
	lengthAndValue []byte,
	location valueLocation,
	// False if the batch file does not exist.
	found bool,
	// False if a rewrite replaced the batch file during the read, which must then be made again.
	settled bool,
	err error,
) {
	location, found, replaced, err := locateValue(ctx, l.storeBucket, batch, key)
	if err != nil {
		return nil, valueLocation{}, false, false, fmt.Errorf("locate it in batch %s: %w",
			batch.FileName(), err)
	}
	if !found {
		return nil, valueLocation{}, false, false, nil
	}
	if replaced {
		if !rewritable {
			return nil, valueLocation{}, false, false, fmt.Errorf(
				"batch %s changed size while its index was read", batch.FileName())
		}
		return nil, valueLocation{}, true, false, nil
	}
	length := location.end - location.start
	err = checkValueSize(length-lengthPrefixSize, lakecommon.MaxStoredValueSize(l.config.MaxValueSize))
	if err != nil {
		return nil, valueLocation{}, false, false, fmt.Errorf(
			"the index gives its value at offset %d of batch %s: %w", location.start, batch.FileName(), err)
	}
	lengthAndValue, _, found, err = l.storeBucket.ReadBatchRange(ctx, batch, location.start, length)
	if err != nil {
		return nil, valueLocation{}, false, false, fmt.Errorf("read its value: %w", err)
	}
	if !found {
		return nil, valueLocation{}, false, false, nil
	}
	if !rewritable {
		return lengthAndValue, location, true, true, nil
	}
	nonce, found, err := readBatchNonce(ctx, l.storeBucket, batch)
	if err != nil {
		return nil, valueLocation{}, false, false, fmt.Errorf("check the nonce of batch %s: %w",
			batch.FileName(), err)
	}
	if !found {
		return nil, valueLocation{}, false, false, nil
	}
	// An unchanged nonce means every read saw the same version of the batch file.
	return lengthAndValue, location, true, nonce == location.header.nonce, nil
}

// Iterator returns an iterator over the reader's view from startKey, which reads up to config.IteratorQueueSize values
// ahead. See datalaketypes.DataLakeReader.
func (l *dataLakeReader) Iterator(_ context.Context, startKey uint64) (datalaketypes.DataLakeIterator, error) {
	startKey = max(startKey, l.metadata.ScheduledDeletionWatermark())
	return newStoreIterator(l.storeBucket, l.decoder, l.config, l.metadata.History(), l.metadata.DurableWatermark(),
		l.metadata.SequenceNumber(), startKey), nil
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
