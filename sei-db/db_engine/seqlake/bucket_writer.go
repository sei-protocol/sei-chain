package seqlake

import (
	"context"
	"fmt"
	"sync"

	"go.opentelemetry.io/otel/attribute"

	commonmetrics "github.com/sei-protocol/sei-chain/sei-db/common/metrics"
)

// bucketWriter deletes objects and writes the metadata object of a store's part of the bucket, retrying transient
// failures. It is not goroutine safe, but the results it returns are.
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

// deleteWrite deletes an object.
type deleteWrite struct {
	// The name of the object deleted, under the store's prefix.
	name string

	// Receives the outcome.
	result *writeResult
}

// metadataWrite replaces the content of the store's metadata object.
type metadataWrite struct {
	// The new content of the metadata object.
	data []byte

	// Receives the outcome.
	result *writeResult
}

// newBucketWriter returns a writer whose writes run under ctx, with config.WriterCount goroutines and room for
// config.WorkBufferSize writes waiting for one.
func newBucketWriter(
	ctx context.Context,
	storeBucket *storeBucket,
	config DataLakeConfig,
	// Labels the writer's metrics.
	storeName string,
) *bucketWriter {
	ctx, cancel := context.WithCancel(ctx)
	queueMeter := commonmetrics.NewQueueMeter(
		dataLakeMeter, "datalake_writer", attribute.String("store", storeName))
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

// Deletes the object with the provided name under the store's prefix. Deleting an absent object succeeds.
func (w *bucketWriter) DeleteObject(
	name string,
	// Recorded as the result's key.
	key uint64,
) *writeResult {
	result := newWriteResult(key)
	w.submit(&deleteWrite{name: name, result: result})
	return result
}

// Replaces the content of the store's metadata object with the provided bytes.
func (w *bucketWriter) WriteMetadata(data []byte) *writeResult {
	result := newWriteResult(0)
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

// performDelete deletes the object named write.name.
func (w *bucketWriter) performDelete(write *deleteWrite) error {
	description := fmt.Sprintf("delete of object %s", write.name)
	for retries := 0; ; retries++ {
		err := w.storeBucket.DeleteObject(w.ctx, write.name)
		retry, failure := w.retryAfter(description, err, retries)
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
	if !isRetryableCDKError(err) || !w.config.mayRetry(retries) {
		return false, fmt.Errorf("%s failed after %d retries: %w", description, retries, err)
	}
	logger.Warn("retrying a failed backing store operation",
		"operation", description, "retry", retries+1, "err", err)
	if !sleepBackoff(w.ctx, w.config) {
		return false, fmt.Errorf("%s abandoned while retrying: %w", description, err)
	}
	return true, nil
}

// Completes the provided result with the provided error, recording the error if it is the writer's first failure.
func (w *bucketWriter) finish(result *writeResult, err error) {
	if err != nil {
		select {
		case w.firstFailure <- err:
		default:
		}
	}
	result.complete(err)
	w.unfinished.Done()
	select {
	case w.finished <- struct{}{}:
	default:
	}
}

// writeResult is the outcome of a write, delete or batch upload. Its err is valid once done is closed.
type writeResult struct {
	// A key the submitter associates with the write.
	key uint64

	// The write's failure, if any.
	err error

	// Closed when the write finishes.
	done chan struct{}
}

// Returns the outcome, not yet complete, of a write associated with the provided key.
func newWriteResult(key uint64) *writeResult {
	return &writeResult{key: key, done: make(chan struct{})}
}

// complete records the outcome of the write and wakes anyone waiting for it. Called exactly once.
func (result *writeResult) complete(err error) {
	result.err = err
	close(result.done)
}

// Key returns the key the submitter associated with the write.
func (result *writeResult) Key() uint64 {
	return result.key
}

// Wait blocks until the write finishes and returns its failure, if any.
func (result *writeResult) Wait() error {
	<-result.done
	return result.err
}

// Check returns the write's failure, if any, without blocking.
func (result *writeResult) Check() (
	err error,
	// False if the write has not finished, in which case err is nil.
	done bool,
) {
	select {
	case <-result.done:
		return result.err, true
	default:
		return nil, false
	}
}
