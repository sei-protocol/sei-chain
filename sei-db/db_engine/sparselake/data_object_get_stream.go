package sparselake

import (
	"fmt"
	"io"

	"github.com/klauspost/compress/zstd"
	"github.com/sei-protocol/sei-chain/sei-db/db_engine/seqlake/lakecommon"
)

var _ io.ReadCloser = (*dataObjectGetStream)(nil)

// dataObjectGetStream reads the value a data object holds from a stream over the object, decompressing it on the
// goroutine that reads it.
type dataObjectGetStream struct {
	// The value, read from object.
	value io.Reader

	// Decompresses the value. Nil when the value is stored uncompressed.
	decompressor *zstd.Decoder

	// The stream over the data object.
	object io.ReadCloser
}

// Reads and checks the header at the start of the provided object, and returns a stream over the value the object
// holds. Reading the value fails once it, or the bytes storing it, exceed what config.MaxValueSize allows. Closing the
// stream closes the object; the object is left open when opening fails.
func openDataObjectGetStream(object io.ReadCloser, config SparseDataLakeConfig) (*dataObjectGetStream, error) {
	compression, err := readDataObjectHeader(object)
	if err != nil {
		return nil, fmt.Errorf("open the data object: %w", err)
	}
	switch compression {
	case lakecommon.CompressionNone:
		value := limitSize(object, config.MaxValueSize, "value")
		return &dataObjectGetStream{value: value, object: object}, nil
	case lakecommon.CompressionZstd:
		// Skippable frames hold no value bytes, so the stored bytes need a limit of their own.
		stored := limitSize(object, lakecommon.MaxStoredValueSize(config.MaxValueSize), "stored value")
		// No size limit for the decoder itself, which would read it as a window limit on a stream. The value's
		// bytes are counted below instead.
		// Decoding on the reader's goroutine, rather than ahead of it on zstd's own goroutines.
		options := append(config.Zstd.DecoderOptions(0), zstd.WithDecoderConcurrency(1))
		decompressor, err := zstd.NewReader(stored, options...)
		if err != nil {
			return nil, fmt.Errorf("create the zstd decoder: %w", err)
		}
		value := limitSize(decompressor, config.MaxValueSize, "value")
		return &dataObjectGetStream{value: value, decompressor: decompressor, object: object}, nil
	default:
		return nil, fmt.Errorf("unsupported compression schema %d", compression)
	}
}

// Read reads the next bytes of the value. Its errors are unwrapped, since callers recognize the end of the value
// only by comparing against io.EOF.
func (s *dataObjectGetStream) Read(p []byte) (int, error) {
	return s.value.Read(p)
}

// Close releases the decompressor and closes the stream over the data object.
func (s *dataObjectGetStream) Close() error {
	if s.decompressor != nil {
		s.decompressor.Close()
	}
	if err := s.object.Close(); err != nil {
		return fmt.Errorf("close the data object: %w", err)
	}
	return nil
}
