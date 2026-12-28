package seqlake

import (
	"context"
	"fmt"
	"io"
	"sync"

	"github.com/sei-protocol/sei-chain/sei-db/db_engine/seqlake/lakecommon"
	"gocloud.dev/blob"
)

// bucketReader opens, checks and lists a store's batch files and reads its metadata, retrying transient failures. It is
// goroutine safe.
type bucketReader struct {
	// The store's part of the bucket.
	storeBucket *storeBucket

	// The store's configuration.
	config DataLakeConfig

	// Hands reads to idle reader goroutines. Each is an *openRead, *rangeRead, *hasRead, *metadataRead or
	// *listRead.
	queue chan any

	// Cancelled by Close().
	ctx context.Context

	// Cancels ctx.
	cancel context.CancelFunc

	// Tracks the reader goroutines.
	goroutineCount sync.WaitGroup
}

// openRead opens a reader over a batch file. Its fields other than batch and offset are valid once done is closed.
type openRead struct {
	// The batch whose batch file is opened.
	batch BatchDescriptor

	// The offset in the batch file at which reading starts.
	offset uint64

	// The reader opened.
	stream io.ReadCloser

	// The size of the whole batch file.
	size uint64

	// False if the batch file does not exist.
	found bool

	// The read's failure, if any.
	err error

	// Closed when the read finishes.
	done chan struct{}
}

// rangeRead reads a range of a batch file whole. Its fields other than batch, offset and length are valid once done
// is closed.
type rangeRead struct {
	// The batch whose batch file is read.
	batch BatchDescriptor

	// The offset in the batch file of the first byte read.
	offset uint64

	// The number of bytes read.
	length uint64

	// The bytes read, fewer than length only if the batch file ends inside the range.
	data []byte

	// The size of the whole batch file.
	size uint64

	// False if the batch file does not exist.
	found bool

	// The read's failure, if any.
	err error

	// Closed when the read finishes.
	done chan struct{}
}

// hasRead checks whether a batch file exists. Its fields other than batch are valid once done is closed.
type hasRead struct {
	// The batch whose batch file is checked.
	batch BatchDescriptor

	// True if the batch file exists.
	found bool

	// The read's failure, if any.
	err error

	// Closed when the read finishes.
	done chan struct{}
}

// metadataRead reads the store's metadata file. Its fields are valid once done is closed.
type metadataRead struct {
	// The content of the metadata file.
	data []byte

	// False if the metadata file does not exist.
	found bool

	// The read's failure, if any.
	err error

	// Closed when the read finishes.
	done chan struct{}
}

// listRead lists one page of the store's batch files whose names start with a prefix. Its fields other than namePrefix
// and pageToken are valid once done is closed.
type listRead struct {
	// The prefix of the names listed.
	namePrefix string

	// The token naming the page.
	pageToken []byte

	// The names of the batch files listed.
	names []string

	// The token naming the next page, or empty if this page was the last.
	nextPageToken []byte

	// The read's failure, if any.
	err error

	// Closed when the read finishes.
	done chan struct{}
}

// newBucketReader returns a reader with config.ReaderCount goroutines, which stops when ctx ends or Close() is
// called.
func newBucketReader(
	ctx context.Context,
	storeBucket *storeBucket,
	config DataLakeConfig,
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

// Opens a reader over the batch file holding the provided batch, from the provided offset to its end. The caller must
// close it.
func (r *bucketReader) OpenBatch(
	ctx context.Context,
	batch BatchDescriptor,
	offset uint64,
) (
	stream io.ReadCloser,
	// The size of the whole batch file.
	size uint64,
	// False if the batch file does not exist.
	found bool,
	err error,
) {
	read := &openRead{batch: batch, offset: offset, done: make(chan struct{})}
	if err := r.submit(ctx, read); err != nil {
		return nil, 0, false, fmt.Errorf("open of batch %s abandoned: %w", batch.FileName(), err)
	}
	if err := waitForRead(ctx, read.done); err != nil {
		go closeOrphanedFile(read)
		return nil, 0, false, fmt.Errorf("open of batch %s: %w", batch.FileName(), err)
	}
	return read.stream, read.size, read.found, read.err
}

// Waits for the provided read to finish and closes the reader it opened, if any.
func closeOrphanedFile(read *openRead) {
	<-read.done
	if read.stream != nil {
		_ = read.stream.Close()
	}
}

// Reads the provided range of the batch file holding the provided batch whole.
func (r *bucketReader) ReadBatchRange(
	ctx context.Context,
	batch BatchDescriptor,
	// The offset in the batch file of the first byte read.
	offset uint64,
	// The number of bytes read.
	length uint64,
) (
	// The bytes read, fewer than length only if the batch file ends inside the range.
	data []byte,
	// The size of the whole batch file.
	size uint64,
	// False if the batch file does not exist.
	found bool,
	err error,
) {
	read := &rangeRead{batch: batch, offset: offset, length: length, done: make(chan struct{})}
	if err := r.submit(ctx, read); err != nil {
		return nil, 0, false, fmt.Errorf("range read of batch %s abandoned: %w", batch.FileName(), err)
	}
	if err := waitForRead(ctx, read.done); err != nil {
		return nil, 0, false, fmt.Errorf("range read of batch %s: %w", batch.FileName(), err)
	}
	return read.data, read.size, read.found, read.err
}

// Reports whether the batch file holding the provided batch exists.
func (r *bucketReader) HasBatch(ctx context.Context, batch BatchDescriptor) (bool, error) {
	read := &hasRead{batch: batch, done: make(chan struct{})}
	if err := r.submit(ctx, read); err != nil {
		return false, fmt.Errorf("existence check of batch %s abandoned: %w", batch.FileName(), err)
	}
	if err := waitForRead(ctx, read.done); err != nil {
		return false, fmt.Errorf("existence check of batch %s: %w", batch.FileName(), err)
	}
	return read.found, read.err
}

// ReadMetadata returns the content of the store's metadata file.
func (r *bucketReader) ReadMetadata(
	ctx context.Context,
) (
	data []byte,
	// False if the metadata file does not exist.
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

// Returns the names of the store's batch files whose first key is at or above the provided key, in ascending order of
// first key. It lists only the name prefixes that cover those names, so its cost does not grow with the batch files
// below that key.
func (r *bucketReader) ListFilesFrom(ctx context.Context, key uint64) ([]string, error) {
	var names []string
	for _, prefix := range prefixesAtOrAbove(key) {
		for pageToken := blob.FirstPageToken; len(pageToken) > 0; {
			read := &listRead{namePrefix: prefix, pageToken: pageToken, done: make(chan struct{})}
			if err := r.submit(ctx, read); err != nil {
				return nil, fmt.Errorf("listing abandoned: %w", err)
			}
			if err := waitForRead(ctx, read.done); err != nil {
				return nil, fmt.Errorf("listing: %w", err)
			}
			if read.err != nil {
				return nil, read.err
			}
			names = append(names, read.names...)
			pageToken = read.nextPageToken
		}
	}
	return names, nil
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
	case *openRead:
		r.performOpen(read)
	case *rangeRead:
		r.performRange(read)
	case *hasRead:
		r.performHas(read)
	case *metadataRead:
		r.performMetadata(read)
	case *listRead:
		r.performList(read)
	default:
		panic(fmt.Sprintf("bucket reader received a read of unknown type %T", read))
	}
}

// performOpen opens a reader over the batch file holding read.batch.
func (r *bucketReader) performOpen(read *openRead) {
	defer close(read.done)
	description := fmt.Sprintf("open of batch %s", read.batch.FileName())
	for retries := 0; ; retries++ {
		var err error
		read.stream, read.size, read.found, err = r.storeBucket.OpenBatch(r.ctx, read.batch, read.offset)
		retry, failure := r.retryAfter(description, err, retries)
		if !retry {
			read.err = failure
			return
		}
	}
}

// performRange reads the range read names of the batch file holding read.batch.
func (r *bucketReader) performRange(read *rangeRead) {
	defer close(read.done)
	description := fmt.Sprintf("range read of batch %s", read.batch.FileName())
	for retries := 0; ; retries++ {
		var err error
		read.data, read.size, read.found, err = r.storeBucket.ReadBatchRange(
			r.ctx, read.batch, read.offset, read.length)
		retry, failure := r.retryAfter(description, err, retries)
		if !retry {
			read.err = failure
			return
		}
	}
}

// performHas checks whether the batch file holding read.batch exists.
func (r *bucketReader) performHas(read *hasRead) {
	defer close(read.done)
	description := fmt.Sprintf("existence check of batch %s", read.batch.FileName())
	for retries := 0; ; retries++ {
		var err error
		read.found, err = r.storeBucket.HasBatch(r.ctx, read.batch)
		retry, failure := r.retryAfter(description, err, retries)
		if !retry {
			read.err = failure
			return
		}
	}
}

// performMetadata reads the store's metadata file.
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

// performList lists the page of the store's batch files named by read.pageToken.
func (r *bucketReader) performList(read *listRead) {
	defer close(read.done)
	for retries := 0; ; retries++ {
		var err error
		read.names, read.nextPageToken, err = r.storeBucket.ListPage(r.ctx, read.namePrefix, read.pageToken)
		retry, failure := r.retryAfter("listing", err, retries)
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

// waitForRead blocks until done is closed or ctx ends.
func waitForRead(ctx context.Context, done <-chan struct{}) error {
	select {
	case <-done:
		return nil
	case <-ctx.Done():
		return fmt.Errorf("stop waiting for the read: %w", ctx.Err())
	}
}
