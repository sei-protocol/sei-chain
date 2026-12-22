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
//
// A read is not safe against the writer rewriting the object of the partial batch (the batch holding the view's last
// key, when the view ends inside it), and may fail or return wrong bytes if the rewrite lands mid-read. Making reads
// thread safe is out of scope here and planned for a future PR. A read of the partial batch will take these steps; a
// read of any other batch skips every nonce check:
//   - Read the object's header, noting its nonce.
//   - Read the index entries bounding the record. If they are short or give an address that cannot hold a record,
//     read the nonce again: a changed nonce restarts the read, an unchanged one means the object is corrupt.
//   - Open a stream at the record, reading nothing from it yet.
//   - Read the nonce again. A changed nonce restarts the read.
//   - Read and parse the record from the stream.
//
// A read of an object never sees an older version than an earlier read saw, and a stream reads the version it
// opened on. The index read and the stream's open fall between the two header reads, so their versions lie between
// those reads' versions, and since the nonce grows with every rewrite, equal nonces mean every step read the same
// version. A stream that fails and resumes repeats the last three steps against the first nonce.
type dataLakeReader struct {
	// The bucket named by the config.
	bucket *blob.Bucket

	// Opens objects and reads metadata, retrying transient failures.
	reader *bucketReader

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
	// False if the store has no metadata object, in which case no reader is returned.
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
		decoder:  decoder,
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

// Returns the value for the provided key, reading only its record and the parts of the object that locate it. See
// datalaketypes.DataLakeReader.
func (l *dataLakeReader) Get(ctx context.Context, key uint64) (value []byte, ok bool, err error) {
	if key < l.metadata.ScheduledDeletionWatermark() || key >= l.metadata.DurableWatermark() {
		return nil, false, nil
	}
	value, _, err = readBatchValue(ctx, l.view(), key)
	if err != nil {
		return nil, false, fmt.Errorf("get key %d: %w", key, err)
	}
	return value, true, nil
}

// Iterator returns an iterator over the reader's view from startKey, which reads ahead into a queue of
// config.IteratorQueueSize values. See datalaketypes.DataLakeReader.
func (l *dataLakeReader) Iterator(_ context.Context, startKey uint64) (datalaketypes.DataLakeIterator, error) {
	startKey = max(startKey, l.metadata.ScheduledDeletionWatermark())
	return newStoreIterator(l.view(), startKey), nil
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

// Close stops the reads and closes the bucket. See datalaketypes.DataLakeReader.
func (l *dataLakeReader) Close() error {
	l.reader.Close()
	if err := l.bucket.Close(); err != nil {
		return fmt.Errorf("close bucket: %w", err)
	}
	return nil
}

// view returns what a read of the store reads.
func (l *dataLakeReader) view() readView {
	return readView{
		reader:            l.reader,
		decoder:           l.decoder,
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
			objects, nextPageToken, err = bucket.ListPage(ctx, pageToken, lakecommon.ListPageSize, options)
			if err == nil || !mayRetryBucketRead(ctx, config, err, retries) {
				break
			}
		}
		if err != nil {
			return nil, fmt.Errorf("list the bucket: %w", err)
		}
		for _, object := range objects {
			name := strings.TrimSuffix(object.Key, "/")
			if !object.IsDir || !lakecommon.StoreNameRegex.MatchString(name) {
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
	return lakecommon.IsRetryableCDKError(err) &&
		config.mayRetry(retries) &&
		lakecommon.SleepBackoff(ctx, config.RetryBackoff)
}
