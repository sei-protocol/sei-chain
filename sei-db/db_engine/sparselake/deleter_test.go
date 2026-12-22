package sparselake

import (
	"errors"
	"math"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/sei-protocol/sei-chain/sei-db/common/structures"
	"github.com/sei-protocol/sei-chain/sei-db/db_engine/seqlake/lakecommon"
)

// newKeySet returns a key set holding keys.
func newKeySet(keys ...uint64) *structures.SortedMap[uint64, struct{}] {
	set := structures.NewSortedMap[uint64, struct{}]()
	for _, key := range keys {
		set.Put(key, struct{}{})
	}
	return set
}

// testDeleterMetadata returns metadata with the given deletion watermarks.
func testDeleterMetadata(t *testing.T, scheduledDeletionWatermark uint64, deletionWatermark uint64) storeMetadata {
	metadata := newStoreMetadata()
	err := metadata.SetWatermarks(scheduledDeletionWatermark, deletionWatermark, scheduledDeletionWatermark)
	require.NoError(t, err)
	return *metadata
}

// newTestDeleter returns a deleter of a store holding keys, and the writer that records its deletes.
func newTestDeleter(
	keys *structures.SortedMap[uint64, struct{}],
	metadata storeMetadata,
	// Keys below the metadata's scheduled deletion watermark whose objects still exist, in ascending order.
	danglingKeys []uint64,
) (*deleter, *recordingObjectDeleter) {
	writer := &recordingObjectDeleter{}
	return newDeleter(writer, keys, metadata, danglingKeys), writer
}

// recordingObjectDeleter records every delete it is handed and leaves each unfinished.
type recordingObjectDeleter struct {
	// The deletes handed to it and not yet taken by takeDeletes(), in the order they arrived.
	submitted []*lakecommon.WriteResult
}

// Delete records a delete of key and returns its unfinished result.
func (r *recordingObjectDeleter) Delete(key uint64) *lakecommon.WriteResult {
	result := lakecommon.NewWriteResult(key)
	r.submitted = append(r.submitted, result)
	return result
}

// takeDeletes has d start every delete that may start now, and returns them.
func takeDeletes(d *deleter, writer *recordingObjectDeleter, durableWatermark uint64) []*lakecommon.WriteResult {
	d.DoBackgroundWork(durableWatermark, math.MaxInt)
	taken := writer.submitted
	writer.submitted = nil
	return taken
}

// deleteKeys returns the keys deletes delete.
func deleteKeys(deletes []*lakecommon.WriteResult) []uint64 {
	keys := make([]uint64, 0, len(deletes))
	for _, result := range deletes {
		keys = append(keys, result.Key())
	}
	return keys
}

// finishDeletes completes deletes successfully.
func finishDeletes(deletes ...*lakecommon.WriteResult) {
	for _, result := range deletes {
		result.Complete(nil)
	}
}

// keySetKeys returns the keys in set, in ascending order.
func keySetKeys(set *structures.SortedMap[uint64, struct{}]) []uint64 {
	var keys []uint64
	for key := range set.Forward() {
		keys = append(keys, key)
	}
	return keys
}

func TestDeleterPruneDeletesEachKey(t *testing.T) {
	keys := newKeySet(2, 5, 9, 20)
	d, writer := newTestDeleter(keys, testDeleterMetadata(t, 2, 0), nil)

	d.Prune(10)
	require.Equal(t, []uint64{20}, keySetKeys(keys))
	require.Equal(t, []uint64{2, 5, 9}, deleteKeys(takeDeletes(d, writer, math.MaxUint64)))
}

func TestDeleterDeleteRemovesOneKey(t *testing.T) {
	keys := newKeySet(2, 5, 9)
	d, writer := newTestDeleter(keys, testDeleterMetadata(t, 2, 0), nil)

	d.Delete(5)
	require.Equal(t, []uint64{2, 9}, keySetKeys(keys))
	require.Equal(t, []uint64{5}, deleteKeys(takeDeletes(d, writer, math.MaxUint64)))
}

func TestDeleterWaitsForPuts(t *testing.T) {
	keys := newKeySet(2, 5, 9)
	d, writer := newTestDeleter(keys, testDeleterMetadata(t, 2, 0), nil)
	d.Delete(9)
	d.Delete(5)

	require.Empty(t, takeDeletes(d, writer, 5))
	require.Equal(t, []uint64{5}, deleteKeys(takeDeletes(d, writer, 6)))
	require.Equal(t, []uint64{9}, deleteKeys(takeDeletes(d, writer, 10)))
}

func TestDeleterReportsFailedDelete(t *testing.T) {
	keys := newKeySet(2, 5)
	d, writer := newTestDeleter(keys, testDeleterMetadata(t, 2, 0), nil)
	d.Delete(2)

	deletes := takeDeletes(d, writer, math.MaxUint64)
	deletes[0].Complete(errors.New("boom"))
	require.Error(t, d.FinalizeDeletes())
}

func TestDeleterDeletesDanglingKeys(t *testing.T) {
	keys := newKeySet(12)
	d, writer := newTestDeleter(keys, testDeleterMetadata(t, 10, 0), []uint64{3, 7})

	require.Equal(t, []uint64{3, 7}, deleteKeys(takeDeletes(d, writer, 12)))
	require.Equal(t, []uint64{12}, keySetKeys(keys))
}

func TestDeleterKeepsRecoveredDeletionWatermark(t *testing.T) {
	keys := newKeySet(4, 5, 9)
	d, writer := newTestDeleter(keys, testDeleterMetadata(t, 4, 1), nil)

	d.Prune(6)
	deletes := takeDeletes(d, writer, math.MaxUint64)
	require.Equal(t, []uint64{4, 5}, deleteKeys(deletes))
	finishDeletes(deletes...)
	require.NoError(t, d.FinalizeDeletes())

	require.Equal(t, uint64(1), d.DeletionWatermark())
}
