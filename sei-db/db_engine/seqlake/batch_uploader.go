package seqlake

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"sync"

	"go.opentelemetry.io/otel/metric"
	"gocloud.dev/blob"
)

// batchUploader writes each batch's values into one object on a goroutine of its own, streaming them as they arrive.
// An object exists only once every value of its batch has been written to it, or once CommitPartial() commits the
// values written so far; a batch interrupted by Close() or a failure leaves no object. Batches commit in the order
// they start. Not goroutine safe, but the results it returns are.
type batchUploader struct {
	// The store's part of the bucket.
	storeBucket *storeBucket

	// Compresses the values.
	codec *valueCodec

	// Values waiting for the upload goroutine, in key order.
	values chan uploadValue

	// The context of every upload. Cancelled by Close(), which aborts the batch being written.
	ctx context.Context

	// Cancels ctx.
	cancel context.CancelFunc

	// Tracks the upload goroutine.
	goroutineCount sync.WaitGroup

	// Receives a value when a batch commits or fails, unless it already holds one.
	finished chan struct{}

	// Labels the uploader's measurements with its store.
	store metric.MeasurementOption
}

// uploadValue is one value of a batch, or a request to commit the batch being written, handed to the upload
// goroutine.
type uploadValue struct {
	// The batch the value belongs to.
	batch batchRange

	// The value's key.
	key uint64

	// The value.
	value []byte

	// Receives the outcome of the batch. Set only on the first value the upload of a batch receives.
	result *writeResult

	// On the first value of a continued batch, the size of the batch's existing object, whose header and records
	// the new object starts with. 0 otherwise.
	prefixLength uint64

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

// newBatchUploader returns an uploader with room for bufferSize values waiting for its goroutine.
func newBatchUploader(
	storeBucket *storeBucket,
	codec *valueCodec,
	// The number of values that may wait for the upload goroutine.
	bufferSize int,
	// Labels the uploader's measurements.
	store metric.MeasurementOption,
) *batchUploader {
	ctx, cancel := context.WithCancel(context.Background())
	u := &batchUploader{
		storeBucket: storeBucket,
		codec:       codec,
		values:      make(chan uploadValue, bufferSize),
		ctx:         ctx,
		cancel:      cancel,
		finished:    make(chan struct{}, 1),
		store:       store,
	}
	u.goroutineCount.Add(1)
	go func() {
		defer u.goroutineCount.Done()
		u.uploadGoroutine()
	}()
	return u
}

// StartBatch hands the uploader the first value of batch, waiting while the uploader's queue is full. The returned
// result completes once the batch's object exists, or fails.
func (u *batchUploader) StartBatch(batch batchRange, value []byte) *writeResult {
	result := newWriteResult(batch.End())
	u.values <- uploadValue{batch: batch, key: batch.First, value: value, result: result}
	return result
}

// ContinueBatch hands the uploader the next value of batch, whose existing object holds the batch's earlier values,
// waiting while the uploader's queue is full. The existing object was prefixLength bytes long when committed. The new
// object starts with its header and records, and replaces it once committed. The returned result completes once the
// new object exists, or fails.
func (u *batchUploader) ContinueBatch(batch batchRange, prefixLength uint64, key uint64, value []byte) *writeResult {
	result := newWriteResult(batch.End())
	u.values <- uploadValue{batch: batch, key: key, value: value, result: result, prefixLength: prefixLength}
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

// uploadGoroutine writes values until the uploader is closed.
func (u *batchUploader) uploadGoroutine() {
	// The upload of the batch being written, or nil between batches.
	var upload *batchUpload
	for value := range u.values {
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
			upload = u.startUpload(value.batch, value.result, value.key, value.prefixLength)
		}
		if upload == nil {
			// The batch's first value was never received, which happens only when the uploader is closing.
			continue
		}
		upload.add(value.key, value.value)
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

// startUpload opens the object of batch for writing, its first value being the one at key. When prefixLength is not
// 0, the batch's existing object is prefixLength bytes long and holds the keys below key, and the new object starts
// with its header and records. A failure to start the object is recorded and reported on commit.
func (u *batchUploader) startUpload(
	batch batchRange,
	result *writeResult,
	key uint64,
	prefixLength uint64,
) *batchUpload {
	upload := &batchUpload{batch: batch, result: result}
	upload.ctx, upload.cancel = context.WithCancel(u.ctx)
	writer, err := u.storeBucket.NewBatchWriter(upload.ctx, batch)
	if err != nil {
		upload.err = err
		return upload
	}
	upload.writer = writer
	if prefixLength == 0 {
		encoder, err := newBatchObjectEncoder(writer, u.codec)
		if err != nil {
			upload.err = fmt.Errorf("start batch %s: %w", batch.ObjectName(), err)
			return upload
		}
		upload.encoder = encoder
		return upload
	}
	compression, recordEnds, err := u.copyPrefix(upload.ctx, batch, prefixLength, key-batch.First, writer)
	if err != nil {
		upload.err = fmt.Errorf("continue batch %s: %w", batch.ObjectName(), err)
		return upload
	}
	upload.encoder = newContinuingBatchObjectEncoder(writer, u.codec, compression, recordEnds)
	return upload
}

// Copies the header and records of the batch's existing object to the provided writer, and returns the compression
// the object's header names and the end offset of each record copied, in key order.
func (u *batchUploader) copyPrefix(
	ctx context.Context,
	batch batchRange,
	// The size of the existing object as last recorded. The object read may since have been replaced by a
	// continuation of it, which starts with the same header and records.
	length uint64,
	// The number of records the existing object holds.
	recordCount uint64,
	out io.Writer,
) (CompressionSchema, []uint64, error) {
	object, size, found, err := u.storeBucket.OpenBatch(ctx, batch, 0)
	if err != nil {
		return 0, nil, fmt.Errorf("open the existing object: %w", err)
	}
	if !found {
		return 0, nil, errors.New("the existing object is missing")
	}
	// The object is only read, so closing it cannot lose anything.
	defer func() { _ = object.Close() }()
	indexSize := recordCount * indexEntrySize
	if size < length || length < batchObjectHeaderSize+indexSize {
		return 0, nil, fmt.Errorf("the existing object is %d bytes, which holds no %d byte object of %d "+
			"records", size, length, recordCount)
	}
	header := make([]byte, batchObjectHeaderSize)
	if _, err := io.ReadFull(object, header); err != nil {
		return 0, nil, fmt.Errorf("read the existing object's header: %w", err)
	}
	compression, err := parseBatchObjectHeader(header)
	if err != nil {
		return 0, nil, fmt.Errorf("parse the existing object's header: %w", err)
	}
	if _, err := out.Write(header); err != nil {
		return 0, nil, fmt.Errorf("copy the existing object's header: %w", err)
	}
	recordEnds, err := u.copyRecords(object, out, recordCount, length-indexSize)
	if err != nil {
		return 0, nil, fmt.Errorf("copy the existing object's records: %w", err)
	}
	return compression, recordEnds, nil
}

// Copies the provided number of records from in, positioned at an object's first record, to out, and returns the end
// offset of each in key order.
func (u *batchUploader) copyRecords(
	in io.Reader,
	out io.Writer,
	recordCount uint64,
	// The offset at which the records must end.
	recordsEnd uint64,
) ([]uint64, error) {
	recordEnds := make([]uint64, 0, recordCount)
	offset := uint64(batchObjectHeaderSize)
	lengthBytes := make([]byte, recordLengthSize)
	for range recordCount {
		if _, err := io.ReadFull(in, lengthBytes); err != nil {
			return nil, fmt.Errorf("read the stored length of the record at offset %d: %w", offset, err)
		}
		length := binary.BigEndian.Uint64(lengthBytes)
		if err := checkStoredLength(length, u.codec.MaxStoredValueSize()); err != nil {
			return nil, fmt.Errorf("the record at offset %d: %w", offset, err)
		}
		if recordsEnd-offset < recordLengthSize || length > recordsEnd-offset-recordLengthSize {
			return nil, fmt.Errorf("the record at offset %d is %d bytes, past the end of the records at %d",
				offset, length, recordsEnd)
		}
		if _, err := out.Write(lengthBytes); err != nil {
			return nil, fmt.Errorf("write the stored length of the record at offset %d: %w", offset, err)
		}
		//nolint:gosec // a record never nears 2^63 bytes
		if _, err := io.CopyN(out, in, int64(length)); err != nil {
			return nil, fmt.Errorf("copy the record at offset %d: %w", offset, err)
		}
		offset += recordLengthSize + length
		recordEnds = append(recordEnds, offset)
	}
	if offset != recordsEnd {
		return nil, fmt.Errorf("the records end at offset %d, not at %d", offset, recordsEnd)
	}
	return recordEnds, nil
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
		upload.result.complete(err)
		return 0, err
	}
	recordBytesWritten(u.store, upload.encoder.Written())
	upload.result.complete(nil)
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
	result *writeResult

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

// Writes the value for the provided key into the object, unless the write has already failed.
func (b *batchUpload) add(key uint64, value []byte) {
	if b.err != nil {
		return
	}
	if err := b.encoder.Add(value); err != nil {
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
	b.result.complete(err)
}
