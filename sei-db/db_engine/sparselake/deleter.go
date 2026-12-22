package sparselake

import (
	"fmt"
	"math"

	"github.com/sei-protocol/sei-chain/sei-db/common/structures"
	"github.com/sei-protocol/sei-chain/sei-db/db_engine/seqlake/lakecommon"
)

// objectDeleter deletes the objects of a store's keys.
type objectDeleter interface {
	// Delete deletes the object of key. Deleting an absent object succeeds.
	Delete(key uint64) *lakecommon.WriteResult
}

// deleter deletes the objects of keys the control loop has deleted, and tracks those deletes until they finish. A
// prune is one deletion per key below its bound. Not thread safe.
type deleter struct {
	// Performs the deletes.
	writer objectDeleter

	// The keys in the store, shared with the control loop. Prune() and Delete() remove the keys they schedule.
	keys *structures.SortedMap[uint64, struct{}]

	// The deletion watermark of the metadata the store was recovered from.
	deletionWatermark uint64

	// Keys scheduled for deletion whose deletes have not started.
	pending *structures.SortedMap[uint64, struct{}]

	// Deletes submitted and not yet finalized, in the order they were submitted.
	inFlight *structures.Deque[*lakecommon.WriteResult]
}

// newDeleter returns the deleter of a store.
func newDeleter(
	writer objectDeleter,
	// The keys in the store, shared with the control loop.
	keys *structures.SortedMap[uint64, struct{}],
	// The metadata the store was recovered from.
	metadata storeMetadata,
	// Keys below the metadata's scheduled deletion watermark whose objects still exist, in ascending order.
	danglingKeys []uint64,
) *deleter {
	d := &deleter{
		writer:            writer,
		keys:              keys,
		deletionWatermark: metadata.DeletionWatermark(),
		pending:           structures.NewSortedMap[uint64, struct{}](),
		inFlight:          structures.NewDeque[*lakecommon.WriteResult](),
	}
	for _, key := range danglingKeys {
		d.pending.Put(key, struct{}{})
	}
	return d
}

// Schedules the deletion of every key below the provided bound, removing them from the store's keys.
func (d *deleter) Prune(
	// The lowest key to keep.
	bound uint64,
) {
	for d.keys.Len() > 0 {
		key, _, _ := d.keys.PeekFront()
		if key >= bound {
			break
		}
		d.keys.PopFront()
		d.pending.Put(key, struct{}{})
	}
}

// Delete schedules the deletion of key, which must be in the store, removing it from the store's keys.
func (d *deleter) Delete(key uint64) {
	d.keys.Remove(key)
	d.pending.Put(key, struct{}{})
}

// DeletionWatermark returns the deletion watermark to record in the store's metadata: the one the store was recovered
// from, since recovery lists the objects that still exist rather than reading it.
func (d *deleter) DeletionWatermark() uint64 {
	return d.deletionWatermark
}

// LowestRemainingKey returns the lowest key that is in the store, scheduled for deletion, or being deleted, and false
// if there is none.
func (d *deleter) LowestRemainingKey() (uint64, bool) {
	lowest := uint64(math.MaxUint64)
	found := false
	if key, _, ok := d.keys.PeekFront(); ok {
		lowest = key
		found = true
	}
	if key, _, ok := d.pending.PeekFront(); ok {
		lowest = min(lowest, key)
		found = true
	}
	// A delete of a key below those already in flight may start later, so in-flight keys are not in key order.
	for _, result := range d.inFlight.Forward() {
		lowest = min(lowest, result.Key())
		found = true
	}
	return lowest, found
}

// DoBackgroundWork starts up to maxDeletes of the deletes of the lowest pending keys whose puts are complete, waiting
// while the writer's queue is full.
func (d *deleter) DoBackgroundWork(
	// The lowest key whose put may not be complete.
	durableWatermark uint64,
	// The maximum number of deletes to start.
	maxDeletes int,
) {
	for range maxDeletes {
		key, _, ok := d.pending.PeekFront()
		if !ok || key >= durableWatermark {
			return
		}
		d.pending.PopFront()
		d.inFlight.PushBack(d.writer.Delete(key))
	}
}

// FinalizeDeletes records every submitted delete that has finished, in the order they were submitted, stopping at the
// first one still running.
func (d *deleter) FinalizeDeletes() error {
	for !d.inFlight.IsEmpty() {
		result := d.inFlight.PeekFront()
		err, done := result.Check()
		if !done {
			return nil
		}
		if err != nil {
			return fmt.Errorf("delete key %d: %w", result.Key(), err)
		}
		d.inFlight.PopFront()
	}
	return nil
}
