package sparselake

import (
	"context"
	"fmt"
	"io"

	"github.com/klauspost/compress/zstd"
	"github.com/sei-protocol/sei-chain/sei-db/db_engine/seqlake/lakecommon"
)

var _ io.ReadCloser = (*valueFileGetStream)(nil)

// valueFileGetStream reads the value held by a value file from a stream over the file, decompressing it on the
// goroutine that reads it.
type valueFileGetStream struct {
	// The value, read from file.
	value io.Reader

	// Decompresses the value. Nil when the value is stored uncompressed.
	decompressor *zstd.Decoder

	// The stream over the value file.
	file io.ReadCloser
}

// Opens a stream over the value for the provided key, which reads the value under ctx. The caller must close it.
func openValueStream(
	ctx context.Context,
	storeBucket *storeBucket,
	key uint64,
	config SparseDataLakeConfig,
) (
	value io.ReadCloser,
	// False if the key's value file does not exist.
	found bool,
	err error,
) {
	file, found, err := storeBucket.GetStream(ctx, key)
	if err != nil {
		return nil, false, fmt.Errorf("open the value file of key %d: %w", key, err)
	}
	if !found {
		return nil, false, nil
	}
	stream, err := openValueFileGetStream(file, config)
	if err != nil {
		_ = file.Close()
		return nil, false, fmt.Errorf("open the value of key %d: %w", key, err)
	}
	return stream, true, nil
}

// Returns the value for the provided key, read whole.
func readValue(
	ctx context.Context,
	storeBucket *storeBucket,
	key uint64,
	config SparseDataLakeConfig,
) (
	value []byte,
	// False if the key's value file does not exist.
	found bool,
	err error,
) {
	stream, found, err := openValueStream(ctx, storeBucket, key, config)
	if err != nil {
		return nil, false, fmt.Errorf("read key %d: %w", key, err)
	}
	if !found {
		return nil, false, nil
	}
	// The value file is only read, so closing it cannot lose anything.
	defer func() { _ = stream.Close() }()
	value, err = io.ReadAll(stream)
	if err != nil {
		return nil, false, fmt.Errorf("read the value of key %d: %w", key, err)
	}
	return value, true, nil
}

// Reads and checks the header at the start of the provided value file, and returns a stream over the value the file
// holds. Reading the value fails once it, or the bytes storing it, exceed what config.MaxValueSize allows. Closing the
// stream closes the file; the file is left open when opening fails.
func openValueFileGetStream(file io.ReadCloser, config SparseDataLakeConfig) (*valueFileGetStream, error) {
	compression, err := readValueFileHeader(file)
	if err != nil {
		return nil, fmt.Errorf("open the value file: %w", err)
	}
	switch compression {
	case lakecommon.CompressionNone:
		value := limitSize(file, config.MaxValueSize, "value")
		return &valueFileGetStream{value: value, file: file}, nil
	case lakecommon.CompressionZstd:
		// Skippable frames hold no value bytes, so the stored bytes need a limit of their own.
		stored := limitSize(file, lakecommon.MaxStoredValueSize(config.MaxValueSize), "stored value")
		// No size limit for the decoder itself, which would read it as a window limit on a stream. The value's
		// bytes are counted below instead.
		// Decoding on the reader's goroutine, rather than ahead of it on zstd's own goroutines.
		options := append(config.Zstd.DecoderOptions(0), zstd.WithDecoderConcurrency(1))
		decompressor, err := zstd.NewReader(stored, options...)
		if err != nil {
			return nil, fmt.Errorf("create the zstd decoder: %w", err)
		}
		value := limitSize(decompressor, config.MaxValueSize, "value")
		return &valueFileGetStream{value: value, decompressor: decompressor, file: file}, nil
	default:
		return nil, fmt.Errorf("unsupported compression schema %d", compression)
	}
}

// Read reads the next bytes of the value. Its errors are unwrapped, since callers recognize the end of the value
// only by comparing against io.EOF.
func (s *valueFileGetStream) Read(p []byte) (int, error) {
	return s.value.Read(p)
}

// Close releases the decompressor and closes the stream over the value file.
func (s *valueFileGetStream) Close() error {
	if s.decompressor != nil {
		s.decompressor.Close()
	}
	if err := s.file.Close(); err != nil {
		return fmt.Errorf("close the value file: %w", err)
	}
	return nil
}
