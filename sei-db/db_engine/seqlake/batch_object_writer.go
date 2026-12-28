package seqlake

import (
	"context"
	"encoding/binary"
	"fmt"

	"gocloud.dev/blob"

	"github.com/sei-protocol/sei-chain/sei-db/db_engine/seqlake/lakecommon"
)

// batchObjectVersion is the format version written at the start of every batch object.
const batchObjectVersion uint32 = 1

// batchObjectHeaderSize is the size in bytes of the header at the start of every batch object.
const batchObjectHeaderSize = 4 + 4 + 4

// batchObjectWriter writes one batch object into the bucket, one value at a time, and reports the outcome on the
// batch's result. The object exists only once Close() succeeds. Not goroutine safe.
type batchObjectWriter struct {
	// The batch the object holds.
	batch BatchDescriptor

	// Receives the outcome of the write.
	result *lakecommon.WriteResult

	// Cancels the context of the write. Cancelling it before the stream closes leaves no object.
	cancel context.CancelFunc

	// The stream into the bucket the object is written to, or nil if opening it failed.
	stream *blob.Writer

	// The offset just past each value written so far, in key order. Close() writes them out.
	recordEnds []uint64

	// The number of bytes written to the stream so far.
	bytesWritten int64

	// The first failure of the write, or nil. Values after it are dropped, and Close() reports it.
	err error
}

// batchObjectHeader is the header at the start of a batch object, apart from its version.
type batchObjectHeader struct {
	// Incremented each time the object is rewritten under the same name, so a reader can tell whether two reads saw
	// the same version of the object.
	nonce uint32

	// The compression applied to every value in the object.
	compression lakecommon.CompressionSchema
}

// Opens a writer of the object holding the provided batch and writes its header. A failure is reported by Close().
func openBatchObjectWriter(
	ctx context.Context,
	storeBucket *storeBucket,
	batch BatchDescriptor,
	header batchObjectHeader,
	// Receives the outcome of the write.
	result *lakecommon.WriteResult,
) *batchObjectWriter {
	ctx, cancel := context.WithCancel(ctx)
	w := &batchObjectWriter{batch: batch, result: result, cancel: cancel}
	stream, err := storeBucket.NewBatchWriter(ctx, batch)
	if err != nil {
		w.err = fmt.Errorf("open batch %s: %w", batch.ObjectName(), err)
		return w
	}
	w.stream = stream
	if err := w.write(serializeBatchObjectHeader(header)); err != nil {
		w.err = fmt.Errorf("write the header of batch %s: %w", batch.ObjectName(), err)
	}
	return w
}

// WriteNextValue writes the value of the batch's next key. Call it once per key, in key order, starting with the
// batch's first key. A partial object stops before the batch's last key. Must not be called after Close() or Abort().
func (w *batchObjectWriter) WriteNextValue(
	// The value as the object stores it: compressed with the compression its header names.
	stored []byte,
) {
	if w.err != nil {
		return
	}
	key := w.batch.First + uint64(len(w.recordEnds))
	if err := w.write(binary.BigEndian.AppendUint64(nil, uint64(len(stored)))); err != nil {
		w.err = fmt.Errorf("write the stored length of key %d into batch %s: %w",
			key, w.batch.ObjectName(), err)
		return
	}
	if err := w.write(stored); err != nil {
		w.err = fmt.Errorf("write the stored value of key %d into batch %s: %w", key, w.batch.ObjectName(), err)
		return
	}
	w.recordEnds = append(w.recordEnds, uint64(w.bytesWritten)) //nolint:gosec // bytesWritten is never negative
}

// Close writes the end of the object and commits it, then completes the batch's result. If a write failed, it
// discards the object instead, and the result and the returned error report the failure.
func (w *batchObjectWriter) Close() (objectSize uint64, err error) {
	if w.err == nil {
		if err := w.write(serializeBatchObjectIndex(w.recordEnds)); err != nil {
			w.err = fmt.Errorf("write the index of batch %s: %w", w.batch.ObjectName(), err)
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
		err = fmt.Errorf("commit batch %s: %w", w.batch.ObjectName(), err)
		w.result.Complete(err)
		return 0, err
	}
	w.result.Complete(nil)
	return uint64(w.bytesWritten), nil //nolint:gosec // bytesWritten is never negative
}

// Abort discards the object and completes the batch's result with the provided failure.
func (w *batchObjectWriter) Abort(err error) {
	w.discard()
	w.result.Complete(fmt.Errorf("abort batch %s: %w", w.batch.ObjectName(), err))
}

// discard ends the write without leaving an object.
func (w *batchObjectWriter) discard() {
	w.cancel()
	if w.stream != nil {
		// Closing after cancelling discards the write.
		_ = w.stream.Close()
	}
}

// Writes the provided bytes to the stream.
func (w *batchObjectWriter) write(data []byte) error {
	n, err := w.stream.Write(data)
	w.bytesWritten += int64(n)
	if err != nil {
		return fmt.Errorf("write %d bytes: %w", len(data), err)
	}
	return nil
}

// Returns the provided header as the bytes that start a batch object, version first.
func serializeBatchObjectHeader(header batchObjectHeader) []byte {
	data := make([]byte, batchObjectHeaderSize)
	binary.BigEndian.PutUint32(data[0:4], batchObjectVersion)
	binary.BigEndian.PutUint32(data[4:8], header.nonce)
	binary.BigEndian.PutUint32(data[8:12], uint32(header.compression))
	return data
}

// Parses the header at the start of a batch object. Returns an error if the version or the compression is one this
// code cannot read.
func parseBatchObjectHeader(
	// The start of the object: at least batchObjectHeaderSize bytes.
	data []byte,
) (batchObjectHeader, error) {
	version := binary.BigEndian.Uint32(data[0:4])
	if version != batchObjectVersion {
		return batchObjectHeader{}, fmt.Errorf("unsupported batch object version %d", version)
	}
	header := batchObjectHeader{
		nonce:       binary.BigEndian.Uint32(data[4:8]),
		compression: lakecommon.CompressionSchema(binary.BigEndian.Uint32(data[8:12])),
	}
	if err := header.compression.Validate(); err != nil {
		return batchObjectHeader{}, fmt.Errorf("invalid compression: %w", err)
	}
	return header, nil
}
