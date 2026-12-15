package sparselake

import (
	"fmt"
	"io"
)

// sizeLimitedReader reads from another reader, and fails a read that would take the total read past a limit.
type sizeLimitedReader struct {
	// The reader read from.
	reader io.Reader

	// The number of bytes that may still be read.
	remaining uint64

	// The most bytes that may be read in total.
	limit uint64

	// Names the bytes read, in errors.
	description string
}

// Returns a reader over the provided reader that fails once more bytes than the provided limit are read from it.
// Returns the provided reader itself when the limit is 0, meaning no limit.
func limitSize(
	reader io.Reader,
	limit uint64,
	// Names the bytes read, in errors.
	description string,
) io.Reader {
	if limit == 0 {
		return reader
	}
	return &sizeLimitedReader{reader: reader, remaining: limit, limit: limit, description: description}
}

// Read reads from the underlying reader, whose errors it returns unwrapped. It fails rather than return bytes beyond
// the limit.
func (r *sizeLimitedReader) Read(p []byte) (int, error) {
	if uint64(len(p)) > r.remaining {
		// One byte beyond the limit is enough to tell that the bytes do not fit.
		p = p[:r.remaining+1]
	}
	n, err := r.reader.Read(p)
	//nolint:gosec // a read count is never negative
	read := uint64(n)
	if read > r.remaining {
		//nolint:gosec // remaining is below n, which is an int
		return int(r.remaining), fmt.Errorf("%s is larger than the limit of %d bytes", r.description, r.limit)
	}
	r.remaining -= read
	return n, err
}
