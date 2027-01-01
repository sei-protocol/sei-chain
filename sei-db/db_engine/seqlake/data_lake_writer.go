// Package seqlake implements datalaketypes.DataLakeWriter and datalaketypes.DataLakeReader over a Go CDK blob bucket,
// holding each batch of consecutive keys in one batch file.
package seqlake

import (
	"context"
	"errors"
	"fmt"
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

// dataLakeWriter is a datalaketypes.DataLakeWriter backed by a Go CDK blob bucket. Goroutine safe.
type dataLakeWriter struct {
	// Bounds the store's lifetime: once it ends, the store fails.
	ctx context.Context

	// The bucket named by the config. The control loop closes it when it exits.
	bucket *blob.Bucket

	// Writes the store's metadata file. Used only by the control loop, which stops it when it exits.
	metadataWriter *metadataWriter

	// Writes batch files. Used only by the control loop, which stops it when it exits.
	pipeline *batchPipeline

	// The store's part of the bucket.
	storeBucket *storeBucket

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
	partialBatchFileSize uint64

	// The writes of the batches started and not yet committed, in key order, each keyed by one above its batch's
	// last key. Used only by the control loop.
	pendingBatches *structures.Deque[*lakecommon.WriteResult]

	// Deletes the batch files of pruned batches. Used only by the control loop, which stops it when it exits.
	deleter *batchDeleter

	// The first key put into the store while it was empty, or 0 if there is none. Used only by the control loop.
	restartKey uint64

	// The highest bound a prune may take: one below the key most recently put since the store opened, or 0 before
	// the first put. Used only by the control loop.
	pruneLimit uint64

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

// Opens a store for writing, creating it if it does not exist. Before returning, it deletes every batch file at or
// above the durable watermark, which no reader of the store reads.
func NewDataLakeWriter(
	// Bounds the store's lifetime: once it ends, the store fails.
	ctx context.Context,
	// Names the store within the bucket. Must match ^[a-zA-Z0-9_-]+$.
	storeName string,
	// Names the bucket holding the store.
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

	metadata, found, err := loadStoreMetadata(ctx, storeBucket)
	if err != nil {
		return nil, fmt.Errorf("open store %q: %w", storeName, err)
	}
	if !found {
		metadata, err = writeGenesisMetadata(ctx, storeBucket)
		if err != nil {
			return nil, fmt.Errorf("create store %q: %w", storeName, err)
		}
	}
	metrics, err := newDataLakeMetrics(storeName)
	if err != nil {
		return nil, fmt.Errorf("create the metrics of store %q: %w", storeName, err)
	}
	err = sweepFilesFrom(ctx, storeBucket, metadata.DurableWatermark())
	if err != nil {
		return nil, fmt.Errorf("open store %q: %w", storeName, err)
	}

	pipeline, err := newBatchPipeline(ctx, storeBucket, config, metrics)
	if err != nil {
		return nil, fmt.Errorf("create the pipeline of store %q: %w", storeName, err)
	}
	metadataWriter := newMetadataWriter(ctx, storeBucket)
	deleter := newBatchDeleter(ctx, storeBucket, metadata.DeletionWatermark())
	requestQueue := metrics.NewQueueMeter("datalake_request")
	metricsCtx, metricsCancel := context.WithCancel(ctx)
	lake := &dataLakeWriter{
		ctx:                        ctx,
		bucket:                     bucket,
		metadataWriter:             metadataWriter,
		pipeline:                   pipeline,
		storeBucket:                storeBucket,
		decoder:                    decoder,
		config:                     config,
		requests:                   make(chan any, config.RequestBufferSize),
		done:                       make(chan struct{}),
		history:                    openingHistory(metadata, config.BatchSize),
		nextKey:                    metadata.DurableWatermark(),
		scheduledDeletionWatermark: metadata.ScheduledDeletionWatermark(),
		committedWatermark:         metadata.DurableWatermark(),
		partialBatchFileSize:       metadata.PartialBatchFileSize(),
		pendingBatches:             structures.NewDeque[*lakecommon.WriteResult](),
		deleter:                    deleter,
		metadataManager:            newMetadataManager(metadataWriter, config.MetadataWriteInterval, metadata),
		metrics:                    metrics,
		requestQueue:               requestQueue,
		metricsCancel:              metricsCancel,
	}
	if metadata.IsMidBatch() {
		if err := lake.restartPartialBatch(ctx); err != nil {
			metricsCancel()
			pipeline.Close()
			deleter.Close()
			metadataWriter.Close()
			return nil, fmt.Errorf("open store %q: %w", storeName, err)
		}
	}
	requestQueue.SampleDepth(metricsCtx, metricsSampleIntervalSeconds, func() int { return len(lake.requests) })
	commonmetrics.StartPeriodicSampling(metricsCtx, metricsSampleIntervalSeconds, func() {
		b, err := lake.bounds(metricsCtx)
		if err != nil {
			return
		}
		metrics.ReportWatermarks(metricsCtx, b.nextKey, b.watermark)
		metrics.ReportKeyCount(metricsCtx, b.keyCount)
	})
	go lake.run()
	return lake, nil
}

// restartPartialBatch hands the pipeline the values the partial batch file holds, read back from it, as the start
// of a new write of the batch. The new batch file stores them with the configured compression, whatever the partial
// batch file used.
func (s *dataLakeWriter) restartPartialBatch(ctx context.Context) error {
	batch, _ := s.history.BatchOf(s.committedWatermark - 1)
	reader, found, err := openBatchFileReader(ctx, s.storeBucket, s.config, batch, batch.First)
	if err != nil {
		return fmt.Errorf("open the partial batch %s: %w", batch.FileName(), err)
	}
	if !found {
		return fmt.Errorf("the batch file of the partial batch %s is missing", batch.FileName())
	}
	// The batch file is only read, so closing it cannot lose anything.
	defer func() { _ = reader.Close() }()
	for reader.NextKey() < s.committedWatermark {
		key, stored, _, err := reader.Next(ctx)
		if err != nil {
			return fmt.Errorf("read the partial batch %s: %w", batch.FileName(), err)
		}
		value, err := decompressValue(s.decoder, reader.Compression(), stored, s.config.MaxValueSize)
		if err != nil {
			return fmt.Errorf("decode key %d of the partial batch %s: %w", key, batch.FileName(), err)
		}
		s.appendValue(key, value)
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

// Writes the metadata of a new, empty store, and returns it. Errors if the store holds any batch file.
func writeGenesisMetadata(ctx context.Context, storeBucket *storeBucket) (storeMetadata, error) {
	if err := requireNoBatchFiles(ctx, storeBucket); err != nil {
		return storeMetadata{}, err
	}
	genesis := storeMetadata{}.WithSequenceNumber(1)
	if err := storeBucket.WriteMetadata(ctx, genesis.Serialize()); err != nil {
		return storeMetadata{}, fmt.Errorf("write the genesis metadata: %w", err)
	}
	return genesis, nil
}

// Returns an error if the store holds any file. Called for a store without a metadata file, which never holds one.
func requireNoBatchFiles(ctx context.Context, storeBucket *storeBucket) error {
	names, err := storeBucket.ListFilesFrom(ctx, 0)
	if err != nil {
		return fmt.Errorf("list the batch files: %w", err)
	}
	for _, name := range names {
		if _, err := parseBatchFileName(name); err != nil {
			return fmt.Errorf("the store holds a file this package did not write: %w", err)
		}
	}
	if len(names) > 0 {
		return fmt.Errorf("the store has batch files but no metadata, the first being %s", names[0])
	}
	return nil
}

// Deletes every batch file of the store whose first key is at or above the provided key.
func sweepFilesFrom(ctx context.Context, storeBucket *storeBucket, key uint64) error {
	names, err := storeBucket.ListFilesFrom(ctx, key)
	if err != nil {
		return fmt.Errorf("list the batch files at or above key %d: %w", key, err)
	}
	for _, name := range names {
		if _, err := parseBatchFileName(name); err != nil {
			return fmt.Errorf("refuse to delete a batch file this package did not write: %w", err)
		}
		if err := storeBucket.DeleteFile(ctx, name); err != nil {
			return fmt.Errorf("delete the batch files at or above key %d: %w", key, err)
		}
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
	defer func() { s.metrics.RecordPutCall(ctx, time.Since(started)) }()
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

// Requests the removal of every key below the provided key. The store may remove fewer. See
// datalaketypes.DataLakeWriter.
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
func (s *dataLakeWriter) GetDurableWatermark(ctx context.Context) (uint64, error) {
	bounds, err := s.bounds(ctx)
	if err != nil {
		return 0, fmt.Errorf("get the durable watermark: %w", err)
	}
	return bounds.watermark, nil
}

// GetDeletionWatermark returns the lowest key whose batch file may still exist. See datalaketypes.DataLakeWriter.
func (s *dataLakeWriter) GetDeletionWatermark(ctx context.Context) (uint64, error) {
	bounds, err := s.bounds(ctx)
	if err != nil {
		return 0, fmt.Errorf("get the deletion watermark: %w", err)
	}
	return bounds.deletionWatermark, nil
}

// GetFirstKey returns the lowest key in the store. See datalaketypes.DataLakeWriter.
func (s *dataLakeWriter) GetFirstKey(ctx context.Context) (uint64, bool, error) {
	bounds, err := s.bounds(ctx)
	if err != nil {
		return 0, false, fmt.Errorf("get the first key: %w", err)
	}
	return bounds.firstKey, bounds.firstKeyOK, nil
}

// Close makes every accepted put crash durable, committing the batch not yet complete as a partial batch file, then
// closes the store's bucket. A store that has failed is not flushed, and Close reports its failure. Close may be called
// more than once, including concurrently; every call that does not give up waits for the store to close and returns
// the same outcome. See datalaketypes.DataLakeWriter.
func (s *dataLakeWriter) Close(ctx context.Context) error {
	if err := s.send(ctx, &closeRequest{}); err != nil && ctx.Err() != nil {
		return fmt.Errorf("close: %w", err)
	}
	// Otherwise the send fails only once the control loop has exited, which the wait below covers.
	if err := awaitDone(ctx, s); err != nil {
		return fmt.Errorf("close: %w", err)
	}
	if s.metricsCancel != nil {
		s.metricsCancel()
	}
	if s.failure != nil {
		failed := fmt.Errorf("data lake has failed: %w", s.failure)
		return errors.Join(failed, s.closeErr)
	}
	return s.closeErr
}

// bounds returns the store's watermarks, first key and key count.
func (s *dataLakeWriter) bounds(ctx context.Context) (storeBounds, error) {
	request := &boundsRequest{reply: make(chan storeBounds, 1)}
	if err := s.send(ctx, request); err != nil {
		return storeBounds{}, err
	}
	bounds, err := awaitReply(ctx, s, request.reply)
	if err != nil {
		return storeBounds{}, err
	}
	return bounds, nil
}

// Waits for the provided data lake's control loop to exit.
func awaitDone(ctx context.Context, lake *dataLakeWriter) error {
	select {
	case <-lake.done:
		return nil
	default:
	}
	select {
	case <-lake.done:
		return nil
	case <-ctx.Done():
		return fmt.Errorf("wait for the control loop to exit: %w", ctx.Err())
	}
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
