package sparselake

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"sync"

	"github.com/sei-protocol/sei-chain/sei-db/db_engine/seqlake/lakecommon"
	"gocloud.dev/blob"
)

// bucketReader reads a store's part of the bucket, retrying transient failures. It is goroutine safe.
type bucketReader struct {
	// The store's part of the bucket.
	storeBucket *storeBucket

	// The store's configuration.
	config SparseDataLakeConfig

	// Hands reads to idle reader goroutines. Each is a *getRead, *streamRead, *hasRead, *metadataRead or
	// *keyPageRead.
	queue chan any

	// Cancelled by Close().
	ctx context.Context

	// Cancels ctx.
	cancel context.CancelFunc

	// Tracks the reader goroutines.
	goroutineCount sync.WaitGroup
}

// newBucketReader returns a reader with config.ReaderCount goroutines, which stops when ctx ends or Close() is
// called.
func newBucketReader(
	ctx context.Context,
	storeBucket *storeBucket,
	config SparseDataLakeConfig,
) *bucketReader {
	ctx, cancel := context.WithCancel(ctx)
	r := &bucketReader{
		storeBucket: storeBucket,
		config:      config,
		queue:       make(chan any),
		ctx:         ctx,
		cancel:      cancel,
	}
	for range config.ReaderCount {
		r.goroutineCount.Add(1)
		go func() {
			defer r.goroutineCount.Done()
			r.readerGoroutine()
		}()
	}
	return r
}

// Starts reading the whole value for the provided key.
func (r *bucketReader) Get(ctx context.Context, key uint64) *getResult {
	result := newGetResult(key)
	if err := r.submit(ctx, &getRead{key: key, result: result}); err != nil {
		result.complete(nil, false, fmt.Errorf("read of key %d abandoned: %w", key, err))
	}
	return result
}

// Opens a reader over the value for the provided key. The caller must close it.
func (r *bucketReader) GetStream(
	ctx context.Context,
	key uint64,
) (
	value io.ReadCloser,
	// False if the key's object does not exist.
	found bool,
	err error,
) {
	read := &streamRead{key: key, done: make(chan struct{})}
	if err := r.submit(ctx, read); err != nil {
		return nil, false, fmt.Errorf("stream read of key %d abandoned: %w", key, err)
	}
	if err := waitForRead(ctx, read.done); err != nil {
		go closeOrphanedStream(read)
		return nil, false, fmt.Errorf("stream read of key %d: %w", key, err)
	}
	return read.stream, read.found, read.err
}

// Waits for the provided read to finish and closes the stream it opened, if any.
func closeOrphanedStream(read *streamRead) {
	<-read.done
	if read.stream != nil {
		_ = read.stream.Close()
	}
}

// Reports whether the object holding the provided key exists.
func (r *bucketReader) Has(ctx context.Context, key uint64) (bool, error) {
	read := &hasRead{key: key, done: make(chan struct{})}
	if err := r.submit(ctx, read); err != nil {
		return false, fmt.Errorf("existence check of key %d abandoned: %w", key, err)
	}
	if err := waitForRead(ctx, read.done); err != nil {
		return false, fmt.Errorf("existence check of key %d: %w", key, err)
	}
	return read.found, read.err
}

// ReadMetadata returns the content of the store's metadata object.
func (r *bucketReader) ReadMetadata(
	ctx context.Context,
) (
	data []byte,
	// False if the metadata object does not exist.
	found bool,
	err error,
) {
	read := &metadataRead{done: make(chan struct{})}
	if err := r.submit(ctx, read); err != nil {
		return nil, false, fmt.Errorf("metadata read abandoned: %w", err)
	}
	if err := waitForRead(ctx, read.done); err != nil {
		return nil, false, fmt.Errorf("metadata read: %w", err)
	}
	return read.data, read.found, read.err
}

// ListKeys returns every key that has an object in the store's part of the bucket, in ascending order.
func (r *bucketReader) ListKeys(ctx context.Context) ([]uint64, error) {
	var keys []uint64
	for pageToken := blob.FirstPageToken; len(pageToken) > 0; {
		read := &keyPageRead{pageToken: pageToken, done: make(chan struct{})}
		if err := r.submit(ctx, read); err != nil {
			return nil, fmt.Errorf("key listing abandoned: %w", err)
		}
		if err := waitForRead(ctx, read.done); err != nil {
			return nil, fmt.Errorf("key listing: %w", err)
		}
		if read.err != nil {
			return nil, read.err
		}
		for _, name := range read.names {
			key, err := parseObjectName(name)
			if err != nil {
				return nil, fmt.Errorf("parse object name %q: %w", name, err)
			}
			keys = append(keys, key)
		}
		pageToken = read.nextPageToken
	}
	return keys, nil
}

// Close stops the reader. Reads that have not finished fail.
func (r *bucketReader) Close() {
	r.cancel()
	r.goroutineCount.Wait()
}

// Hands the provided read to a reader goroutine, waiting until one is idle.
func (r *bucketReader) submit(ctx context.Context, read any) error {
	select {
	case r.queue <- read:
		return nil
	case <-ctx.Done():
		return fmt.Errorf("wait for an idle reader: %w", ctx.Err())
	case <-r.ctx.Done():
		return fmt.Errorf("reader is closed: %w", r.ctx.Err())
	}
}

// readerGoroutine performs reads until the reader is closed.
func (r *bucketReader) readerGoroutine() {
	for {
		select {
		case <-r.ctx.Done():
			return
		case read := <-r.queue:
			r.perform(read)
		}
	}
}

// Performs the provided read, which must be one of the read types the queue carries.
func (r *bucketReader) perform(read any) {
	switch read := read.(type) {
	case *getRead:
		r.performGet(read)
	case *streamRead:
		r.performStream(read)
	case *hasRead:
		r.performHas(read)
	case *metadataRead:
		r.performMetadata(read)
	case *keyPageRead:
		r.performKeyPage(read)
	default:
		panic(fmt.Sprintf("bucket reader received a read of unknown type %T", read))
	}
}

// performGet reads the whole value at read.key through a stream over its object.
func (r *bucketReader) performGet(read *getRead) {
	stream, found, err := r.openStream(read.key)
	if err != nil || !found {
		read.result.complete(nil, found, err)
		return
	}
	defer func() { _ = stream.Close() }()
	var value bytes.Buffer
	if _, err := value.ReadFrom(stream); err != nil {
		read.result.complete(nil, false, fmt.Errorf("read of key %d: %w", read.key, err))
		return
	}
	read.result.complete(value.Bytes(), true, nil)
}

// performStream opens a reader over the value at read.key.
func (r *bucketReader) performStream(read *streamRead) {
	defer close(read.done)
	read.stream, read.found, read.err = r.openStream(read.key)
}

// Opens a reader over the value for the provided key, retrying transient failures to open its object.
func (r *bucketReader) openStream(
	key uint64,
) (
	value io.ReadCloser,
	// False if the key's object does not exist.
	found bool,
	err error,
) {
	for retries := 0; ; retries++ {
		stream, found, err := r.storeBucket.GetStream(r.ctx, key)
		retry, failure := r.retryAfter(fmt.Sprintf("stream read of key %d", key), err, retries)
		if retry {
			continue
		}
		if failure != nil || !found {
			return nil, false, failure
		}
		// Outside the retry loop, since a malformed object reads the same on every attempt.
		value, err := openDataObjectGetStream(stream, r.config)
		if err != nil {
			_ = stream.Close()
			return nil, false, fmt.Errorf("stream read of key %d: %w", key, err)
		}
		return value, true, nil
	}
}

// performHas checks whether the object holding read.key exists.
func (r *bucketReader) performHas(read *hasRead) {
	defer close(read.done)
	for retries := 0; ; retries++ {
		var err error
		read.found, err = r.storeBucket.Has(r.ctx, read.key)
		description := fmt.Sprintf("existence check of key %d", read.key)
		retry, failure := r.retryAfter(description, err, retries)
		if !retry {
			read.err = failure
			return
		}
	}
}

// performMetadata reads the store's metadata object.
func (r *bucketReader) performMetadata(read *metadataRead) {
	defer close(read.done)
	for retries := 0; ; retries++ {
		var err error
		read.data, read.found, err = r.storeBucket.ReadMetadata(r.ctx)
		retry, failure := r.retryAfter("metadata read", err, retries)
		if !retry {
			read.err = failure
			return
		}
	}
}

// performKeyPage lists the page of the store's data objects named by read.pageToken.
func (r *bucketReader) performKeyPage(read *keyPageRead) {
	defer close(read.done)
	for retries := 0; ; retries++ {
		var err error
		read.names, read.nextPageToken, err = r.storeBucket.ListPage(r.ctx, read.pageToken)
		retry, failure := r.retryAfter("key listing", err, retries)
		if !retry {
			read.err = failure
			return
		}
	}
}

// retryAfter decides whether to attempt a read again after an attempt that returned err, sleeping the backoff
// first if so.
func (r *bucketReader) retryAfter(
	// Describes the read for error messages and logs.
	description string,
	// The attempt's error, or nil if it succeeded.
	err error,
	// The number of times the read has already been retried.
	retries int,
) (
	// True if the read should be attempted again.
	retry bool,
	// The read's failure, if it should not be attempted again. Nil if err is nil.
	failure error,
) {
	if err == nil {
		return false, nil
	}
	if r.ctx.Err() != nil {
		return false, fmt.Errorf("%s abandoned: %w", description, err)
	}
	if !lakecommon.IsRetryableCDKError(err) || !r.config.mayRetry(retries) {
		return false, fmt.Errorf("%s failed after %d retries: %w", description, retries, err)
	}
	logger.Warn("retrying a failed backing store operation",
		"operation", description, "retry", retries+1, "err", err)
	if !lakecommon.SleepBackoff(r.ctx, r.config.RetryBackoff) {
		return false, fmt.Errorf("%s abandoned while retrying: %w", description, err)
	}
	return true, nil
}
