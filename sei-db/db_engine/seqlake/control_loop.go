package seqlake

import (
	"errors"
	"fmt"
	"math"
	"time"
)

// run handles requests and background work until the store is closed or fails, then releases the store's resources.
func (s *dataLakeWriter) run() {
	defer close(s.done)
	// Deferred after close(s.done), so it runs first and closeErr is set before done is closed.
	defer s.releaseResources()
	ticker := time.NewTicker(s.config.MetadataWriteInterval)
	defer ticker.Stop()

	for {
		if err := s.finalizeOperations(); err != nil {
			s.failure = fmt.Errorf("finalize operations: %w", err)
			return
		}
		if err := s.metadataManager.Write(s.currentMetadata(), false, false); err != nil {
			s.failure = fmt.Errorf("write metadata: %w", err)
			return
		}
		s.deleter.Permit(s.deletePermission())

		select {
		case <-s.ctx.Done():
			s.failure = fmt.Errorf("the store's context ended: %w", s.ctx.Err())
			return
		case <-ticker.C:
		case <-s.metadataWriter.Finished():
		case <-s.pipeline.Finished():
		case err := <-s.deleter.Failure():
			s.failure = fmt.Errorf("delete batch files: %w", err)
			return
		case err := <-s.comparisonFailure():
			s.failure = fmt.Errorf("compare a value put again: %w", err)
			return
		case request := <-s.requests:
			if _, ok := request.(*closeRequest); ok {
				s.handleClose()
				return
			}
			if err := s.handleRequest(request); err != nil {
				s.failure = fmt.Errorf("handle request: %w", err)
				return
			}
		}
	}
}

// releaseResources stops the comparator, the pipeline, the deleter and the metadata writer, and closes the bucket,
// recording a failure to close the bucket in closeErr.
func (s *dataLakeWriter) releaseResources() {
	if s.comparator != nil {
		s.comparator.Close()
	}
	s.pipeline.Close()
	s.deleter.Close()
	s.metadataWriter.Close()
	if err := s.bucket.Close(); err != nil {
		s.closeErr = errors.Join(s.closeErr, fmt.Errorf("close bucket: %w", err))
	}
}

// Handles the provided request, which must be one of the request types the requests channel carries other than a
// *closeRequest. A request that fails the store gets no reply.
func (s *dataLakeWriter) handleRequest(request any) error {
	switch request := request.(type) {
	case *putRequest:
		s.handlePut(request)
	case *pruneRequest:
		request.reply <- s.handlePrune(request.key)
	case *boundsRequest:
		request.reply <- s.currentBounds()
	default:
		panic(fmt.Sprintf("control loop received a request of unknown type %T", request))
	}
	return nil
}

// isEmpty reports whether the store holds no keys.
func (s *dataLakeWriter) isEmpty() bool {
	return s.scheduledDeletionWatermark >= s.nextKey
}

// durableWatermark returns the durable watermark recorded in the durable metadata: every key below it is crash durable
// and visible to readers.
func (s *dataLakeWriter) durableWatermark() uint64 {
	return s.metadataManager.DurableMetadata().DurableWatermark()
}

// deletionBound returns the key below which a batch file may be deleted: its keys are pruned in durable metadata, it is
// committed, and no value put again is waiting to be compared with it.
func (s *dataLakeWriter) deletionBound() uint64 {
	durable := s.metadataManager.DurableMetadata()
	bound := min(durable.ScheduledDeletionWatermark(), durable.DurableWatermark())
	if s.comparator != nil {
		if uncompared, ok := s.comparator.LowestUncompared(); ok {
			bound = min(bound, uncompared)
		}
	}
	return bound
}

// deletePermission returns the permission to delete every batch file below deletionBound().
func (s *dataLakeWriter) deletePermission() deletePermission {
	return deletePermission{
		bound:      s.deletionBound(),
		history:    s.history,
		restartKey: s.restartKey,
	}
}

// currentMetadata returns the store's metadata as of now, without its sequence number.
func (s *dataLakeWriter) currentMetadata() storeMetadata {
	deletionWatermark := s.deleter.DeletionWatermark()
	return newStoreMetadata(
		s.scheduledDeletionWatermark,
		deletionWatermark,
		s.committedWatermark,
		s.partialBatchFileSize,
		s.history.TrimmedTo(deletionWatermark, s.committedWatermark),
	)
}

// currentBounds answers a boundsRequest.
func (s *dataLakeWriter) currentBounds() storeBounds {
	bounds := storeBounds{
		watermark:         s.durableWatermark(),
		deletionWatermark: s.deleter.DeletionWatermark(),
		firstKey:          s.scheduledDeletionWatermark,
		firstKeyOK:        !s.isEmpty(),
		nextKey:           s.nextKey,
	}
	if bounds.firstKeyOK {
		bounds.keyCount = s.nextKey - s.scheduledDeletionWatermark
	}
	return bounds
}

// handlePut accepts or rejects a put. It hands an accepted put above the store's keys to the pipeline, and a put
// below the durable watermark to the comparator, waiting while either's queue is full.
func (s *dataLakeWriter) handlePut(request *putRequest) {
	if request.key == math.MaxUint64 {
		request.reply <- fmt.Errorf("key %d is not supported", request.key)
		return
	}
	if s.isEmpty() {
		if request.key < s.nextKey {
			request.reply <- fmt.Errorf("key %d is below a key the store once held, the next must be at "+
				"least %d", request.key, s.nextKey)
			return
		}
		s.startStoreAt(request.key)
	}
	switch {
	case request.key == s.nextKey:
		request.reply <- nil
		s.pruneLimit = max(request.key, 1) - 1
		s.appendValue(request.key, request.value)
	case request.key < s.durableWatermark():
		request.reply <- nil
		s.pruneLimit = max(request.key, 1) - 1
		s.compareValue(request.key, request.value)
	case request.key < s.nextKey:
		request.reply <- fmt.Errorf(
			"key %d was put and is not yet durable, the next key must be %d", request.key, s.nextKey)
	default:
		request.reply <- fmt.Errorf("key %d would leave a gap, the next key must be %d", request.key, s.nextKey)
	}
}

// Makes the provided key the first key of the empty store, starting a batch size change there.
func (s *dataLakeWriter) startStoreAt(key uint64) {
	s.scheduledDeletionWatermark = key
	s.nextKey = key
	s.committedWatermark = key
	s.history = s.history.WithBatchSizeFrom(key, s.config.BatchSize)
	s.restartKey = key
}

// Hands the pipeline the value for the provided key, one above the store's highest key, starting a batch at the batch's
// first key.
func (s *dataLakeWriter) appendValue(key uint64, value []byte) {
	// The history covers every key from the store's first key up, so the lookup finds a batch.
	batch, _ := s.history.BatchOf(key)
	if key == batch.First {
		s.pendingBatches.PushBack(s.pipeline.StartBatch(batch))
	}
	s.pipeline.Add(batch, key, value)
	s.nextKey = key + 1
}

// Hands the comparator the value put again for the provided key, below the durable watermark. A pruned key, whose
// value is no longer stored, is not compared.
func (s *dataLakeWriter) compareValue(key uint64, value []byte) {
	if key < s.scheduledDeletionWatermark {
		return
	}
	if s.comparator == nil {
		durable := s.metadataManager.DurableMetadata()
		iterator := newStoreIterator(s.ctx, s.storeBucket, s.decoder, s.config, s.history,
			durable.DurableWatermark(), durable.SequenceNumber(), key)
		s.comparator = newCatchUpComparator(s.ctx, iterator, key, s.config.WorkBufferSize)
	}
	s.comparator.Compare(key, value)
}

// comparisonFailure returns the channel the comparator reports its failure on, or nil, which never receives, if no
// value has been put again.
func (s *dataLakeWriter) comparisonFailure() <-chan error {
	if s.comparator == nil {
		return nil
	}
	return s.comparator.Failure()
}

// Validates a prune below the provided bound, lowers the bound to pruneLimit, and raises the scheduled deletion
// watermark to the first key of the batch holding it, or of the last committed batch if that is lower. A prune that
// leaves nothing to remove does nothing.
func (s *dataLakeWriter) handlePrune(bound uint64) error {
	if bound <= s.scheduledDeletionWatermark {
		return nil
	}
	if s.isEmpty() || bound > s.nextKey-1 {
		return fmt.Errorf("pruning below %d would remove the highest key", bound)
	}
	// A prune never reaches the keys this session has yet to write: those are the keys a value put again may still
	// be compared with. Before the first put, that is every key.
	bound = min(bound, s.pruneLimit)
	if bound <= s.scheduledDeletionWatermark {
		return nil
	}
	if s.committedWatermark <= s.scheduledDeletionWatermark {
		// No batch file holds a key of the store yet.
		return nil
	}
	// The history covers every key from the store's first key up, so both lookups find a batch.
	requested, _ := s.history.BatchOf(bound)
	lastCommitted, _ := s.history.BatchOf(s.committedWatermark - 1)
	// Keeping the last committed batch keeps the durable metadata from recording an empty store whose durable
	// watermark lies inside a partial batch: reopening it would restart the partial batch, and the next put would
	// start the store over again inside that batch.
	target := min(requested.First, lastCommitted.First)
	if target <= s.scheduledDeletionWatermark {
		return nil
	}
	s.scheduledDeletionWatermark = target
	return nil
}

// handleClose completes a Close() call by flushing the store, recording a failure in closeErr. The loop exits after
// it.
func (s *dataLakeWriter) handleClose() {
	if err := s.flush(); err != nil {
		s.closeErr = fmt.Errorf("flush before closing: %w", err)
	}
}

// flush makes every accepted put crash durable and performs every delete the prunes allow.
func (s *dataLakeWriter) flush() error {
	if err := s.waitForCompletedBatches(); err != nil {
		return fmt.Errorf("finish batches: %w", err)
	}
	if err := s.commitOpenBatch(); err != nil {
		return fmt.Errorf("commit the batch not yet complete: %w", err)
	}
	if s.comparator != nil {
		<-s.comparator.Barrier()
		select {
		case err := <-s.comparator.Failure():
			return fmt.Errorf("compare a value put again: %w", err)
		default:
		}
	}
	if err := s.finalizeOperations(); err != nil {
		return fmt.Errorf("finalize batches: %w", err)
	}

	if err := s.metadataManager.Write(s.currentMetadata(), true, true); err != nil {
		return fmt.Errorf("write metadata: %w", err)
	}
	if err := s.deleter.Drain(s.deletePermission()); err != nil {
		return fmt.Errorf("finish deletes: %w", err)
	}
	if err := s.metadataManager.Write(s.currentMetadata(), true, true); err != nil {
		return fmt.Errorf("write final metadata: %w", err)
	}
	return nil
}

// waitForCompletedBatches waits for the write of every batch whose every key has been put, and records each as
// committed.
func (s *dataLakeWriter) waitForCompletedBatches() error {
	for !s.pendingBatches.IsEmpty() {
		result := s.pendingBatches.PeekFront()
		if result.Key() > s.nextKey {
			// The batch still waits for keys.
			return nil
		}
		if err := result.Wait(); err != nil {
			return fmt.Errorf("write the batch ending at key %d: %w", result.Key(), err)
		}
		s.pendingBatches.PopFront()
		s.committedWatermark = result.Key()
		s.partialBatchFileSize = 0
	}
	return nil
}

// commitOpenBatch commits the batch not yet complete, if any, as a partial batch file holding the keys put so far, and
// records it as committed up to the store's highest key.
func (s *dataLakeWriter) commitOpenBatch() error {
	if s.pendingBatches.IsEmpty() {
		return nil
	}
	// waitForCompletedBatches() leaves only the batch still waiting for keys. Its result is dropped, since the
	// partial commit completes it as though the batch were whole.
	s.pendingBatches.PopFront()
	size, err := s.pipeline.CommitPartial()
	if err != nil {
		return fmt.Errorf("commit the keys below %d: %w", s.nextKey, err)
	}
	s.committedWatermark = s.nextKey
	s.partialBatchFileSize = size
	return nil
}

// finalizeOperations applies the outcomes of finished metadata writes and batch writes. Batch writes are finalized in
// order, stopping at the first still in flight.
func (s *dataLakeWriter) finalizeOperations() error {
	if err := s.metadataManager.FinalizeWrite(); err != nil {
		return fmt.Errorf("finalize metadata write: %w", err)
	}
	for !s.pendingBatches.IsEmpty() {
		result := s.pendingBatches.PeekFront()
		err, done := result.Check()
		if !done {
			break
		}
		if err != nil {
			return fmt.Errorf("write the batch ending at key %d: %w", result.Key(), err)
		}
		s.pendingBatches.PopFront()
		s.committedWatermark = result.Key()
		s.partialBatchFileSize = 0
	}
	return nil
}
