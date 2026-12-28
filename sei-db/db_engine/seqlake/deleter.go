package seqlake

import (
	"fmt"

	"github.com/sei-protocol/sei-chain/sei-db/common/structures"
	"github.com/sei-protocol/sei-chain/sei-db/db_engine/seqlake/lakecommon"
)

// batchDeleter deletes, in key order, the batch files of batches whose every key has been pruned. Not goroutine safe.
type batchDeleter struct {
	// Performs the deletes.
	writer *bucketWriter

	// The first key of the next batch whose delete has not started. Every batch file below it is deleted or being
	// deleted.
	nextKey uint64

	// Deletes submitted and not yet finalized, in key order, each keyed by its batch's first key.
	inFlight *structures.Deque[*lakecommon.WriteResult]
}

// newBatchDeleter returns a deleter of a store whose batch files below deletionWatermark are all deleted.
func newBatchDeleter(writer *bucketWriter, deletionWatermark uint64) *batchDeleter {
	return &batchDeleter{
		writer:   writer,
		nextKey:  deletionWatermark,
		inFlight: structures.NewDeque[*lakecommon.WriteResult](),
	}
}

// SetFirstKey records the first key put into an empty store, below which no batch file needs deleting.
func (d *batchDeleter) SetFirstKey(firstKey uint64) {
	if d.inFlight.IsEmpty() {
		d.nextKey = max(d.nextKey, firstKey)
	}
}

// DeletionWatermark returns the lowest key whose batch file may still exist.
func (d *batchDeleter) DeletionWatermark() uint64 {
	if result, ok := d.inFlight.TryPeekFront(); ok {
		return result.Key()
	}
	return d.nextKey
}

// Starts up to maxDeletes deletes of the next batch files whose every key is below the provided bound, waiting while
// the writer's queue is full.
func (d *batchDeleter) DoBackgroundWork(
	// The history the batches to delete are found in.
	history BatchHistory,
	// Only batch files whose every key is below it are deleted.
	bound uint64,
	// The maximum number of deletes to start.
	maxDeletes int,
) {
	for range maxDeletes {
		batch, ok := history.BatchOf(d.nextKey)
		if !ok {
			changes := history.Changes()
			if len(changes) == 0 || changes[0].start <= d.nextKey {
				return
			}
			// No batch file exists below the history's first change.
			d.nextKey = changes[0].start
			continue
		}
		if batch.Last >= bound {
			return
		}
		d.inFlight.PushBack(d.writer.DeleteFile(batch.FileName(), batch.First))
		d.nextKey = batch.End()
	}
}

// FinalizeDeletes advances DeletionWatermark() past each finished delete, in key order, stopping at the first still
// running. Returns an error if a delete failed.
func (d *batchDeleter) FinalizeDeletes() error {
	for !d.inFlight.IsEmpty() {
		result := d.inFlight.PeekFront()
		err, done := result.Check()
		if !done {
			return nil
		}
		if err != nil {
			return fmt.Errorf("delete the batch at key %d: %w", result.Key(), err)
		}
		d.inFlight.PopFront()
	}
	return nil
}
