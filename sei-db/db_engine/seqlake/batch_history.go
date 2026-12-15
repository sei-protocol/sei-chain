package seqlake

import (
	"fmt"
	"slices"
	"sort"
)

// historyEntry records that the batches starting at start hold batchSize keys each, until the next entry.
type historyEntry struct {
	// The first key of the first batch the entry covers.
	start uint64

	// The number of keys each batch the entry covers holds.
	batchSize uint64
}

// batchHistory is a store's batch size history: entries in ascending order of start. A key's batch is a pure function
// of the history.
type batchHistory struct {
	// The entries, in ascending order of start. Never modified in place, so copies of a history share it safely.
	entries []historyEntry
}

// Returns the history holding the provided entries, which must be in ascending order of their first keys.
func newBatchHistory(entries []historyEntry) batchHistory {
	return batchHistory{entries: entries}
}

// Entries returns the history's entries in ascending order of start. The caller must not modify them.
func (h batchHistory) Entries() []historyEntry {
	return h.entries
}

// IsEmpty reports whether the history has no entry.
func (h batchHistory) IsEmpty() bool {
	return len(h.entries) == 0
}

// LastBatchSize returns the batch size of the last entry, and false if the history is empty.
func (h batchHistory) LastBatchSize() (uint64, bool) {
	if len(h.entries) == 0 {
		return 0, false
	}
	return h.entries[len(h.entries)-1].batchSize, true
}

// Returns the batch holding the provided key, and false if the key lies below every entry.
func (h batchHistory) BatchOf(key uint64) (batchRange, bool) {
	// The number of entries starting at or below key.
	covering := sort.Search(len(h.entries), func(i int) bool { return h.entries[i].start > key })
	if covering == 0 {
		return batchRange{}, false
	}
	entry := h.entries[covering-1]
	first := entry.start + (key-entry.start)/entry.batchSize*entry.batchSize
	return batchRange{First: first, Last: batchEnd(first, entry.batchSize)}, true
}

// Returns the history with an entry appended that starts batches of batchSize keys at the provided key. Entries
// starting at or above that key are dropped first.
func (h batchHistory) WithEntry(start uint64, batchSize uint64) batchHistory {
	kept := h.Before(start).entries
	entries := append(slices.Clone(kept), historyEntry{start: start, batchSize: batchSize})
	return batchHistory{entries: entries}
}

// Returns the history without its entries starting at or above the provided key.
func (h batchHistory) Before(key uint64) batchHistory {
	kept := sort.Search(len(h.entries), func(i int) bool { return h.entries[i].start >= key })
	return batchHistory{entries: h.entries[:kept]}
}

// Recorded returns the entries a metadata write records: those that start below durableWatermark, without those whose
// every batch lies below deletionWatermark.
func (h batchHistory) Recorded(durableWatermark uint64, deletionWatermark uint64) []historyEntry {
	entries := h.Before(durableWatermark).entries
	// The number of leading entries the next entry also starts at or below deletionWatermark.
	dropped := 0
	for dropped+1 < len(entries) && entries[dropped+1].start <= deletionWatermark {
		dropped++
	}
	return entries[dropped:]
}

// Returns an error unless the provided entries are a valid history: their starts strictly ascending and their batch
// sizes positive.
func validateHistoryEntries(entries []historyEntry) error {
	for i, entry := range entries {
		if entry.batchSize == 0 {
			return fmt.Errorf("history entry %d has batch size 0", i)
		}
		if i > 0 && entry.start <= entries[i-1].start {
			return fmt.Errorf("history entry %d starts at %d, not above the previous entry's start %d",
				i, entry.start, entries[i-1].start)
		}
	}
	return nil
}
