package state

import (
	"fmt"
	"strings"
)

// BenchJournalTypes returns the type name of every journal entry, in order.
// Measurement-only (debug_benchTx check runs); read-only.
func (s *DBImpl) BenchJournalTypes() []string {
	out := make([]string, len(s.journal))
	for i, e := range s.journal {
		out[i] = strings.TrimPrefix(fmt.Sprintf("%T", e), "*state.")
	}
	return out
}
