package seqlake

import (
	"context"
	"errors"
	"fmt"
	"sync"

	"github.com/klauspost/compress/zstd"

	"github.com/sei-protocol/sei-chain/sei-db/db_engine/seqlake/lakecommon"
)

// batchPipeline writes each batch's values into one batch file as they arrive, compressing them on one goroutine while
// another streams the compressed values into the batch file. A batch file exists only once every value of its batch has
// been written to it, or once CommitPartial() commits the values written so far; a batch interrupted by Close() or a
// failure leaves no batch file. Batches commit in the order they start. Not goroutine safe, but the results it returns
// are.
type batchPipeline struct {
	// The store's part of the bucket.
	storeBucket *storeBucket

	// The compression of the values the pipeline writes.
	compression lakecommon.CompressionSchema

	// Compresses the values. Used only by the compression goroutine.
	compressor *zstd.Encoder

	// Values waiting for the compression goroutine, in key order.
	values chan pipelineValue

	// Compressed values waiting for the write goroutine, in key order. Closed when the compression goroutine
	// exits.
	compressed chan pipelineValue

	// The context of every batch write. Cancelled by Close(), which aborts the batch being written.
	ctx context.Context

	// Cancels ctx.
	cancel context.CancelFunc

	// Tracks the compression and write goroutines.
	goroutineCount sync.WaitGroup

	// Receives a value when a batch commits or fails, unless it already holds one.
	finished chan struct{}

	// Records the pipeline's measurements.
	metrics *dataLakeMetrics
}

// pipelineValue is one value of a batch, or a request to commit the batch being written, handed through the pipeline's
// goroutines.
type pipelineValue struct {
	// The batch the value belongs to.
	batch BatchDescriptor

	// The value's key.
	key uint64

	// The nonce of the batch file. Set only on the batch's first value.
	nonce uint32

	// The value. Cleared once the compression goroutine sets stored.
	value []byte

	// The value as stored with the pipeline's compression. Set by the compression goroutine.
	stored []byte

	// Receives the outcome of the batch. Set only on the first value the write of a batch receives.
	result *lakecommon.WriteResult

	// Set for a request to commit the batch being written, which carries no value. Receives the outcome.
	partialCommit chan partialCommitOutcome
}

// partialCommitOutcome is the outcome of committing a batch with only the values written so far.
type partialCommitOutcome struct {
	// The size of the committed batch file.
	length uint64

	// The commit's failure, if any.
	err error
}

// newBatchPipeline returns a pipeline with room for config.WorkBufferSize values waiting for each of its goroutines.
func newBatchPipeline(
	storeBucket *storeBucket,
	config DataLakeConfig,
	// Records the pipeline's measurements.
	metrics *dataLakeMetrics,
) (*batchPipeline, error) {
	compressor, err := zstd.NewWriter(nil, config.Zstd.EncoderOptions()...)
	if err != nil {
		return nil, fmt.Errorf("create the zstd encoder: %w", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	p := &batchPipeline{
		storeBucket: storeBucket,
		compression: config.Compression,
		compressor:  compressor,
		values:      make(chan pipelineValue, config.WorkBufferSize),
		compressed:  make(chan pipelineValue, config.WorkBufferSize),
		ctx:         ctx,
		cancel:      cancel,
		finished:    make(chan struct{}, 1),
		metrics:     metrics,
	}
	p.goroutineCount.Add(2)
	go func() {
		defer p.goroutineCount.Done()
		p.compressionGoroutine()
	}()
	go func() {
		defer p.goroutineCount.Done()
		p.writeGoroutine()
	}()
	return p, nil
}

// StartBatch hands the pipeline the first value of batch, waiting while the pipeline's queue is full. The returned
// result completes once the batch file exists, or fails.
func (p *batchPipeline) StartBatch(
	batch BatchDescriptor,
	// The nonce of the batch file.
	nonce uint32,
	value []byte,
) *lakecommon.WriteResult {
	result := lakecommon.NewWriteResult(batch.End())
	p.values <- pipelineValue{batch: batch, key: batch.First, nonce: nonce, value: value, result: result}
	return result
}

// CommitPartial commits the batch file of the batch being written, holding the values handed to the pipeline so far,
// and returns its size. The batch's result completes too.
func (p *batchPipeline) CommitPartial() (uint64, error) {
	reply := make(chan partialCommitOutcome, 1)
	p.values <- pipelineValue{partialCommit: reply}
	outcome := <-reply
	if outcome.err != nil {
		return 0, fmt.Errorf("commit the batch being written: %w", outcome.err)
	}
	return outcome.length, nil
}

// Hands the pipeline a value after the first of the provided batch, waiting while the pipeline's queue is full. Values
// must arrive in key order.
func (p *batchPipeline) Add(batch BatchDescriptor, key uint64, value []byte) {
	p.values <- pipelineValue{batch: batch, key: key, value: value}
}

// Finished returns a channel that receives a value after batches commit or fail. Several batches finishing may
// produce a single value.
func (p *batchPipeline) Finished() <-chan struct{} {
	return p.finished
}

// Close stops the pipeline, aborting the batch it is writing and failing every batch not yet committed. No value may
// be handed to it during or after the call.
func (p *batchPipeline) Close() {
	p.cancel()
	close(p.values)
	p.goroutineCount.Wait()
}

// compressionGoroutine compresses each value handed to the pipeline and passes it, and every commit request, on to the
// write goroutine in order, until the pipeline is closed.
func (p *batchPipeline) compressionGoroutine() {
	defer close(p.compressed)
	for value := range p.values {
		if value.partialCommit == nil {
			value.stored = value.value
			if p.compression == lakecommon.CompressionZstd {
				value.stored = p.compressor.EncodeAll(value.value, make([]byte, 0, len(value.value)/2))
			}
			value.value = nil
		}
		p.compressed <- value
	}
}

// writeGoroutine writes values until the pipeline is closed.
func (p *batchPipeline) writeGoroutine() {
	// The writer of the batch being written, or nil between batches.
	var writer *batchFileWriter
	for value := range p.compressed {
		if value.partialCommit != nil {
			value.partialCommit <- p.commitPartial(writer)
			writer = nil
			continue
		}
		if value.result != nil {
			if writer != nil {
				// The previous batch is incomplete, which happens only when the pipeline is closing.
				writer.Abort(errors.New("a new batch started before this one was complete"))
			}
			header := batchHeader{nonce: value.nonce, compression: p.compression}
			writer = openBatchFileWriter(p.ctx, p.storeBucket, value.batch, header, value.result)
		}
		if writer == nil {
			// The batch's first value was never received, which happens only when the pipeline is closing.
			continue
		}
		writer.WriteNextValue(value.stored)
		if value.key == value.batch.Last {
			// The batch's result reports a failure.
			_, _ = p.commit(writer)
			writer = nil
		}
	}
	if writer != nil {
		writer.Abort(fmt.Errorf("abandoned: %w", p.ctx.Err()))
		p.signalFinished()
	}
}

// commit commits the batch file writer is writing, and returns the batch file's size, or the failure the batch's result
// completes with.
func (p *batchPipeline) commit(writer *batchFileWriter) (uint64, error) {
	defer p.signalFinished()
	size, err := writer.Close()
	if err != nil {
		return 0, fmt.Errorf("close the batch file: %w", err)
	}
	p.metrics.RecordBytesWritten(int64(size)) //nolint:gosec // a batch file never nears 2^63 bytes
	return size, nil
}

// commitPartial commits the batch file writer is writing, with the values written so far.
func (p *batchPipeline) commitPartial(writer *batchFileWriter) partialCommitOutcome {
	if writer == nil {
		return partialCommitOutcome{err: errors.New("no batch is being written")}
	}
	length, err := p.commit(writer)
	return partialCommitOutcome{length: length, err: err}
}

// signalFinished wakes the control loop to finalize finished batches.
func (p *batchPipeline) signalFinished() {
	select {
	case p.finished <- struct{}{}:
	default:
	}
}
