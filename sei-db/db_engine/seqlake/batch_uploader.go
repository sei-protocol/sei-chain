package seqlake

import (
	"context"
	"errors"
	"fmt"
	"sync"

	"github.com/klauspost/compress/zstd"
	"gocloud.dev/blob"

	"github.com/sei-protocol/sei-chain/sei-db/db_engine/seqlake/lakecommon"
)

// batchUploader writes each batch's values into one object as they arrive, compressing them on one goroutine while
// another streams the compressed values into the object. An object exists only once every value of its batch has been
// written to it, or once CommitPartial() commits the values written so far; a batch interrupted by Close() or a
// failure leaves no object. Batches commit in the order they start. Not goroutine safe, but the results it returns
// are.
type batchUploader struct {
	// The store's part of the bucket.
	storeBucket *storeBucket

	// The compression of the values the uploader writes.
	compression lakecommon.CompressionSchema

	// Compresses the values. Used only by the compression goroutine.
	encoder *zstd.Encoder

	// Values waiting for the compression goroutine, in key order.
	values chan uploadValue

	// Compressed values waiting for the upload goroutine, in key order. Closed when the compression goroutine
	// exits.
	compressed chan uploadValue

	// The context of every upload. Cancelled by Close(), which aborts the batch being written.
	ctx context.Context

	// Cancels ctx.
	cancel context.CancelFunc

	// Tracks the compression and upload goroutines.
	goroutineCount sync.WaitGroup

	// Receives a value when a batch commits or fails, unless it already holds one.
	finished chan struct{}

	// Records the uploader's measurements.
	metrics *dataLakeMetrics
}

// uploadValue is one value of a batch, or a request to commit the batch being written, handed through the uploader's
// goroutines.
type uploadValue struct {
	// The batch the value belongs to.
	batch batchRange

	// The value's key.
	key uint64

	// The nonce of the batch's object. Set only on the batch's first value.
	nonce uint32

	// The value. Cleared once the compression goroutine sets stored.
	value []byte

	// The value as stored with the uploader's compression. Set by the compression goroutine.
	stored []byte

	// Receives the outcome of the batch. Set only on the first value the upload of a batch receives.
	result *lakecommon.WriteResult

	// Set for a request to commit the batch being written, which carries no value. Receives the outcome.
	partialCommit chan partialCommitOutcome
}

// partialCommitOutcome is the outcome of committing a batch with only the values written so far.
type partialCommitOutcome struct {
	// The size of the committed object.
	length uint64

	// The commit's failure, if any.
	err error
}

// newBatchUploader returns an uploader with room for config.WorkBufferSize values waiting for each of its goroutines.
func newBatchUploader(
	storeBucket *storeBucket,
	config DataLakeConfig,
	// Records the uploader's measurements.
	metrics *dataLakeMetrics,
) (*batchUploader, error) {
	encoder, err := zstd.NewWriter(nil, config.Zstd.EncoderOptions()...)
	if err != nil {
		return nil, fmt.Errorf("create the zstd encoder: %w", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	u := &batchUploader{
		storeBucket: storeBucket,
		compression: config.Compression,
		encoder:     encoder,
		values:      make(chan uploadValue, config.WorkBufferSize),
		compressed:  make(chan uploadValue, config.WorkBufferSize),
		ctx:         ctx,
		cancel:      cancel,
		finished:    make(chan struct{}, 1),
		metrics:     metrics,
	}
	u.goroutineCount.Add(2)
	go func() {
		defer u.goroutineCount.Done()
		u.compressionGoroutine()
	}()
	go func() {
		defer u.goroutineCount.Done()
		u.uploadGoroutine()
	}()
	return u, nil
}

// StartBatch hands the uploader the first value of batch, waiting while the uploader's queue is full. The returned
// result completes once the batch's object exists, or fails.
func (u *batchUploader) StartBatch(
	batch batchRange,
	// The nonce of the batch's object.
	nonce uint32,
	value []byte,
) *lakecommon.WriteResult {
	result := lakecommon.NewWriteResult(batch.End())
	u.values <- uploadValue{batch: batch, key: batch.First, nonce: nonce, value: value, result: result}
	return result
}

// CommitPartial commits the object of the batch being written, holding the values handed to the uploader so far, and
// returns its size. The batch's result completes too.
func (u *batchUploader) CommitPartial() (uint64, error) {
	reply := make(chan partialCommitOutcome, 1)
	u.values <- uploadValue{partialCommit: reply}
	outcome := <-reply
	if outcome.err != nil {
		return 0, fmt.Errorf("commit the batch being written: %w", outcome.err)
	}
	return outcome.length, nil
}

// Hands the uploader a value after the first of the provided batch, waiting while the uploader's queue is full. Values
// must arrive in key order.
func (u *batchUploader) Add(batch batchRange, key uint64, value []byte) {
	u.values <- uploadValue{batch: batch, key: key, value: value}
}

// Finished returns a channel that receives a value after batches commit or fail. Several batches finishing may
// produce a single value.
func (u *batchUploader) Finished() <-chan struct{} {
	return u.finished
}

// Close stops the uploader, aborting the batch it is writing and failing every batch not yet committed. No value may
// be handed to it during or after the call.
func (u *batchUploader) Close() {
	u.cancel()
	close(u.values)
	u.goroutineCount.Wait()
}

// compressionGoroutine compresses each value handed to the uploader and passes it, and every commit request, on to the
// upload goroutine in order, until the uploader is closed.
func (u *batchUploader) compressionGoroutine() {
	defer close(u.compressed)
	for value := range u.values {
		if value.partialCommit == nil {
			value.stored = value.value
			if u.compression == lakecommon.CompressionZstd {
				value.stored = u.encoder.EncodeAll(value.value, make([]byte, 0, len(value.value)/2))
			}
			value.value = nil
		}
		u.compressed <- value
	}
}

// uploadGoroutine writes values until the uploader is closed.
func (u *batchUploader) uploadGoroutine() {
	// The upload of the batch being written, or nil between batches.
	var upload *batchUpload
	for value := range u.compressed {
		if value.partialCommit != nil {
			value.partialCommit <- u.commitPartial(upload)
			upload = nil
			continue
		}
		if value.result != nil {
			if upload != nil {
				// The previous batch is incomplete, which happens only when the uploader is closing.
				upload.abort(errors.New("a new batch started before the previous one was complete"))
			}
			upload = u.startUpload(value.batch, value.nonce, value.result)
		}
		if upload == nil {
			// The batch's first value was never received, which happens only when the uploader is closing.
			continue
		}
		upload.add(value.key, value.stored)
		if value.key == value.batch.Last {
			// The batch's result reports a failure.
			_, _ = u.commit(upload)
			upload = nil
		}
	}
	if upload != nil {
		upload.abort(fmt.Errorf("batch %s abandoned: %w", upload.batch.ObjectName(), u.ctx.Err()))
		u.signalFinished()
	}
}

// startUpload opens the object of batch, with the provided nonce, for writing. A failure to start the object is
// recorded and reported on commit.
func (u *batchUploader) startUpload(
	batch batchRange,
	nonce uint32,
	result *lakecommon.WriteResult,
) *batchUpload {
	upload := &batchUpload{batch: batch, result: result}
	upload.ctx, upload.cancel = context.WithCancel(u.ctx)
	writer, err := u.storeBucket.NewBatchWriter(upload.ctx, batch)
	if err != nil {
		upload.err = err
		return upload
	}
	upload.writer = writer
	encoder, err := newBatchObjectEncoder(writer, batchObjectHeader{nonce: nonce, compression: u.compression})
	if err != nil {
		upload.err = fmt.Errorf("start batch %s: %w", batch.ObjectName(), err)
		return upload
	}
	upload.encoder = encoder
	return upload
}

// commit finishes the object of upload's batch, which then exists, and completes the batch's result. It returns the
// object's size, or the failure the result completes with.
func (u *batchUploader) commit(upload *batchUpload) (uint64, error) {
	defer u.signalFinished()
	if upload.err != nil {
		upload.abort(upload.err)
		return 0, upload.err
	}
	if err := upload.encoder.Finish(); err != nil {
		err = fmt.Errorf("finish batch %s: %w", upload.batch.ObjectName(), err)
		upload.abort(err)
		return 0, err
	}
	err := upload.writer.Close()
	upload.cancel()
	if err != nil {
		err = fmt.Errorf("commit batch %s: %w", upload.batch.ObjectName(), err)
		upload.result.Complete(err)
		return 0, err
	}
	u.metrics.RecordBytesWritten(upload.encoder.Written())
	upload.result.Complete(nil)
	return uint64(upload.encoder.Written()), nil //nolint:gosec // Written() is never negative
}

// commitPartial commits the object of upload's batch with the values written so far.
func (u *batchUploader) commitPartial(upload *batchUpload) partialCommitOutcome {
	if upload == nil {
		return partialCommitOutcome{err: errors.New("no batch is being written")}
	}
	length, err := u.commit(upload)
	return partialCommitOutcome{length: length, err: err}
}

// signalFinished wakes the control loop to finalize finished batches.
func (u *batchUploader) signalFinished() {
	select {
	case u.finished <- struct{}{}:
	default:
	}
}

// batchUpload is the write of one batch's object.
type batchUpload struct {
	// The batch written.
	batch batchRange

	// Receives the outcome.
	result *lakecommon.WriteResult

	// The context of the write. Cancelling it before the writer closes leaves no object.
	ctx context.Context

	// Cancels ctx.
	cancel context.CancelFunc

	// Writes the object, or nil if opening it failed.
	writer *blob.Writer

	// Encodes the batch's values into the object, or nil if starting the object failed.
	encoder *batchObjectEncoder

	// The first failure of the write, if any. Values after it are dropped.
	err error
}

// Writes the stored value for the provided key into the object, unless the write has already failed.
func (b *batchUpload) add(key uint64, stored []byte) {
	if b.err != nil {
		return
	}
	if err := b.encoder.Add(stored); err != nil {
		b.err = fmt.Errorf("write key %d into batch %s: %w", key, b.batch.ObjectName(), err)
	}
}

// abort discards the object being written and fails the batch with err.
func (b *batchUpload) abort(err error) {
	b.cancel()
	if b.writer != nil {
		// Closing after cancelling discards the write, so nothing is left behind.
		_ = b.writer.Close()
	}
	b.result.Complete(err)
}
