package seqlake

import (
	"context"
	"errors"
	"fmt"
	"sync"

	"github.com/klauspost/compress/zstd"

	"github.com/sei-protocol/sei-chain/sei-db/db_engine/seqlake/lakecommon"
)

// batchPipeline compresses the values handed to it and writes each batch into its batch file in the background. Not
// goroutine safe.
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

// pipelineValue is one value of a batch, or a request to commit the batch being written, on its way through the
// pipeline.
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

	// The result StartBatch() returned for the batch. Set only on the batch's first value.
	result *lakecommon.WriteResult

	// Set, with no value, to request a commit of the batch being written. Receives the commit's outcome.
	partialCommit chan partialCommitOutcome
}

// partialCommitOutcome is the outcome of committing a batch with only the values written so far.
type partialCommitOutcome struct {
	// The size of the committed batch file.
	size uint64

	// The commit's failure, if any.
	err error
}

// newBatchPipeline returns a running pipeline. The caller must Close() it.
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

// StartBatch hands the pipeline the first value of batch, blocking while the pipeline is full. Call it after the
// previous batch's last value, or after CommitPartial(). The returned result completes once the batch file is
// committed, or with the failure that prevented it. Results complete in the order their batches start.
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

// CommitPartial commits the batch being written with the values handed to the pipeline so far, completing the result
// StartBatch() returned for it, and returns the batch file's size. Returns an error if no batch is being written.
func (p *batchPipeline) CommitPartial() (uint64, error) {
	reply := make(chan partialCommitOutcome, 1)
	p.values <- pipelineValue{partialCommit: reply}
	outcome := <-reply
	if outcome.err != nil {
		return 0, fmt.Errorf("commit the batch being written: %w", outcome.err)
	}
	return outcome.size, nil
}

// Hands the pipeline the value of the provided key, which must be the key after the last one handed to it, within
// the same batch. Blocks while the pipeline is full.
func (p *batchPipeline) Add(batch BatchDescriptor, key uint64, value []byte) {
	p.values <- pipelineValue{batch: batch, key: key, value: value}
}

// Finished returns a channel that receives a value after results StartBatch() returned complete. Several completing
// may produce a single value.
func (p *batchPipeline) Finished() <-chan struct{} {
	return p.finished
}

// Close stops the pipeline, discarding the batch being written and failing the result of every batch not yet
// committed. Nothing may be handed to the pipeline during or after the call.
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

// writeGoroutine writes each compressed value into its batch file, opening a batchFileWriter at each batch's first
// value and committing it at the batch's last, until the pipeline is closed.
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

// commit closes writer, committing its batch file, and returns the file's size. It signals Finished() either way.
func (p *batchPipeline) commit(writer *batchFileWriter) (uint64, error) {
	defer p.signalFinished()
	size, err := writer.Close()
	if err != nil {
		return 0, fmt.Errorf("close the batch file: %w", err)
	}
	p.metrics.RecordBytesWritten(int64(size)) //nolint:gosec // a batch file never nears 2^63 bytes
	return size, nil
}

// commitPartial commits the batch file writer is writing, with the values written so far. Fails if writer is nil.
func (p *batchPipeline) commitPartial(writer *batchFileWriter) partialCommitOutcome {
	if writer == nil {
		return partialCommitOutcome{err: errors.New("no batch is being written")}
	}
	size, err := p.commit(writer)
	return partialCommitOutcome{size: size, err: err}
}

// signalFinished sends a value on Finished(), unless one is already waiting.
func (p *batchPipeline) signalFinished() {
	select {
	case p.finished <- struct{}{}:
	default:
	}
}
