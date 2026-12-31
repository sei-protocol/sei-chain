package seqlake

import (
	"context"

	"github.com/sei-protocol/sei-chain/sei-db/db_engine/seqlake/lakecommon"
)

// metadataWriter writes a store's metadata file on its own goroutine, one write at a time. Not goroutine safe.
type metadataWriter struct {
	// The store's part of the bucket.
	storeBucket *storeBucket

	// The write waiting for the writer goroutine, if any.
	writes chan metadataWrite

	// The context of every write. Cancelled by Close().
	ctx context.Context

	// Cancels ctx.
	cancel context.CancelFunc

	// Closed when the writer goroutine exits.
	done chan struct{}

	// Receives a value when a write finishes, unless it already holds one.
	finished chan struct{}
}

// metadataWrite replaces the content of the store's metadata file.
type metadataWrite struct {
	// The new content of the metadata file.
	data []byte

	// Completed once the write finishes.
	result *lakecommon.WriteResult
}

// newMetadataWriter returns a running writer. The caller must Close() it.
func newMetadataWriter(
	// Bounds the writer's lifetime: once it ends, every metadata write fails.
	ctx context.Context,
	storeBucket *storeBucket,
) *metadataWriter {
	ctx, cancel := context.WithCancel(ctx)
	w := &metadataWriter{
		storeBucket: storeBucket,
		writes:      make(chan metadataWrite, 1),
		ctx:         ctx,
		cancel:      cancel,
		done:        make(chan struct{}),
		finished:    make(chan struct{}, 1),
	}
	go w.writerGoroutine()
	return w
}

// Replaces the content of the store's metadata file with the provided bytes. The previous write must have finished.
func (w *metadataWriter) WriteMetadata(data []byte) *lakecommon.WriteResult {
	result := lakecommon.NewWriteResult(0)
	w.writes <- metadataWrite{data: data, result: result}
	return result
}

// Finished returns a channel that receives a value after a write finishes.
func (w *metadataWriter) Finished() <-chan struct{} {
	return w.finished
}

// Close stops the writer. A write that has not finished fails. No write may be started during or after the call.
func (w *metadataWriter) Close() {
	w.cancel()
	close(w.writes)
	<-w.done
}

// writerGoroutine performs each write until the writer is closed.
func (w *metadataWriter) writerGoroutine() {
	defer close(w.done)
	for write := range w.writes {
		write.result.Complete(w.storeBucket.WriteMetadata(w.ctx, write.data))
		select {
		case w.finished <- struct{}{}:
		default:
		}
	}
}
