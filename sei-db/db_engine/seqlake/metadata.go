package seqlake

import (
	"context"
	"encoding/binary"
	"fmt"
	"slices"
)

// storeMetadataVersion is the serialization version of storeMetadata.
const storeMetadataVersion uint32 = 2

// sequentialStoreKind identifies, in its metadata file, a store written by this package rather than by a sparse
// data lake store, which shares the metadata file's name and leading version field.
const sequentialStoreKind uint32 = 1

// storeMetadataFixedSize is the length of a serialized storeMetadata without its batch size changes: the version,
// the store kind, the sequence number, three watermarks, the partial batch length and the change count.
const storeMetadataFixedSize = 4 + 4 + 8 + 3*8 + 8 + 4

// batchSizeChangeSize is the length of a serialized batch size change: its start and its batch size.
const batchSizeChangeSize = 8 + 8

// storeMetadata is the content of a store's metadata file.
type storeMetadata struct {
	// The number of metadata writes made before this one was written, plus one. 0 for a store with no metadata
	// file.
	sequenceNumber uint64

	// Every key strictly less than this watermark has been scheduled for deletion.
	scheduledDeletionWatermark uint64

	// The lowest key whose batch file may still exist.
	deletionWatermark uint64

	// Every key strictly less than this watermark is crash durable. It is the first key of a batch unless the batch
	// holding the key below it is partial.
	durableWatermark uint64

	// The size of the batch file of the batch holding the key below the durable watermark when that batch is
	// partial: its batch file holds the batch's keys up to that key only. 0 when the durable watermark is the first
	// key of a batch.
	partialBatchLength uint64

	// The store's batch size history, covering every key from the deletion watermark up to the durable watermark.
	history BatchHistory
}

// newStoreMetadata returns metadata recording the given watermarks and history, with no sequence number.
func newStoreMetadata(
	// Every key strictly less than it has been scheduled for deletion.
	scheduledDeletionWatermark uint64,
	// The lowest key whose batch file may still exist.
	deletionWatermark uint64,
	// Every key strictly less than it is crash durable.
	durableWatermark uint64,
	// The size of the batch file of the partial batch holding the key below the durable watermark, or 0 if that
	// batch is not partial.
	partialBatchLength uint64,
	// The batch size history covering every key from the deletion watermark up to the durable watermark.
	history BatchHistory,
) storeMetadata {
	return storeMetadata{
		scheduledDeletionWatermark: scheduledDeletionWatermark,
		deletionWatermark:          deletionWatermark,
		durableWatermark:           durableWatermark,
		partialBatchLength:         partialBatchLength,
		history:                    history,
	}
}

// loadStoreMetadata reads a store's metadata file.
func loadStoreMetadata(
	ctx context.Context,
	reader *bucketReader,
) (
	metadata storeMetadata,
	// False if the store has no metadata file.
	found bool,
	err error,
) {
	data, found, err := reader.ReadMetadata(ctx)
	if err != nil {
		return storeMetadata{}, false, fmt.Errorf("read metadata file: %w", err)
	}
	if !found {
		return storeMetadata{}, false, nil
	}
	metadata, err = deserializeStoreMetadata(data)
	if err != nil {
		return storeMetadata{}, false, fmt.Errorf("deserialize metadata: %w", err)
	}
	return metadata, true, nil
}

// SequenceNumber returns the number of metadata writes made before this metadata was written, plus one, or 0 for a
// store with no metadata file.
func (m storeMetadata) SequenceNumber() uint64 {
	return m.sequenceNumber
}

// WithSequenceNumber returns the metadata with its sequence number set to sequenceNumber.
func (m storeMetadata) WithSequenceNumber(sequenceNumber uint64) storeMetadata {
	m.sequenceNumber = sequenceNumber
	return m
}

// ScheduledDeletionWatermark returns the watermark strictly below which every key has been scheduled for deletion.
func (m storeMetadata) ScheduledDeletionWatermark() uint64 {
	return m.scheduledDeletionWatermark
}

// DeletionWatermark returns the lowest key whose batch file may still exist.
func (m storeMetadata) DeletionWatermark() uint64 {
	return m.deletionWatermark
}

// DurableWatermark returns the watermark strictly below which every key is crash durable.
func (m storeMetadata) DurableWatermark() uint64 {
	return m.durableWatermark
}

// PartialBatchLength returns the size of the batch file of the partial batch holding the key below the durable
// watermark, or 0 if that batch is not partial.
func (m storeMetadata) PartialBatchLength() uint64 {
	return m.partialBatchLength
}

// History returns the store's batch size history.
func (m storeMetadata) History() BatchHistory {
	return m.history
}

// IsNewStore reports whether this is the metadata of a store that has no metadata file.
func (m storeMetadata) IsNewStore() bool {
	return m.sequenceNumber == 0
}

// IsEmpty reports whether the metadata records no readable key.
func (m storeMetadata) IsEmpty() bool {
	return m.scheduledDeletionWatermark >= m.durableWatermark
}

// SameContent reports whether m and other record the same watermarks and history, whatever their sequence numbers.
func (m storeMetadata) SameContent(other storeMetadata) bool {
	return m.scheduledDeletionWatermark == other.scheduledDeletionWatermark &&
		m.deletionWatermark == other.deletionWatermark &&
		m.durableWatermark == other.durableWatermark &&
		m.partialBatchLength == other.partialBatchLength &&
		slices.Equal(m.history.Changes(), other.history.Changes())
}

// IsMidBatch reports whether the durable watermark lies inside a batch, which is then partial.
func (m storeMetadata) IsMidBatch() bool {
	if m.durableWatermark == 0 {
		return false
	}
	batch, covered := m.history.BatchOf(m.durableWatermark - 1)
	return covered && batch.Last >= m.durableWatermark
}

// Validate returns an error unless the metadata's watermarks and history are consistent.
func (m storeMetadata) Validate() error {
	if m.deletionWatermark > m.scheduledDeletionWatermark {
		return fmt.Errorf("deletion watermark %d exceeds the scheduled deletion watermark %d",
			m.deletionWatermark, m.scheduledDeletionWatermark)
	}
	if m.deletionWatermark > m.durableWatermark {
		return fmt.Errorf("deletion watermark %d exceeds the durable watermark %d",
			m.deletionWatermark, m.durableWatermark)
	}
	if err := validateBatchSizeChanges(m.history.Changes()); err != nil {
		return fmt.Errorf("invalid history: %w", err)
	}
	midBatch := m.IsMidBatch()
	if midBatch && m.partialBatchLength < batchHeaderSize {
		return fmt.Errorf(
			"durable watermark %d is inside a batch, whose partial batch file length %d is too short",
			m.durableWatermark, m.partialBatchLength)
	}
	if !midBatch && m.partialBatchLength != 0 {
		return fmt.Errorf("durable watermark %d starts a batch, yet a partial batch length of %d is recorded",
			m.durableWatermark, m.partialBatchLength)
	}
	return nil
}

// Serialize returns the metadata's binary form.
func (m storeMetadata) Serialize() []byte {
	changes := m.history.Changes()
	data := make([]byte, storeMetadataFixedSize, storeMetadataFixedSize+len(changes)*batchSizeChangeSize)
	binary.BigEndian.PutUint32(data[0:4], storeMetadataVersion)
	binary.BigEndian.PutUint32(data[4:8], sequentialStoreKind)
	binary.BigEndian.PutUint64(data[8:16], m.sequenceNumber)
	binary.BigEndian.PutUint64(data[16:24], m.scheduledDeletionWatermark)
	binary.BigEndian.PutUint64(data[24:32], m.deletionWatermark)
	binary.BigEndian.PutUint64(data[32:40], m.durableWatermark)
	binary.BigEndian.PutUint64(data[40:48], m.partialBatchLength)
	//nolint:gosec // a history never nears 2^32 changes
	binary.BigEndian.PutUint32(data[48:52], uint32(len(changes)))
	for _, change := range changes {
		data = binary.BigEndian.AppendUint64(data, change.start)
		data = binary.BigEndian.AppendUint64(data, change.batchSize)
	}
	return data
}

// deserializeStoreMetadata parses metadata written by Serialize().
func deserializeStoreMetadata(data []byte) (storeMetadata, error) {
	if len(data) < 8 {
		return storeMetadata{}, fmt.Errorf("metadata is %d bytes, too short to hold a version and a store kind",
			len(data))
	}
	version := binary.BigEndian.Uint32(data[0:4])
	if version != storeMetadataVersion {
		return storeMetadata{}, fmt.Errorf("unsupported metadata version %d", version)
	}
	kind := binary.BigEndian.Uint32(data[4:8])
	if kind != sequentialStoreKind {
		return storeMetadata{}, fmt.Errorf("metadata is of store kind %d, not of a sequential store (kind %d)",
			kind, sequentialStoreKind)
	}
	if len(data) < storeMetadataFixedSize {
		return storeMetadata{}, fmt.Errorf("metadata is %d bytes, too short to hold its %d byte fixed part",
			len(data), storeMetadataFixedSize)
	}
	changeCount := uint64(binary.BigEndian.Uint32(data[48:52]))
	expectedSize := uint64(storeMetadataFixedSize) + changeCount*batchSizeChangeSize
	if uint64(len(data)) != expectedSize {
		return storeMetadata{}, fmt.Errorf("metadata with %d batch size changes is %d bytes, expected %d",
			changeCount, len(data), expectedSize)
	}
	changes := make([]BatchSizeChange, 0, changeCount)
	for offset := storeMetadataFixedSize; offset < len(data); offset += batchSizeChangeSize {
		changes = append(changes, BatchSizeChange{
			start:     binary.BigEndian.Uint64(data[offset : offset+8]),
			batchSize: binary.BigEndian.Uint64(data[offset+8 : offset+16]),
		})
	}
	metadata := storeMetadata{
		sequenceNumber:             binary.BigEndian.Uint64(data[8:16]),
		scheduledDeletionWatermark: binary.BigEndian.Uint64(data[16:24]),
		deletionWatermark:          binary.BigEndian.Uint64(data[24:32]),
		durableWatermark:           binary.BigEndian.Uint64(data[32:40]),
		partialBatchLength:         binary.BigEndian.Uint64(data[40:48]),
		history:                    newBatchHistory(changes),
	}
	if metadata.sequenceNumber == 0 {
		return storeMetadata{}, fmt.Errorf("metadata has sequence number 0, which no write records")
	}
	if err := metadata.Validate(); err != nil {
		return storeMetadata{}, fmt.Errorf("invalid metadata: %w", err)
	}
	return metadata, nil
}
