package seqlake

import (
	"context"
	"encoding/binary"
	"fmt"

	"gocloud.dev/blob"

	"github.com/sei-protocol/sei-chain/sei-db/db_engine/seqlake/lakecommon"
)

// batchFileWriter writes one batch file into the bucket, one value at a time. The batch file exists only once Close()
// succeeds. Not goroutine safe.
type batchFileWriter struct {
	// The batch the batch file holds.
	batch BatchDescriptor

	// Completed by Close() or Abort().
	result *lakecommon.WriteResult

	// Cancels the context of the write. Cancelling it before the stream closes leaves no batch file.
	cancel context.CancelFunc

	// The stream into the bucket the batch file is written to, or nil if opening it failed.
	stream *blob.Writer

	// The offset just past each value written so far, in key order. Close() writes them out.
	valueEnds []uint64

	// The number of bytes written to the stream so far.
	bytesWritten int64

	// The first failure of the write, or nil. Values after it are dropped, and Close() reports it.
	err error
}

// Opens a writer of the batch file holding the provided batch and writes its header. A failure is reported by Close().
func openBatchFileWriter(
	ctx context.Context,
	storeBucket *storeBucket,
	batch BatchDescriptor,
	header batchHeader,
	// Completed by Close() or Abort() with the outcome of the write.
	result *lakecommon.WriteResult,
) *batchFileWriter {
	ctx, cancel := context.WithCancel(ctx)
	w := &batchFileWriter{batch: batch, result: result, cancel: cancel}
	stream, err := storeBucket.NewBatchWriter(ctx, batch)
	if err != nil {
		w.err = fmt.Errorf("open batch %s: %w", batch.FileName(), err)
		return w
	}
	w.stream = stream
	if err := w.write(serializeBatchHeader(header)); err != nil {
		w.err = fmt.Errorf("write the header of batch %s: %w", batch.FileName(), err)
	}
	return w
}

// WriteNextValue writes the value of the batch's next key. Call it once per key, in key order, starting with the
// batch's first key; closing before the last key leaves a partial batch file. A failure is reported by Close(). Must
// not be called after Close() or Abort().
func (w *batchFileWriter) WriteNextValue(
	// The value as the batch file stores it: compressed with the compression its header names.
	stored []byte,
) {
	if w.err != nil {
		return
	}
	key := w.batch.First + uint64(len(w.valueEnds))
	if err := w.write(binary.BigEndian.AppendUint64(nil, uint64(len(stored)))); err != nil {
		w.err = fmt.Errorf("write the stored length of key %d into batch %s: %w",
			key, w.batch.FileName(), err)
		return
	}
	if err := w.write(stored); err != nil {
		w.err = fmt.Errorf("write the stored value of key %d into batch %s: %w", key, w.batch.FileName(), err)
		return
	}
	w.valueEnds = append(w.valueEnds, uint64(w.bytesWritten)) //nolint:gosec // bytesWritten is never negative
}

// Close commits the batch file and returns its size, completing the result passed to openBatchFileWriter() with the
// outcome. If any write failed, it discards the batch file and returns that failure.
func (w *batchFileWriter) Close() (fileSize uint64, err error) {
	if w.err == nil {
		if err := w.write(serializeBatchIndex(w.valueEnds, w.batch.Len())); err != nil {
			w.err = fmt.Errorf("write the index of batch %s: %w", w.batch.FileName(), err)
		}
	}
	if w.err != nil {
		w.discard()
		w.result.Complete(w.err)
		return 0, w.err
	}
	err = w.stream.Close()
	w.cancel()
	if err != nil {
		err = fmt.Errorf("commit batch %s: %w", w.batch.FileName(), err)
		w.result.Complete(err)
		return 0, err
	}
	w.result.Complete(nil)
	return uint64(w.bytesWritten), nil //nolint:gosec // bytesWritten is never negative
}

// Abort discards the batch file and completes the result passed to openBatchFileWriter() with the provided failure.
// Call it instead of Close().
func (w *batchFileWriter) Abort(err error) {
	w.discard()
	w.result.Complete(fmt.Errorf("abort batch %s: %w", w.batch.FileName(), err))
}

// discard ends the write without leaving a batch file.
func (w *batchFileWriter) discard() {
	w.cancel()
	if w.stream != nil {
		// Closing after cancelling discards the write.
		_ = w.stream.Close()
	}
}

// Writes the provided bytes to the stream.
func (w *batchFileWriter) write(data []byte) error {
	n, err := w.stream.Write(data)
	w.bytesWritten += int64(n)
	if err != nil {
		return fmt.Errorf("write %d bytes: %w", len(data), err)
	}
	return nil
}
