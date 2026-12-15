package seqlake

import (
	"fmt"
	"math"
	"strconv"
	"strings"
)

// objectNameDigits is the number of zero-padded decimal digits each key in an object's name takes, so that names sort
// in key order.
const objectNameDigits = 20

// batchRange is the keys of one batch, which one object holds: from First up to and including Last.
type batchRange struct {
	// The lowest key of the batch.
	First uint64

	// The highest key of the batch.
	Last uint64
}

// End returns one above the highest key of the batch.
func (r batchRange) End() uint64 {
	return r.Last + 1
}

// Len returns the number of keys in the batch.
func (r batchRange) Len() uint64 {
	return r.Last - r.First + 1
}

// ObjectName returns the name, within its store, of the object holding the batch: its key alone for a batch of one
// key, and otherwise its first and last keys joined by a hyphen.
func (r batchRange) ObjectName() string {
	if r.First == r.Last {
		return formatObjectNameKey(r.First)
	}
	return formatObjectNameKey(r.First) + "-" + formatObjectNameKey(r.Last)
}

// Returns the provided key as it appears in an object name.
func formatObjectNameKey(key uint64) string {
	return fmt.Sprintf("%0*d", objectNameDigits, key)
}

// Returns the name, within its store, of the object holding the batch from the provided first key up to and including
// the provided last key.
func BatchObjectName(first uint64, last uint64) string {
	return batchRange{First: first, Last: last}.ObjectName()
}

// Returns the first and last keys of the batch held by the object with the provided name within its store.
func ParseObjectName(name string) (
	first uint64,
	last uint64,
	err error,
) {
	batch, err := parseBatchObjectName(name)
	if err != nil {
		return 0, 0, fmt.Errorf("parse batch object name: %w", err)
	}
	return batch.First, batch.Last, nil
}

// Returns the batch held by the object with the provided name within its store.
func parseBatchObjectName(name string) (batchRange, error) {
	firstName, lastName, isRange := strings.Cut(name, "-")
	first, err := parseObjectNameKey(firstName)
	if err != nil {
		return batchRange{}, fmt.Errorf("object name %q: %w", name, err)
	}
	if !isRange {
		return batchRange{First: first, Last: first}, nil
	}
	last, err := parseObjectNameKey(lastName)
	if err != nil {
		return batchRange{}, fmt.Errorf("object name %q: %w", name, err)
	}
	if last <= first {
		return batchRange{}, fmt.Errorf("object name %q has its last key at or below its first", name)
	}
	return batchRange{First: first, Last: last}, nil
}

// parseObjectNameKey returns the key one part of an object name holds.
func parseObjectNameKey(part string) (uint64, error) {
	if len(part) != objectNameDigits {
		return 0, fmt.Errorf("key %q is not %d digits", part, objectNameDigits)
	}
	key, err := strconv.ParseUint(part, 10, 64)
	if err != nil {
		return 0, fmt.Errorf("parse key %q: %w", part, err)
	}
	return key, nil
}

// Returns name prefixes that, listed in order, cover exactly the object names whose first key is at or above the
// provided key, in ascending order. The first prefix is the key's own name, and each later one matches the key's digits
// up to some position and then has a larger digit there.
func prefixesAtOrAbove(key uint64) []string {
	digits := formatObjectNameKey(key)
	prefixes := []string{digits}
	for position := objectNameDigits - 1; position >= 0; position-- {
		for digit := digits[position] + 1; digit <= '9'; digit++ {
			prefixes = append(prefixes, digits[:position]+string(digit))
		}
	}
	return prefixes
}

// Returns the last key of a batch of the provided size starting at the provided first key, capped below
// math.MaxUint64, which is never a key.
func batchEnd(first uint64, size uint64) uint64 {
	if size > math.MaxUint64-1-first {
		return math.MaxUint64 - 1
	}
	return first + size - 1
}
