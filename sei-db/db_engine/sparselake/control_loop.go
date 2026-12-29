package sparselake

import (
	"errors"
	"fmt"
	"math"
	"time"
)

// run handles requests and background work until the store is closed or fails, then releases the store's resources.
func (s *sparseDataLakeWriter) run() {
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
		s.startNextPut()
		err := s.metadataManager.Write(s.scheduledDeletionWatermark, s.durableWatermark(), false, false)
		if err != nil {
			s.failure = fmt.Errorf("write metadata: %w", err)
			return
		}
		s.offerDeletes()

		select {
		case <-ticker.C:
		case <-s.putWriter.Finished():
		case <-s.metadataWriter.Finished():
		case err := <-s.deleter.Failure():
			s.failure = fmt.Errorf("delete value files: %w", err)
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

// releaseResources stops the put writer, the deleter and the metadata writer, closes the streams of puts never handed
// to the put writer, and closes the bucket, recording a failure to close the bucket in closeErr.
func (s *sparseDataLakeWriter) releaseResources() {
	s.putWriter.Close()
	s.deleter.Close()
	s.metadataWriter.Close()
	for !s.queuedPuts.IsEmpty() {
		_ = s.queuedPuts.PopFront().stream.Close()
	}
	if err := s.bucket.Close(); err != nil {
		s.closeErr = errors.Join(s.closeErr, fmt.Errorf("close bucket: %w", err))
	}
}

// Handles the provided request, which must be one of the request types the requests channel carries other than a
// *closeRequest. A request that fails the store gets no reply.
func (s *sparseDataLakeWriter) handleRequest(request any) error {
	switch request := request.(type) {
	case *putRequest:
		return s.handlePut(request)
	case *deleteRequest:
		request.reply <- s.acceptDelete(request.key)
	case *pruneRequest:
		request.reply <- s.handlePrune(request.key)
	case *boundsRequest:
		request.reply <- s.currentBounds()
	case *keysRequest:
		request.reply <- s.currentKeys()
	default:
		panic(fmt.Sprintf("control loop received a request of unknown type %T", request))
	}
	return nil
}

// isEmpty reports whether the store holds no keys.
func (s *sparseDataLakeWriter) isEmpty() bool {
	_, ok := s.firstKey()
	return !ok
}

// keyCount returns the number of keys that have been accepted and not deleted.
func (s *sparseDataLakeWriter) keyCount() uint64 {
	// Pruned keys stay in keys, below the scheduled deletion watermark, until their prune is durable.
	var pruned int
	for key := range s.keys.Forward() {
		if key >= s.scheduledDeletionWatermark {
			break
		}
		pruned++
	}
	return uint64(s.keys.Len() - pruned) //nolint:gosec // G115 - pruned never exceeds Len()
}

// Returns the keys accepted and not deleted, in ascending order.
func (s *sparseDataLakeWriter) currentKeys() []uint64 {
	keys := make([]uint64, 0, s.keys.Len())
	for key := range s.keys.Forward() {
		if key >= s.scheduledDeletionWatermark {
			keys = append(keys, key)
		}
	}
	return keys
}

// Reports whether the provided key has been accepted and not deleted.
func (s *sparseDataLakeWriter) contains(key uint64) bool {
	if key < s.scheduledDeletionWatermark || key >= s.nextKey {
		return false
	}
	_, found := s.keys.Get(key)
	return found
}

// firstKey returns the lowest key in the store, and false if the store is empty.
func (s *sparseDataLakeWriter) firstKey() (uint64, bool) {
	return s.firstUnprunedKey, s.scheduledDeletionWatermark < s.nextKey
}

// durableWatermark returns the watermark strictly below which every accepted put is complete.
func (s *sparseDataLakeWriter) durableWatermark() uint64 {
	if s.inFlightPut != nil {
		return s.inFlightPut.Key()
	}
	if put, ok := s.queuedPuts.TryPeekFront(); ok {
		return put.key
	}
	return s.nextKey
}

// currentBounds answers a boundsRequest.
func (s *sparseDataLakeWriter) currentBounds() storeBounds {
	first, ok := s.firstKey()
	return storeBounds{
		watermark:         s.durableWatermark(),
		deletionWatermark: s.deletionWatermark(),
		firstKey:          first,
		firstKeyOK:        ok,
		nextKey:           s.nextKey,
		keyCount:          s.keyCount(),
	}
}

// handlePut accepts or rejects a put, and queues an accepted put, waiting while the queue is full. The first put into
// an empty store returns only once metadata recording where the store starts is durable.
func (s *sparseDataLakeWriter) handlePut(request *putRequest) error {
	if err := s.validatePut(request.key); err != nil {
		// Closed before the reply, so that the caller may reuse the stream once the call returns.
		_ = request.stream.Close()
		request.reply <- err
		return nil
	}
	if s.isEmpty() {
		s.scheduledDeletionWatermark = request.key
		s.firstUnprunedKey = request.key
		s.nextKey = request.key
		err := s.metadataManager.Write(s.scheduledDeletionWatermark, s.durableWatermark(), true, true)
		if err != nil {
			return fmt.Errorf("record the store's first key: %w", err)
		}
	}
	request.reply <- nil

	s.nextKey = request.key + 1
	s.keys.Put(request.key, struct{}{})
	s.queuedPuts.PushBack(&queuedPut{key: request.key, stream: request.stream})
	for s.queuedPuts.Len() > s.config.WorkBufferSize {
		if err := s.waitForInFlightPut(); err != nil {
			return fmt.Errorf("wait for room in the put queue: %w", err)
		}
		s.startNextPut()
	}
	return nil
}

// startNextPut hands the put writer the oldest queued put, unless a put is already in flight.
func (s *sparseDataLakeWriter) startNextPut() {
	if s.inFlightPut != nil || s.queuedPuts.IsEmpty() {
		return
	}
	put := s.queuedPuts.PopFront()
	// Puts run one at a time, so that each is durable before the next starts.
	s.inFlightPut = s.putWriter.PutStream(put.key, put.stream)
}

// waitForInFlightPut waits for the put in flight, if any, and records its outcome.
func (s *sparseDataLakeWriter) waitForInFlightPut() error {
	if s.inFlightPut == nil {
		return nil
	}
	// finalizePut() reports the put's outcome.
	_ = s.inFlightPut.Wait()
	return s.finalizePut()
}

// finalizePut records the outcome of the put in flight if it has finished.
func (s *sparseDataLakeWriter) finalizePut() error {
	if s.inFlightPut == nil {
		return nil
	}
	err, done := s.inFlightPut.Check()
	if !done {
		return nil
	}
	s.inFlightPut = nil
	if err != nil {
		return fmt.Errorf("write the value file of a put: %w", err)
	}
	return nil
}

// validatePut returns the reason a put of key is rejected, or nil if it is accepted.
func (s *sparseDataLakeWriter) validatePut(key uint64) error {
	if key == math.MaxUint64 {
		return fmt.Errorf("key %d is not supported", key)
	}
	if key < s.nextKey {
		return fmt.Errorf("key %d is not above the store's keys and deleted keys, the next must be at least %d",
			key, s.nextKey)
	}
	return nil
}

// acceptDelete validates a delete, then prunes the lowest key or schedules the deletion of any other key.
func (s *sparseDataLakeWriter) acceptDelete(key uint64) error {
	if !s.contains(key) {
		return nil
	}
	if key == s.nextKey-1 {
		return fmt.Errorf("key %d is the highest key and cannot be deleted", key)
	}
	if first, _ := s.firstKey(); key == first {
		s.pruneBelow(key + 1)
		return nil
	}
	s.keys.Remove(key)
	s.keysToDelete.Put(key, struct{}{})
	return nil
}

// Validates a prune below the provided bound and raises the scheduled deletion watermark to it.
func (s *sparseDataLakeWriter) handlePrune(bound uint64) error {
	if bound <= s.scheduledDeletionWatermark {
		return nil
	}
	if s.isEmpty() || bound > s.nextKey-1 {
		return fmt.Errorf("pruning below %d would remove the highest key", bound)
	}
	s.pruneBelow(bound)
	return nil
}

// Raises the scheduled deletion watermark to the provided bound, which must not exceed the highest key, and moves the
// first unpruned key to the lowest key at or above it.
func (s *sparseDataLakeWriter) pruneBelow(bound uint64) {
	s.scheduledDeletionWatermark = bound
	for s.firstUnprunedKey < bound {
		next, _, ok := s.keys.Next(s.firstUnprunedKey)
		if !ok {
			panic(fmt.Sprintf("no key at or above %d to be the first unpruned key", bound))
		}
		s.firstUnprunedKey = next
	}
}

// handleClose completes a Close() call by flushing the store, recording a failure in closeErr. The loop exits after
// it.
func (s *sparseDataLakeWriter) handleClose() {
	if err := s.flush(); err != nil {
		s.closeErr = fmt.Errorf("flush before closing: %w", err)
	}
}

// flush makes every accepted write crash durable and deletes the value files of every deleted key.
func (s *sparseDataLakeWriter) flush() error {
	if durableMetadata := s.metadataManager.DurableMetadata(); durableMetadata.IsNewStore() {
		return nil
	}

	for s.inFlightPut != nil || !s.queuedPuts.IsEmpty() {
		s.startNextPut()
		if err := s.waitForInFlightPut(); err != nil {
			return fmt.Errorf("finish puts: %w", err)
		}
	}
	if err := s.metadataManager.Write(s.scheduledDeletionWatermark, s.durableWatermark(), true, true); err != nil {
		return fmt.Errorf("write metadata: %w", err)
	}
	// With the metadata durable, finalizing schedules the deletion of every pruned key.
	if err := s.finalizeOperations(); err != nil {
		return fmt.Errorf("finalize metadata write: %w", err)
	}

	keys := s.deletableKeys()
	for range keys {
		s.keysToDelete.PopFront()
	}
	if err := s.deleter.Drain(keys); err != nil {
		return fmt.Errorf("finish deletes: %w", err)
	}

	if err := s.metadataManager.Write(s.scheduledDeletionWatermark, s.durableWatermark(), true, true); err != nil {
		return fmt.Errorf("write final metadata: %w", err)
	}
	return nil
}

// finalizeOperations applies the outcomes of finished metadata writes and puts, and schedules the deletion of every key
// the durable metadata prunes.
func (s *sparseDataLakeWriter) finalizeOperations() error {
	if err := s.metadataManager.FinalizeWrite(); err != nil {
		return fmt.Errorf("finalize metadata write: %w", err)
	}
	durableMetadata := s.metadataManager.DurableMetadata()
	s.scheduleDeletesBelow(durableMetadata.ScheduledDeletionWatermark())
	if err := s.finalizePut(); err != nil {
		return fmt.Errorf("finalize put: %w", err)
	}
	return nil
}

// Moves every key below the provided bound from the store's keys to the keys to delete.
func (s *sparseDataLakeWriter) scheduleDeletesBelow(bound uint64) {
	for {
		key, _, ok := s.keys.PeekFront()
		if !ok || key >= bound {
			return
		}
		s.keys.PopFront()
		s.keysToDelete.Put(key, struct{}{})
	}
}

// offerDeletes hands the deleter the keys to delete whose puts are complete, if it holds no keys.
func (s *sparseDataLakeWriter) offerDeletes() {
	if _, busy := s.deleter.LowestUndeleted(); busy {
		// Saves building a batch the deleter would refuse.
		return
	}
	keys := s.deletableKeys()
	if len(keys) == 0 || !s.deleter.Offer(keys) {
		return
	}
	for range keys {
		s.keysToDelete.PopFront()
	}
}

// deletableKeys returns the keys to delete whose puts are complete, in ascending order.
func (s *sparseDataLakeWriter) deletableKeys() []uint64 {
	durableWatermark := s.durableWatermark()
	var keys []uint64
	for key := range s.keysToDelete.Forward() {
		if key >= durableWatermark {
			break
		}
		keys = append(keys, key)
	}
	return keys
}

// deletionWatermark returns the lowest key whose value file may still exist, or nextKey if there is none.
func (s *sparseDataLakeWriter) deletionWatermark() uint64 {
	lowest := s.nextKey
	if key, _, ok := s.keys.PeekFront(); ok {
		lowest = min(lowest, key)
	}
	if key, _, ok := s.keysToDelete.PeekFront(); ok {
		lowest = min(lowest, key)
	}
	if key, ok := s.deleter.LowestUndeleted(); ok {
		lowest = min(lowest, key)
	}
	return lowest
}
