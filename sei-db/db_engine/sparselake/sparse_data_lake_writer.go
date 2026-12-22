// Package sparselake implements datalaketypes.SparseDataLakeWriter and datalaketypes.SparseDataLakeReader over a Go
// CDK blob bucket, holding one object per key.
package sparselake

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"time"

	"github.com/sei-protocol/seilog"
	"gocloud.dev/blob"

	commonmetrics "github.com/sei-protocol/sei-chain/sei-db/common/metrics"
	"github.com/sei-protocol/sei-chain/sei-db/common/structures"
	datalaketypes "github.com/sei-protocol/sei-chain/sei-db/datalake/types"

	// Importing a driver registers its bucket URL scheme. blob.OpenBucket() rejects a BucketURL whose scheme no
	// imported driver has registered, so this list is the set of supported schemes: file://, mem://, r2:// and
	// s3://.
	"github.com/sei-protocol/sei-chain/sei-db/db_engine/seqlake/lakecommon"
	_ "github.com/sei-protocol/sei-chain/sei-db/db_engine/seqlake/r2blob"
	_ "gocloud.dev/blob/fileblob"
	_ "gocloud.dev/blob/memblob"
	_ "gocloud.dev/blob/s3blob"
)

var logger = seilog.NewLogger("db", "db-engine", "cdksparsedatalake")

var _ datalaketypes.SparseDataLakeWriter = (*sparseDataLakeWriter)(nil)

// sparseDataLakeWriter is a datalaketypes.SparseDataLakeWriter backed by a Go CDK blob bucket. Its methods run on their
// callers' goroutines and hand every change to the store's control loop, a goroutine that owns the fields documented
// as used only by it.
type sparseDataLakeWriter struct {
	// The bucket named by the config. The control loop closes it when it exits.
	bucket *blob.Bucket

	// Performs the store's writes and deletes. Used only by the control loop, which stops it when it exits.
	writer *bucketWriter

	// The store's configuration.
	config SparseDataLakeConfig

	// Requests for the control loop. Each is a *putRequest, *deleteRequest, *pruneRequest, *closeRequest,
	// *boundsRequest or *keysRequest.
	requests chan any

	// Closed when the control loop exits.
	done chan struct{}

	// The error that stopped the control loop, or nil. Set before done is closed, and read only after.
	failure error

	// Why closing the store failed, or nil: the failure of the flush Close() requests, or of closing the bucket.
	// Set before done is closed, and read only after.
	closeErr error

	// One above the highest key in the store. Never less than the scheduled deletion watermark. Used only by the
	// control loop.
	nextKey uint64

	// The store's scheduled deletion watermark: every key below it is deleted. Used only by the control loop.
	scheduledDeletionWatermark uint64

	// The lowest key in the store. Meaningless while the store is empty. Used only by the control loop.
	firstUnprunedKey uint64

	// The store's keys in ascending order, along with deleted keys the deleter has not yet removed. Used only by
	// the control loop.
	keys *structures.SortedMap[uint64, struct{}]

	// Decides when the objects of deleted keys are deleted, and tracks those deletes. Used only by the control
	// loop.
	deleter *deleter

	// Accepted puts not yet handed to the writer, in key order. Used only by the control loop.
	queuedPuts *structures.Deque[*queuedPut]

	// The put handed to the writer and not yet finalized, or nil. Used only by the control loop.
	inFlightPut *lakecommon.WriteResult

	// Writes the store's metadata and tracks which metadata is durable. Used only by the control loop.
	metadataManager *metadataManager

	// Records the store's measurements.
	metrics *dataLakeMetrics

	// Times how long producers wait for room on requests.
	requestQueue *commonmetrics.QueueMeter

	// Cancels the periodic metrics sampling started with the store.
	metricsCancel context.CancelFunc
}

// Opens the store named storeName in the bucket the provided config names, for writing. Before returning, it finishes
// an interrupted rollback and recovers the store's keys by listing them.
func NewSparseDataLakeWriter(
	ctx context.Context,
	// Names the store within the bucket. Must match ^[a-zA-Z0-9_-]+$.
	storeName string,
	config SparseDataLakeConfig,
) (_ datalaketypes.SparseDataLakeWriter, err error) {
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

	storeBucket := newStoreBucket(bucket, storeName)
	// The store reads its part of the bucket only to recover its state.
	reader := newBucketReader(context.Background(), storeBucket, config)
	defer reader.Close()

	metrics, err := newDataLakeMetrics(storeName)
	if err != nil {
		return nil, fmt.Errorf("create the metrics of store %q: %w", storeName, err)
	}
	// Recovery's writes run under ctx, so that ending ctx stops them.
	recoveryWriter := newBucketWriter(ctx, storeBucket, config, metrics)
	defer recoveryWriter.Close()
	state, err := recoverState(ctx, reader, recoveryWriter)
	if err != nil {
		return nil, fmt.Errorf("open store %q: %w", storeName, err)
	}

	metadata := state.metadata
	if !metadata.IsNewStore() {
		if err := recoveryWriter.WriteMetadata(metadata.Serialize()).Wait(); err != nil {
			return nil, fmt.Errorf("write repaired metadata for store %q: %w", storeName, err)
		}
	}
	keys := structures.NewSortedMap[uint64, struct{}]()
	for _, key := range state.keys {
		keys.Put(key, struct{}{})
	}
	firstUnprunedKey := metadata.ScheduledDeletionWatermark()
	if key, _, ok := keys.PeekFront(); ok {
		firstUnprunedKey = key
	}
	writer := newBucketWriter(context.Background(), storeBucket, config, metrics)
	deleter := newDeleter(writer, keys, *metadata, state.danglingKeys)
	requestQueue := metrics.NewQueueMeter("sparse_datalake_request")
	metricsCtx, metricsCancel := context.WithCancel(context.Background())
	lake := &sparseDataLakeWriter{
		bucket:                     bucket,
		writer:                     writer,
		config:                     config,
		requests:                   make(chan any, config.RequestBufferSize),
		done:                       make(chan struct{}),
		nextKey:                    metadata.DurableWatermark(),
		scheduledDeletionWatermark: metadata.ScheduledDeletionWatermark(),
		firstUnprunedKey:           firstUnprunedKey,
		keys:                       keys,
		deleter:                    deleter,
		queuedPuts:                 structures.NewDeque[*queuedPut](),
		metadataManager: newMetadataManager(
			writer, deleter, config.MetadataWriteInterval, *metadata),
		metrics:       metrics,
		requestQueue:  requestQueue,
		metricsCancel: metricsCancel,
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

// openBucket opens the bucket the config names. It refuses a disabled config and an invalid one. The caller closes
// the bucket.
func openBucket(ctx context.Context, config SparseDataLakeConfig) (*blob.Bucket, error) {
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

// Writes the value for the provided key. See datalaketypes.SparseDataLakeWriter. It fails, leaving the store
// unchanged, when the value is larger than the configured limit.
func (s *sparseDataLakeWriter) Put(ctx context.Context, key uint64, value []byte) error {
	if err := lakecommon.CheckValueSize(uint64(len(value)), s.config.MaxValueSize); err != nil {
		return fmt.Errorf("put key %d: %w", key, err)
	}
	stream := &bytesStream{reader: bytes.NewReader(value)}
	if err := s.submitPut(ctx, &putRequest{key: key, stream: stream, reply: make(chan error, 1)}); err != nil {
		return fmt.Errorf("put key %d: %w", key, err)
	}
	return nil
}

// Writes the bytes read from the provided stream as the value for the provided key. See
// datalaketypes.SparseDataLakeWriter. A value larger than the configured limit fails the store.
func (s *sparseDataLakeWriter) PutStream(ctx context.Context, key uint64, value datalaketypes.DataLakeStream) error {
	if err := s.submitPut(ctx, &putRequest{key: key, stream: value, reply: make(chan error, 1)}); err != nil {
		return fmt.Errorf("put key %d: %w", key, err)
	}
	return nil
}

// Removes the provided key. See datalaketypes.SparseDataLakeWriter.
func (s *sparseDataLakeWriter) Delete(ctx context.Context, key uint64) error {
	request := &deleteRequest{key: key, reply: make(chan error, 1)}
	if err := s.send(ctx, request); err != nil {
		return fmt.Errorf("delete key %d: %w", key, err)
	}
	outcome, err := awaitReply(ctx, s, request.reply)
	if err != nil {
		return fmt.Errorf("delete key %d: %w", key, err)
	}
	if outcome != nil {
		return fmt.Errorf("delete key %d: %w", key, outcome)
	}
	return nil
}

// Removes every key below the provided key. See datalaketypes.SparseDataLakeWriter.
func (s *sparseDataLakeWriter) PruneBelow(ctx context.Context, key uint64) error {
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

// GetDurableWatermark returns the durable watermark. See datalaketypes.SparseDataLakeWriter.
func (s *sparseDataLakeWriter) GetDurableWatermark() uint64 {
	return s.bounds().watermark
}

// GetDeletionWatermark returns the lowest key whose object may still exist. See datalaketypes.SparseDataLakeWriter.
func (s *sparseDataLakeWriter) GetDeletionWatermark() uint64 {
	return s.bounds().deletionWatermark
}

// GetFirstKey returns the lowest key in the store. See datalaketypes.SparseDataLakeWriter.
func (s *sparseDataLakeWriter) GetFirstKey() (uint64, bool) {
	bounds := s.bounds()
	return bounds.firstKey, bounds.firstKeyOK
}

// Returns every key written and not deleted, in ascending order. See datalaketypes.SparseDataLakeWriter.
func (s *sparseDataLakeWriter) GetKeys(ctx context.Context) ([]uint64, error) {
	request := &keysRequest{reply: make(chan []uint64, 1)}
	if err := s.send(ctx, request); err != nil {
		return nil, fmt.Errorf("get keys: %w", err)
	}
	keys, err := awaitReply(ctx, s, request.reply)
	if err != nil {
		return nil, fmt.Errorf("get keys: %w", err)
	}
	return keys, nil
}

// Close makes every accepted write crash durable, then stops the store's goroutines and closes its bucket. A store
// that has failed is not flushed, and Close reports its failure. Close may be called more than once, including
// concurrently; every call waits for the store to close and returns the same outcome. See
// datalaketypes.SparseDataLakeWriter.
func (s *sparseDataLakeWriter) Close() error {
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

// Hands the provided request to the control loop and returns its outcome. It closes request.stream if the put is never
// queued, or if the control loop stops without handling it.
func (s *sparseDataLakeWriter) submitPut(ctx context.Context, request *putRequest) error {
	started := time.Now()
	defer func() { s.metrics.RecordPutCall(time.Since(started)) }()
	if err := s.send(ctx, request); err != nil {
		_ = request.stream.Close()
		return fmt.Errorf("queue the put: %w", err)
	}
	outcome, err := awaitReply(ctx, s, request.reply)
	if err != nil {
		s.closeUnhandledStream(request)
		return fmt.Errorf("wait for the put: %w", err)
	}
	if outcome != nil {
		return fmt.Errorf("put rejected: %w", outcome)
	}
	return nil
}

// closeUnhandledStream closes the stream of a queued put if the control loop has stopped without handling it. Once
// the loop handles a put, the loop or the writer closes its stream.
func (s *sparseDataLakeWriter) closeUnhandledStream(request *putRequest) {
	select {
	case <-s.done:
	default:
		// The loop may still handle the put.
		return
	}
	select {
	case <-request.reply:
		// The loop replied, so it handled the put.
	default:
		_ = request.stream.Close()
	}
}

// bounds returns the store's watermarks, first key and key count, or zero bounds once the control loop has exited.
func (s *sparseDataLakeWriter) bounds() storeBounds {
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
func (s *sparseDataLakeWriter) send(ctx context.Context, request any) error {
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
func (s *sparseDataLakeWriter) stoppedError() error {
	if s.failure != nil {
		return fmt.Errorf("data lake has failed: %w", s.failure)
	}
	return errors.New("data lake is closed")
}

// awaitReply waits for the control loop's reply to a request it was sent.
func awaitReply[T any](
	ctx context.Context,
	// The data lake whose control loop was sent the request.
	lake *sparseDataLakeWriter,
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

var _ datalaketypes.DataLakeStream = (*bytesStream)(nil)

// bytesStream is a datalaketypes.DataLakeStream over a value held in memory.
type bytesStream struct {
	// Reads the value.
	reader *bytes.Reader
}

// Read reads the next bytes of the value.
func (s *bytesStream) Read(p []byte) (int, error) {
	return s.reader.Read(p)
}

// Reset restarts the value from its first byte.
func (s *bytesStream) Reset() error {
	if _, err := s.reader.Seek(0, io.SeekStart); err != nil {
		return fmt.Errorf("seek to the start of the value: %w", err)
	}
	return nil
}

// Close does nothing.
func (s *bytesStream) Close() error {
	return nil
}
