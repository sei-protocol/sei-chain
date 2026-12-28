package seqlake

import (
	"fmt"
	"strconv"
	"strings"
)

// fileNameDigits is the number of zero-padded decimal digits each key in a batch file's name takes, so that names sort
// in key order.
const fileNameDigits = 20

// Returns the provided key as it appears in a file name.
func formatFileNameKey(key uint64) string {
	return fmt.Sprintf("%0*d", fileNameDigits, key)
}

// Returns the first and last keys of the batch held by the batch file with the provided name within its store.
func ParseFileName(name string) (
	first uint64,
	last uint64,
	err error,
) {
	batch, err := parseBatchFileName(name)
	if err != nil {
		return 0, 0, fmt.Errorf("parse batch file name: %w", err)
	}
	return batch.First, batch.Last, nil
}

// Returns the batch held by the batch file with the provided name within its store.
func parseBatchFileName(name string) (BatchDescriptor, error) {
	firstName, lastName, isRange := strings.Cut(name, "-")
	first, err := parseFileNameKey(firstName)
	if err != nil {
		return BatchDescriptor{}, fmt.Errorf("file name %q: %w", name, err)
	}
	if !isRange {
		return BatchDescriptor{First: first, Last: first}, nil
	}
	last, err := parseFileNameKey(lastName)
	if err != nil {
		return BatchDescriptor{}, fmt.Errorf("file name %q: %w", name, err)
	}
	if last <= first {
		return BatchDescriptor{}, fmt.Errorf("file name %q has its last key at or below its first", name)
	}
	return BatchDescriptor{First: first, Last: last}, nil
}

// parseFileNameKey returns the key one part of a file name holds.
func parseFileNameKey(part string) (uint64, error) {
	if len(part) != fileNameDigits {
		return 0, fmt.Errorf("key %q is not %d digits", part, fileNameDigits)
	}
	key, err := strconv.ParseUint(part, 10, 64)
	if err != nil {
		return 0, fmt.Errorf("parse key %q: %w", part, err)
	}
	return key, nil
}

// Returns name prefixes that, listed in order, cover exactly the file names whose first key is at or above the
// provided key, in ascending order. The first prefix is the key's own name, and each later one matches the key's digits
// up to some position and then has a larger digit there.
func prefixesAtOrAbove(key uint64) []string {
	digits := formatFileNameKey(key)
	prefixes := []string{digits}
	for position := fileNameDigits - 1; position >= 0; position-- {
		for digit := digits[position] + 1; digit <= '9'; digit++ {
			prefixes = append(prefixes, digits[:position]+string(digit))
		}
	}
	return prefixes
}
