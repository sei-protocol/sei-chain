package seqlake

import (
	"fmt"
	"time"

	"github.com/sei-protocol/sei-chain/sei-db/db_engine/seqlake/lakecommon"
)

// metadataManager writes a store's metadata object and tracks which metadata is crash durable. At most one metadata
// write is in flight at a time, and each write records a sequence number one above the last. Not thread safe.
type metadataManager struct {
	// Performs the metadata writes.
	writer *bucketWriter

	// The minimum time between the starts of unforced metadata writes.
	writeInterval time.Duration

	// The last metadata known to be crash durable.
	durableMetadata storeMetadata

	// The metadata write in flight, or nil.
	inFlightWrite *lakecommon.WriteResult

	// The metadata inFlightWrite is writing.
	inFlightMetadata storeMetadata

	// When the most recent metadata write started.
	lastWriteStart time.Time
}

// newMetadataManager returns a manager for a store whose durable metadata is durableMetadata.
func newMetadataManager(
	writer *bucketWriter,
	// The minimum time between the starts of unforced metadata writes.
	writeInterval time.Duration,
	// The store's metadata as loaded, or the zero metadata of a store without a metadata object.
	durableMetadata storeMetadata,
) *metadataManager {
	return &metadataManager{
		writer:          writer,
		writeInterval:   writeInterval,
		durableMetadata: durableMetadata,
	}
}

// DurableMetadata returns the last metadata known to be crash durable.
func (m *metadataManager) DurableMetadata() storeMetadata {
	return m.durableMetadata
}

// FinalizeWrite records the metadata write in flight as durable if it has finished.
func (m *metadataManager) FinalizeWrite() error {
	if m.inFlightWrite == nil {
		return nil
	}
	err, done := m.inFlightWrite.Check()
	if !done {
		return nil
	}
	m.inFlightWrite = nil
	if err != nil {
		return fmt.Errorf("write metadata: %w", err)
	}
	m.durableMetadata = m.inFlightMetadata
	return nil
}

// Write starts a write of current, the store's metadata as of now whatever its sequence number, unless a write is in
// flight or current records what the durable metadata does. Unless force is true, it writes only once the write
// interval has passed since the last write started.
func (m *metadataManager) Write(
	current storeMetadata,
	// True to write whatever the write interval.
	force bool,
	// True to first wait for the write in flight, and to return only once the metadata written is durable.
	wait bool,
) error {
	if wait {
		if err := m.waitForInFlightWrite(); err != nil {
			return fmt.Errorf("finish the metadata write in flight: %w", err)
		}
	}
	due := force || time.Since(m.lastWriteStart) >= m.writeInterval
	if m.inFlightWrite == nil && due && !current.SameContent(m.durableMetadata) {
		if err := current.Validate(); err != nil {
			return fmt.Errorf("start a metadata write: %w", err)
		}
		current = current.WithSequenceNumber(m.durableMetadata.SequenceNumber() + 1)
		m.inFlightMetadata = current
		m.lastWriteStart = time.Now()
		m.inFlightWrite = m.writer.WriteMetadata(current.Serialize())
	}
	if wait {
		if err := m.waitForInFlightWrite(); err != nil {
			return fmt.Errorf("finish the metadata write: %w", err)
		}
	}
	return nil
}

// waitForInFlightWrite waits for the metadata write in flight, if any, and records it as durable.
func (m *metadataManager) waitForInFlightWrite() error {
	if m.inFlightWrite == nil {
		return nil
	}
	// FinalizeWrite() reports the write's outcome.
	_ = m.inFlightWrite.Wait()
	if err := m.FinalizeWrite(); err != nil {
		return fmt.Errorf("wait for the metadata write: %w", err)
	}
	return nil
}
