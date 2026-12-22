package sparselake

import (
	"context"
	"fmt"
	"sync"

	commonmetrics "github.com/sei-protocol/sei-chain/sei-db/common/metrics"
	datalaketypes "github.com/sei-protocol/sei-chain/sei-db/datalake/types"
	"github.com/sei-protocol/sei-chain/sei-db/db_engine/seqlake/lakecommon"
)

var _ objectDeleter = (*bucketWriter)(nil)

// bucketWriter writes and deletes objects in a store's part of the bucket, retrying transient failures. It is not
// goroutine safe, but the results it returns are.
type bucketWriter struct {
	// The store's part of the bucket.
	storeBucket *storeBucket

	// The store's configuration.
	config SparseDataLakeConfig

	// Writes waiting for a writer goroutine. Each is a *streamPutWrite, *deleteWrite or *metadataWrite.
	queue chan any

	// The context of every write. Cancelled by Close().
	ctx context.Context

	// Cancels ctx.
	cancel context.CancelFunc

	// Tracks the writer goroutines.
	goroutineCount sync.WaitGroup

	// Tracks writes submitted and not finished.
	unfinished sync.WaitGroup

	// Holds the first failure of any write.
	firstFailure chan error

	// Receives a value when a write finishes, unless it already holds one.
	finished chan struct{}

	// Times how long producers wait for room on queue.
	queueMeter *commonmetrics.QueueMeter

	// Records the writer's measurements.
	metrics *dataLakeMetrics
}

// newBucketWriter returns a writer whose writes run under ctx, with config.WriterCount goroutines and room for
// config.WorkBufferSize writes waiting for one.
func newBucketWriter(
	ctx context.Context,
	storeBucket *storeBucket,
	config SparseDataLakeConfig,
	// Records the writer's measurements.
	metrics *dataLakeMetrics,
) *bucketWriter {
	ctx, cancel := context.WithCancel(ctx)
	queueMeter := metrics.NewQueueMeter("sparse_datalake_writer")
	w := &bucketWriter{
		storeBucket:  storeBucket,
		config:       config,
		queue:        make(chan any, config.WorkBufferSize),
		ctx:          ctx,
		cancel:       cancel,
		firstFailure: make(chan error, 1),
		finished:     make(chan struct{}, 1),
		queueMeter:   queueMeter,
		metrics:      metrics,
	}
	for range config.WriterCount {
		w.goroutineCount.Add(1)
		go func() {
			defer w.goroutineCount.Done()
			w.writerGoroutine()
		}()
	}
	queueMeter.SampleDepth(ctx, metricsSampleIntervalSeconds, func() int { return len(w.queue) })
	return w
}

// Writes the bytes read from the provided stream as the value for the provided key. The writer closes the stream when
// the write finishes.
func (w *bucketWriter) PutStream(key uint64, stream datalaketypes.DataLakeStream) *lakecommon.WriteResult {
	result := lakecommon.NewWriteResult(key)
	w.submit(&streamPutWrite{key: key, stream: stream, result: result})
	return result
}

// Deletes the provided key. Deleting an absent key succeeds.
func (w *bucketWriter) Delete(key uint64) *lakecommon.WriteResult {
	result := lakecommon.NewWriteResult(key)
	w.submit(&deleteWrite{key: key, result: result})
	return result
}

// Replaces the content of the store's metadata object with the provided bytes.
func (w *bucketWriter) WriteMetadata(data []byte) *lakecommon.WriteResult {
	result := lakecommon.NewWriteResult(0)
	w.submit(&metadataWrite{data: data, result: result})
	return result
}

// Flush waits for every write submitted so far to finish. It returns the first failure of any write the writer has
// run.
func (w *bucketWriter) Flush() error {
	w.unfinished.Wait()
	select {
	case err := <-w.firstFailure:
		// Put it back so that later calls report it too.
		w.firstFailure <- err
		return fmt.Errorf("a write failed: %w", err)
	default:
		return nil
	}
}

// Finished returns a channel that receives a value after writes finish. Several writes finishing may produce a
// single value.
func (w *bucketWriter) Finished() <-chan struct{} {
	return w.finished
}

// Close stops the writer. Writes that have not finished fail, and their streams are closed. No write may be
// submitted during or after the call.
func (w *bucketWriter) Close() {
	w.cancel()
	close(w.queue)
	w.goroutineCount.Wait()
}

// submit queues write for a writer goroutine, waiting while the queue is full.
func (w *bucketWriter) submit(write any) {
	w.unfinished.Add(1)
	commonmetrics.Send(w.queueMeter, w.queue, write)
}

// writerGoroutine finishes queued writes until the writer is closed, failing without performing them once the
// writer's context ends.
func (w *bucketWriter) writerGoroutine() {
	for write := range w.queue {
		if w.ctx.Err() != nil {
			// Failing the write rather than leaving it queued lets every wait on it return.
			w.abandon(write)
		} else {
			w.perform(write)
		}
	}
}

// perform performs write, which must be one of the write types the queue carries.
func (w *bucketWriter) perform(write any) {
	switch write := write.(type) {
	case *streamPutWrite:
		err := w.performStreamPut(write)
		_ = write.stream.Close()
		w.finish(write.result, err)
	case *deleteWrite:
		w.finish(write.result, w.performDelete(write))
	case *metadataWrite:
		w.finish(write.result, w.performMetadata(write))
	default:
		panic(fmt.Sprintf("bucket writer received a write of unknown type %T", write))
	}
}

// abandon fails write without performing it, which must be one of the write types the queue carries.
func (w *bucketWriter) abandon(write any) {
	switch write := write.(type) {
	case *streamPutWrite:
		_ = write.stream.Close()
		w.finish(write.result, fmt.Errorf("stream put of key %d abandoned: %w", write.key, w.ctx.Err()))
	case *deleteWrite:
		w.finish(write.result, fmt.Errorf("delete of key %d abandoned: %w", write.key, w.ctx.Err()))
	case *metadataWrite:
		w.finish(write.result, fmt.Errorf("metadata write abandoned: %w", w.ctx.Err()))
	default:
		panic(fmt.Sprintf("bucket writer received a write of unknown type %T", write))
	}
}

// performStreamPut writes the data object holding the value read from write.stream at write.key. A failure of the
// stream itself is not retried.
func (w *bucketWriter) performStreamPut(write *streamPutWrite) error {
	object, err := newDataObjectPutStream(write.stream, w.config)
	if err != nil {
		return fmt.Errorf("stream put of key %d: %w", write.key, err)
	}
	for retries := 0; ; retries++ {
		written, streamFailed, err := w.storeBucket.PutStream(w.ctx, write.key, object, retries > 0)
		if err == nil {
			w.metrics.RecordBytesWritten(written)
			return nil
		}
		description := fmt.Sprintf("stream put of key %d", write.key)
		if streamFailed {
			return fmt.Errorf("%s failed after %d retries: %w", description, retries, err)
		}
		retry, failure := w.retryAfter(description, err, retries)
		if !retry {
			return failure
		}
	}
}

// performDelete deletes write.key.
func (w *bucketWriter) performDelete(write *deleteWrite) error {
	for retries := 0; ; retries++ {
		err := w.storeBucket.Delete(w.ctx, write.key)
		retry, failure := w.retryAfter(fmt.Sprintf("delete of key %d", write.key), err, retries)
		if !retry {
			return failure
		}
	}
}

// performMetadata replaces the content of the store's metadata object with write.data.
func (w *bucketWriter) performMetadata(write *metadataWrite) error {
	for retries := 0; ; retries++ {
		err := w.storeBucket.WriteMetadata(w.ctx, write.data)
		retry, failure := w.retryAfter("metadata write", err, retries)
		if !retry {
			return failure
		}
	}
}

// retryAfter decides whether to attempt a write again after an attempt that returned err, sleeping the backoff
// first if so.
func (w *bucketWriter) retryAfter(
	// Describes the write for error messages and logs.
	description string,
	// The attempt's error, or nil if it succeeded.
	err error,
	// The number of times the write has already been retried.
	retries int,
) (
	// True if the write should be attempted again.
	retry bool,
	// The write's failure, if it should not be attempted again. Nil if err is nil.
	failure error,
) {
	if err == nil {
		return false, nil
	}
	if w.ctx.Err() != nil {
		return false, fmt.Errorf("%s abandoned: %w", description, err)
	}
	if !lakecommon.IsRetryableCDKError(err) || !w.config.mayRetry(retries) {
		return false, fmt.Errorf("%s failed after %d retries: %w", description, retries, err)
	}
	logger.Warn("retrying a failed backing store operation",
		"operation", description, "retry", retries+1, "err", err)
	if !lakecommon.SleepBackoff(w.ctx, w.config.RetryBackoff) {
		return false, fmt.Errorf("%s abandoned while retrying: %w", description, err)
	}
	return true, nil
}

// Completes the provided result with the provided error, recording the error if it is the writer's first failure.
func (w *bucketWriter) finish(result *lakecommon.WriteResult, err error) {
	if err != nil {
		select {
		case w.firstFailure <- err:
		default:
		}
	}
	result.Complete(err)
	w.unfinished.Done()
	select {
	case w.finished <- struct{}{}:
	default:
	}
}
