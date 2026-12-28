// Package seqlake implements datalaketypes.DataLakeWriter and datalaketypes.DataLakeReader over a Go CDK blob bucket,
// holding each batch of consecutive keys in one batch file.
package seqlake

import (
	"context"
	"errors"
	"fmt"
	"math"
	"time"

	"github.com/klauspost/compress/zstd"
	"github.com/sei-protocol/seilog"
	"gocloud.dev/blob"

	commonmetrics "github.com/sei-protocol/sei-chain/sei-db/common/metrics"
	"github.com/sei-protocol/sei-chain/sei-db/common/structures"
	datalaketypes "github.com/sei-protocol/sei-chain/sei-db/datalake/types"

	// Importing a driver registers its bucket URL scheme. blob.OpenBucket() rejects a BucketURL whose scheme no
	// imported driver has registered, so this list is the set of supported schemes: file://, mem://, r2:// and
	// s3://. Supporting gs:// (GCS) or azblob:// (Azure) needs the matching import uncommented, which adds that
	// cloud's SDK as a dependency.
	"github.com/sei-protocol/sei-chain/sei-db/db_engine/seqlake/lakecommon"
	_ "github.com/sei-protocol/sei-chain/sei-db/db_engine/seqlake/r2blob"
	_ "gocloud.dev/blob/fileblob"
	_ "gocloud.dev/blob/memblob"
	_ "gocloud.dev/blob/s3blob"
	// _ "gocloud.dev/blob/azureblob"
	// _ "gocloud.dev/blob/gcsblob"
)

var logger = seilog.NewLogger("db", "db-engine", "cdkdatalake")

var _ datalaketypes.DataLakeWriter = (*dataLakeWriter)(nil)

// dataLakeWriter is a datalaketypes.DataLakeWriter backed by a Go CDK blob bucket. Its interface methods run on their
// callers' goroutines and hand every change to the store's control loop, a goroutine that owns the fields documented
// as used only by it.
type dataLakeWriter struct {
	// The bucket named by the config. The control loop closes it when it exits.
	bucket *blob.Bucket

	// Deletes batch files and writes metadata. Used only by the control loop, which stops it when it exits.
	writer *bucketWriter

	// Writes batch files. Used only by the control loop, which stops it when it exits.
	pipeline *batchPipeline

	// Opens batch files and reads metadata. The control loop stops it when it exits.
	reader *bucketReader

	// Decompresses the zstd values the store reads back.
	decoder *zstd.Decoder

	// The store's configuration.
	config DataLakeConfig

	// Requests for the control loop. Each is a *putRequest, *pruneRequest, *closeRequest or *boundsRequest.
	requests chan any

	// Closed when the control loop exits.
	done chan struct{}

	// The error that stopped the control loop, or nil. Set before done is closed, and read only after.
	failure error

	// Why closing the store failed, or nil: the failure of the flush Close() requests, or of closing the bucket.
	// Set before done is closed, and read only after.
	closeErr error

	// The batch size history the store writes and reads by: the recorded history, followed by changes no durable
	// metadata records yet. Used only by the control loop.
	history BatchHistory

	// One above the highest key the store has accepted. Used only by the control loop.
	nextKey uint64

	// The store's scheduled deletion watermark, which is its first key unless it is empty. Used only by the control
	// loop.
	scheduledDeletionWatermark uint64

	// One above the highest key whose batch file exists, every earlier key's batch file existing too. It lies
	// inside a batch only when that batch file is partial. Used only by the control loop.
	committedWatermark uint64

	// The size of the partial batch file of the batch holding the key below committedWatermark, or 0 if that batch
	// is not partial. Used only by the control loop.
	partialBatchLength uint64

	// The writes of the batches started and not yet committed, in key order, each keyed by one above its batch's
	// last key. Used only by the control loop.
	pendingBatches *structures.Deque[*lakecommon.WriteResult]

	// Deletes the batch files of pruned batches. Used only by the control loop.
	deleter *batchDeleter

	// Writes the store's metadata and tracks which metadata is durable. Used only by the control loop.
	metadataManager *metadataManager

	// Compares values put again below the durable watermark with the stored ones, or nil until one is. Used only by
	// the control loop.
	comparator *catchUpComparator

	// Records the store's measurements.
	metrics *dataLakeMetrics

	// Times how long producers wait for room on requests.
	requestQueue *commonmetrics.QueueMeter

	// Cancels the periodic metrics sampling started with the store.
	metricsCancel context.CancelFunc
}

// Opens the store named storeName in the bucket the provided config names, for writing. Before returning, it deletes
// every batch file at or above the durable watermark, which no reader of the store reads.
func NewDataLakeWriter(
	ctx context.Context,
	// Names the store within the bucket. Must match ^[a-zA-Z0-9_-]+$.
	storeName string,
	config DataLakeConfig,
) (_ datalaketypes.DataLakeWriter, err error) {
	if !lakecommon.StoreNameRegex.MatchString(storeName) {
		return nil, fmt.Errorf("invalid store name %q, must match %s", storeName, lakecommon.StoreNameRegex)
	}

	bucket, err := openBucket(ctx, config)
	if err != nil {
		return nil, fmt.Errorf("open the bucket of store %q: %w", storeName, err)
	}
	defer func() {
		if err != nil {
			if closeErr := bucket.Close(); closeErr != nil {
				err = errors.Join(err, fmt.Errorf("close bucket: %w", closeErr))
			}
		}
	}()

	decoder, err := zstd.NewReader(nil, config.Zstd.DecoderOptions(config.MaxValueSize)...)
	if err != nil {
		return nil, fmt.Errorf("create the zstd decoder of store %q: %w", storeName, err)
	}
	storeBucket := newStoreBucket(bucket, storeName)
	reader := newBucketReader(context.Background(), storeBucket, config)
	defer func() {
		if err != nil {
			reader.Close()
		}
	}()

	metadata, _, err := loadStoreMetadata(ctx, reader)
	if err != nil {
		return nil, fmt.Errorf("open store %q: %w", storeName, err)
	}
	metrics, err := newDataLakeMetrics(storeName)
	if err != nil {
		return nil, fmt.Errorf("create the metrics of store %q: %w", storeName, err)
	}
	// The sweep's deletes run under ctx, so that ending ctx stops them.
	sweepWriter := newBucketWriter(ctx, storeBucket, config, metrics)
	err = sweepFilesFrom(ctx, reader, sweepWriter, metadata.DurableWatermark())
	sweepWriter.Close()
	if err != nil {
		return nil, fmt.Errorf("open store %q: %w", storeName, err)
	}

	pipeline, err := newBatchPipeline(storeBucket, config, metrics)
	if err != nil {
		return nil, fmt.Errorf("create the pipeline of store %q: %w", storeName, err)
	}
	writer := newBucketWriter(context.Background(), storeBucket, config, metrics)
	requestQueue := metrics.NewQueueMeter("datalake_request")
	metricsCtx, metricsCancel := context.WithCancel(context.Background())
	lake := &dataLakeWriter{
		bucket:                     bucket,
		writer:                     writer,
		pipeline:                   pipeline,
		reader:                     reader,
		decoder:                    decoder,
		config:                     config,
		requests:                   make(chan any, config.RequestBufferSize),
		done:                       make(chan struct{}),
		history:                    openingHistory(metadata, config.BatchSize),
		nextKey:                    metadata.DurableWatermark(),
		scheduledDeletionWatermark: metadata.ScheduledDeletionWatermark(),
		committedWatermark:         metadata.DurableWatermark(),
		partialBatchLength:         metadata.PartialBatchLength(),
		pendingBatches:             structures.NewDeque[*lakecommon.WriteResult](),
		deleter:                    newBatchDeleter(writer, metadata.DeletionWatermark()),
		metadataManager:            newMetadataManager(writer, config.MetadataWriteInterval, metadata),
		metrics:                    metrics,
		requestQueue:               requestQueue,
		metricsCancel:              metricsCancel,
	}
	if metadata.IsMidBatch() {
		if err := lake.restartPartialBatch(ctx); err != nil {
			metricsCancel()
			pipeline.Close()
			writer.Close()
			return nil, fmt.Errorf("open store %q: %w", storeName, err)
		}
	}
	requestQueue.SampleDepth(metricsCtx, metricsSampleIntervalSeconds, func() int { return len(lake.requests) })
	commonmetrics.StartPeriodicSampling(metricsCtx, metricsSampleIntervalSeconds, func() {
		b := lake.bounds()
		metrics.ReportWatermarks(b.nextKey, b.watermark)
		metrics.ReportKeyCount(b.keyCount)
	})
	go lake.run()
	return lake, nil
}

// restartPartialBatch hands the pipeline the values the partial batch file holds, read back from it, as the start
// of a new write of the batch. The new batch file stores them with the configured compression, whatever the partial
// batch file used, and its nonce is one above the partial batch file's.
func (s *dataLakeWriter) restartPartialBatch(ctx context.Context) error {
	batch, _ := s.history.BatchOf(s.committedWatermark - 1)
	reader, found, err := openBatchFileReader(ctx, s.reader, s.config, batch, batch.First)
	if err != nil {
		return fmt.Errorf("open the partial batch %s: %w", batch.FileName(), err)
	}
	if !found {
		return fmt.Errorf("the batch file of the partial batch %s is missing", batch.FileName())
	}
	// The batch file is only read, so closing it cannot lose anything.
	defer func() { _ = reader.Close() }()
	if reader.Nonce() == math.MaxUint32 {
		return fmt.Errorf("the batch file of the partial batch %s has no nonce left to write it again with",
			batch.FileName())
	}
	nonce := reader.Nonce() + 1
	for reader.NextKey() < s.committedWatermark {
		key, stored, _, err := reader.Next(ctx)
		if err != nil {
			return fmt.Errorf("read the partial batch %s: %w", batch.FileName(), err)
		}
		value, err := decompressValue(s.decoder, reader.Compression(), stored)
		if err != nil {
			return fmt.Errorf("decode key %d of the partial batch %s: %w", key, batch.FileName(), err)
		}
		s.appendValue(key, value, nonce)
	}
	return nil
}

// openingHistory returns the batch size history an opened store writes and reads by: the recorded history, followed,
// when batchSize differs from the last recorded size, by a change to batchSize at the first batch boundary at
// or above the durable watermark, which ends a partial batch at its recorded size. An empty store starts its history
// at its first put instead.
func openingHistory(metadata storeMetadata, batchSize uint64) BatchHistory {
	lastSize, ok := metadata.History().LastBatchSize()
	if metadata.IsEmpty() || !ok || lastSize == batchSize {
		return metadata.History()
	}
	start := metadata.DurableWatermark()
	if metadata.IsMidBatch() {
		partial, _ := metadata.History().BatchOf(start - 1)
		start = partial.End()
	}
	return metadata.History().WithBatchSizeFrom(start, batchSize)
}

// Deletes every batch file of the store whose first key is at or above the provided key.
func sweepFilesFrom(ctx context.Context, reader *bucketReader, writer *bucketWriter, key uint64) error {
	names, err := reader.ListFilesFrom(ctx, key)
	if err != nil {
		return fmt.Errorf("list the batch files at or above key %d: %w", key, err)
	}
	for _, name := range names {
		if _, err := parseBatchFileName(name); err != nil {
			return fmt.Errorf("refuse to delete a batch file this package did not write: %w", err)
		}
		writer.DeleteFile(name, 0)
	}
	if err := writer.Flush(); err != nil {
		return fmt.Errorf("delete the batch files at or above key %d: %w", key, err)
	}
	return nil
}

// openBucket opens the bucket the config names. It refuses a disabled config and an invalid one. The caller closes
// the bucket.
func openBucket(ctx context.Context, config DataLakeConfig) (*blob.Bucket, error) {
	if !config.Enabled {
		return nil, errors.New("the data lake store is disabled")
	}
	if err := config.Validate(); err != nil {
		return nil, fmt.Errorf("invalid config: %w", err)
	}
	bucket, err := blob.OpenBucket(ctx, config.BucketURL)
	if err != nil {
		return nil, fmt.Errorf("open bucket %q: %w", config.BucketURL, err)
	}
	return bucket, nil
}

// Writes the value for the provided key. See datalaketypes.DataLakeWriter. It fails, leaving the store unchanged, when
// the value is larger than the configured limit.
func (s *dataLakeWriter) Put(ctx context.Context, key uint64, value []byte) error {
	started := time.Now()
	defer func() { s.metrics.RecordPutCall(time.Since(started)) }()
	if err := lakecommon.CheckValueSize(uint64(len(value)), s.config.MaxValueSize); err != nil {
		return fmt.Errorf("put key %d: %w", key, err)
	}
	request := &putRequest{key: key, value: value, reply: make(chan error, 1)}
	if err := s.send(ctx, request); err != nil {
		return fmt.Errorf("put key %d: %w", key, err)
	}
	outcome, err := awaitReply(ctx, s, request.reply)
	if err != nil {
		return fmt.Errorf("put key %d: %w", key, err)
	}
	if outcome != nil {
		return fmt.Errorf("put key %d rejected: %w", key, outcome)
	}
	return nil
}

// Removes every key below the provided key. See datalaketypes.DataLakeWriter.
func (s *dataLakeWriter) PruneBelow(ctx context.Context, key uint64) error {
	request := &pruneRequest{key: key, reply: make(chan error, 1)}
	if err := s.send(ctx, request); err != nil {
		return fmt.Errorf("prune below key %d: %w", key, err)
	}
	outcome, err := awaitReply(ctx, s, request.reply)
	if err != nil {
		return fmt.Errorf("prune below key %d: %w", key, err)
	}
	if outcome != nil {
		return fmt.Errorf("prune below key %d: %w", key, outcome)
	}
	return nil
}

// GetDurableWatermark returns the durable watermark. See datalaketypes.DataLakeWriter.
func (s *dataLakeWriter) GetDurableWatermark() uint64 {
	return s.bounds().watermark
}

// GetDeletionWatermark returns the lowest key whose batch file may still exist. See datalaketypes.DataLakeWriter.
func (s *dataLakeWriter) GetDeletionWatermark() uint64 {
	return s.bounds().deletionWatermark
}

// GetFirstKey returns the lowest key in the store. See datalaketypes.DataLakeWriter.
func (s *dataLakeWriter) GetFirstKey() (uint64, bool) {
	bounds := s.bounds()
	return bounds.firstKey, bounds.firstKeyOK
}

// Close makes every accepted put crash durable, committing the batch not yet complete as a partial batch file, then
// stops the store's goroutines and closes its bucket. A store that has failed is not flushed, and Close reports its
// failure. Close may be called more than once, including concurrently; every call waits for the store to close and
// returns the same outcome. See datalaketypes.DataLakeWriter.
func (s *dataLakeWriter) Close() error {
	// The send fails only once the control loop has exited, which the wait below covers.
	_ = s.send(context.Background(), &closeRequest{})
	<-s.done
	if s.metricsCancel != nil {
		s.metricsCancel()
	}
	if s.failure != nil {
		failed := fmt.Errorf("data lake has failed: %w", s.failure)
		return errors.Join(failed, s.closeErr)
	}
	return s.closeErr
}

// bounds returns the store's watermarks, first key and key count, or zero bounds once the control loop has exited.
func (s *dataLakeWriter) bounds() storeBounds {
	request := &boundsRequest{reply: make(chan storeBounds, 1)}
	if err := s.send(context.Background(), request); err != nil {
		return storeBounds{}
	}
	bounds, err := awaitReply(context.Background(), s, request.reply)
	if err != nil {
		return storeBounds{}
	}
	return bounds
}

// Queues the provided request for the control loop.
func (s *dataLakeWriter) send(ctx context.Context, request any) error {
	select {
	case <-s.done:
		return s.stoppedError()
	default:
	}
	select {
	case s.requests <- request:
		return nil
	case <-s.done:
		return s.stoppedError()
	default:
	}
	// The buffer is full: time how long the caller waits for room.
	return s.requestQueue.SendVia(
		func() bool { return false },
		func() error {
			select {
			case s.requests <- request:
				return nil
			case <-s.done:
				return s.stoppedError()
			case <-ctx.Done():
				return fmt.Errorf("wait for the control loop: %w", ctx.Err())
			}
		},
	)
}

// stoppedError describes why the control loop has exited. It may be called only once done is closed.
func (s *dataLakeWriter) stoppedError() error {
	if s.failure != nil {
		return fmt.Errorf("data lake has failed: %w", s.failure)
	}
	return errors.New("data lake is closed")
}

// awaitReply waits for the control loop's reply to a request it was sent.
func awaitReply[T any](
	ctx context.Context,
	// The data lake whose control loop was sent the request.
	lake *dataLakeWriter,
	reply <-chan T,
) (T, error) {
	var zero T
	select {
	case value := <-reply:
		return value, nil
	case <-ctx.Done():
		return zero, fmt.Errorf("wait for the control loop: %w", ctx.Err())
	case <-lake.done:
		select {
		case value := <-reply:
			// The control loop may reply to a request and then exit.
			return value, nil
		default:
			return zero, lake.stoppedError()
		}
	}
}
