package seqlake

import (
	"encoding/binary"
	"fmt"
)

// recordLengthSize is the length of the stored length that begins each record of a batch object.
const recordLengthSize = 8

// indexEntrySize is the length of one entry of a batch object's index: the end offset of one record.
const indexEntrySize = 8

// serializeBatchObjectIndex returns the index of a batch object whose records end at the provided offsets, given in key
// order. The entries are in descending key order, so the entry of each record lies at the same distance from the end
// of the object however many records it holds.
func serializeBatchObjectIndex(recordEnds []uint64) []byte {
	index := make([]byte, 0, len(recordEnds)*indexEntrySize)
	for i := len(recordEnds) - 1; i >= 0; i-- {
		index = binary.BigEndian.AppendUint64(index, recordEnds[i])
	}
	return index
}

// Returns the range of a batch object of the provided size that holds the index entries bounding the record at the
// provided position: that record's entry and, unless it is the first record, the entry of the record before it.
func recordBoundsRange(
	objectSize uint64,
	// The record's position in the object, 0 for the batch's first key.
	position uint64,
) (offset uint64, length uint64, err error) {
	if objectSize < batchObjectHeaderSize || (objectSize-batchObjectHeaderSize)/indexEntrySize <= position {
		return 0, 0, fmt.Errorf("the object is %d bytes, too few to hold an index entry for the record at "+
			"position %d", objectSize, position)
	}
	offset = objectSize - (position+1)*indexEntrySize
	length = indexEntrySize
	if position > 0 {
		length = 2 * indexEntrySize
	}
	return offset, length, nil
}

// Returns the extent of the record at the provided position of a batch object of the provided size, given the index
// entries in the range recordBoundsRange() returns.
func parseRecordBounds(
	// The bytes of the range recordBoundsRange() returns.
	entries []byte,
	objectSize uint64,
	// The record's position in the object, 0 for the batch's first key.
	position uint64,
) (start uint64, end uint64, err error) {
	end = binary.BigEndian.Uint64(entries[0:indexEntrySize])
	start = batchObjectHeaderSize
	if position > 0 {
		start = binary.BigEndian.Uint64(entries[indexEntrySize : 2*indexEntrySize])
	}
	// The records end before the entries of the records at positions 0 through position.
	recordsBound := objectSize - (position+1)*indexEntrySize
	if start < batchObjectHeaderSize || end < start || end-start < recordLengthSize || end > recordsBound {
		return 0, 0, fmt.Errorf("the index gives the record at position %d the bounds [%d, %d), which do not "+
			"fit the first %d bytes of the object", position, start, end, recordsBound)
	}
	return start, end, nil
}

// Returns the stored bytes of a record read whole, after checking its stored length against the record's extent and
// the provided limit.
func parseRecord(
	record []byte,
	// The most bytes a stored value may take, or 0 for no limit.
	maxStoredSize uint64,
) ([]byte, error) {
	if len(record) < recordLengthSize {
		return nil, fmt.Errorf("the record is %d bytes, too few to hold its stored length", len(record))
	}
	length := binary.BigEndian.Uint64(record[:recordLengthSize])
	extent := uint64(len(record)) - recordLengthSize
	if length != extent {
		return nil, fmt.Errorf("the record's stored length is %d, but the index gives it %d bytes",
			length, extent)
	}
	if err := checkStoredLength(length, maxStoredSize); err != nil {
		return nil, fmt.Errorf("check the record's stored length: %w", err)
	}
	return record[recordLengthSize:], nil
}

// Returns an error if a stored value of the provided length is larger than maxStoredSize. A maxStoredSize of 0 allows
// any length.
func checkStoredLength(length uint64, maxStoredSize uint64) error {
	if maxStoredSize != 0 && length > maxStoredSize {
		return fmt.Errorf("the stored value is %d bytes, larger than the limit of %d", length, maxStoredSize)
	}
	return nil
}
