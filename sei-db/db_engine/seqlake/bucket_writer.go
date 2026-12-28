package seqlake

import (
	"context"
	"fmt"
	"sync"

	commonmetrics "github.com/sei-protocol/sei-chain/sei-db/common/metrics"
	"github.com/sei-protocol/sei-chain/sei-db/db_engine/seqlake/lakecommon"
)

// bucketWriter deletes batch files and writes the metadata file of a store's part of the bucket, retrying transient
// failures. Not goroutine safe.
type bucketWriter struct {
	// The store's part of the bucket.
	storeBucket *storeBucket

	// The store's configuration.
	config DataLakeConfig

	// Writes waiting for a writer goroutine. Each is a *deleteWrite or *metadataWrite.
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
}

// deleteWrite deletes a batch file.
type deleteWrite struct {
	// The name of the batch file deleted, under the store's prefix.
	name string

	// Completed once the delete finishes.
	result *lakecommon.WriteResult
}

// metadataWrite replaces the content of the store's metadata file.
type metadataWrite struct {
	// The new content of the metadata file.
	data []byte

	// Completed once the write finishes.
	result *lakecommon.WriteResult
}

// newBucketWriter returns a running writer whose writes run under ctx, performing up to config.WriterCount writes at
// once. Submitting a write blocks while config.WorkBufferSize writes are waiting.
func newBucketWriter(
	ctx context.Context,
	storeBucket *storeBucket,
	config DataLakeConfig,
	// Records the writer's measurements.
	metrics *dataLakeMetrics,
) *bucketWriter {
	ctx, cancel := context.WithCancel(ctx)
	queueMeter := metrics.NewQueueMeter("datalake_writer")
	w := &bucketWriter{
		storeBucket:  storeBucket,
		config:       config,
		queue:        make(chan any, config.WorkBufferSize),
		ctx:          ctx,
		cancel:       cancel,
		firstFailure: make(chan error, 1),
		finished:     make(chan struct{}, 1),
		queueMeter:   queueMeter,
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

// Deletes the batch file with the provided name under the store's prefix. Deleting an absent batch file succeeds.
func (w *bucketWriter) DeleteFile(
	name string,
	// Recorded as the result's key.
	key uint64,
) *lakecommon.WriteResult {
	result := lakecommon.NewWriteResult(key)
	w.submit(&deleteWrite{name: name, result: result})
	return result
}

// Replaces the content of the store's metadata file with the provided bytes.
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

// Close stops the writer. Writes that have not finished fail. No write may be submitted during or after the call.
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
		switch write := write.(type) {
		case *deleteWrite:
			w.finish(write.result, w.performDelete(write))
		case *metadataWrite:
			w.finish(write.result, w.performMetadata(write))
		default:
			panic(fmt.Sprintf("bucket writer received a write of unknown type %T", write))
		}
	}
}

// performDelete deletes the batch file named write.name.
func (w *bucketWriter) performDelete(write *deleteWrite) error {
	description := fmt.Sprintf("delete of batch file %s", write.name)
	for retries := 0; ; retries++ {
		err := w.storeBucket.DeleteFile(w.ctx, write.name)
		retry, failure := w.retryAfter(description, err, retries)
		if !retry {
			return failure
		}
	}
}

// performMetadata replaces the content of the store's metadata file with write.data.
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
// first if so. A write is never attempted once the writer's context has ended.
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
