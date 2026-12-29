package sparselake

import (
	"context"
	"fmt"

	datalaketypes "github.com/sei-protocol/sei-chain/sei-db/datalake/types"
	"github.com/sei-protocol/sei-chain/sei-db/db_engine/seqlake/lakecommon"
)

// putWriter writes the value files of a store's puts on its own goroutine, one put at a time. Not goroutine safe.
type putWriter struct {
	// The store's part of the bucket.
	storeBucket *storeBucket

	// The store's configuration.
	config SparseDataLakeConfig

	// Records the size of each value file written.
	metrics *dataLakeMetrics

	// The put waiting for the writer goroutine, if any.
	puts chan putWrite

	// The context of every put. Cancelled by Close().
	ctx context.Context

	// Cancels ctx.
	cancel context.CancelFunc

	// Closed when the writer goroutine exits.
	done chan struct{}

	// Receives a value when a put finishes, unless it already holds one.
	finished chan struct{}
}

// putWrite writes the value file holding the value for one key.
type putWrite struct {
	// The key written.
	key uint64

	// The value written. Closed by the writer goroutine once the put finishes.
	stream datalaketypes.DataLakeStream

	// Completed once the put finishes.
	result *lakecommon.WriteResult
}

// newPutWriter returns a running writer. The caller must Close() it.
func newPutWriter(storeBucket *storeBucket, config SparseDataLakeConfig, metrics *dataLakeMetrics) *putWriter {
	ctx, cancel := context.WithCancel(context.Background())
	w := &putWriter{
		storeBucket: storeBucket,
		config:      config,
		metrics:     metrics,
		puts:        make(chan putWrite, 1),
		ctx:         ctx,
		cancel:      cancel,
		done:        make(chan struct{}),
		finished:    make(chan struct{}, 1),
	}
	go w.writerGoroutine()
	return w
}

// Writes the bytes read from the provided stream as the value for the provided key, then closes the stream. The
// previous put must have finished.
func (w *putWriter) PutStream(key uint64, stream datalaketypes.DataLakeStream) *lakecommon.WriteResult {
	result := lakecommon.NewWriteResult(key)
	w.puts <- putWrite{key: key, stream: stream, result: result}
	return result
}

// Finished returns a channel that receives a value after a put finishes.
func (w *putWriter) Finished() <-chan struct{} {
	return w.finished
}

// Close stops the writer. A put that has not finished fails, and its stream is closed. No put may be started during or
// after the call.
func (w *putWriter) Close() {
	w.cancel()
	close(w.puts)
	<-w.done
}

// writerGoroutine performs each put until the writer is closed.
func (w *putWriter) writerGoroutine() {
	defer close(w.done)
	for put := range w.puts {
		err := w.writeValueFile(put)
		_ = put.stream.Close()
		put.result.Complete(err)
		select {
		case w.finished <- struct{}{}:
		default:
		}
	}
}

// writeValueFile writes the value file holding the value the provided put reads from its stream.
func (w *putWriter) writeValueFile(put putWrite) error {
	file, err := newValueFilePutStream(put.stream, w.config)
	if err != nil {
		return fmt.Errorf("put key %d: %w", put.key, err)
	}
	size, err := w.storeBucket.PutStream(w.ctx, put.key, file)
	if err != nil {
		return fmt.Errorf("put key %d: %w", put.key, err)
	}
	w.metrics.RecordBytesWritten(size)
	return nil
}
