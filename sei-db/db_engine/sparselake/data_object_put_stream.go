package sparselake

import (
	"bytes"
	"errors"
	"fmt"
	"io"

	"github.com/klauspost/compress/zstd"

	datalaketypes "github.com/sei-protocol/sei-chain/sei-db/datalake/types"
	"github.com/sei-protocol/sei-chain/sei-db/db_engine/seqlake/lakecommon"
)

// putStreamReadSize is the most bytes a put stream reads from its value stream at once.
const putStreamReadSize = 128 << 10 // 128 KiB

var _ datalaketypes.DataLakeStream = (*dataObjectPutStream)(nil)

// dataObjectPutStream is the stream a stream put writes: the data object header followed by the value read from the
// caller's value stream, compressed as the store's config selects. It compresses on the goroutine that reads it.
type dataObjectPutStream struct {
	// The bytes of the data object made and not yet returned by Read().
	unread bytes.Buffer

	// The caller's value stream.
	value datalaketypes.DataLakeStream

	// The store's configuration.
	config SparseDataLakeConfig

	// Compresses the value into unread. Nil when the value is stored uncompressed.
	compressor *zstd.Encoder

	// Receives each read of the value stream.
	readBuffer []byte

	// The number of value bytes read since the data object started.
	valueSize uint64

	// Whether the value stream has ended.
	valueEnded bool
}

// Returns the stream that a stream put of the provided value writes. Closing it closes the value.
func newDataObjectPutStream(
	value datalaketypes.DataLakeStream,
	config SparseDataLakeConfig,
) (*dataObjectPutStream, error) {
	stream := &dataObjectPutStream{
		value:      value,
		config:     config,
		readBuffer: make([]byte, putStreamReadSize),
	}
	if config.Compression == lakecommon.CompressionZstd {
		compressor, err := zstd.NewWriter(&stream.unread, config.Zstd.EncoderOptions()...)
		if err != nil {
			return nil, fmt.Errorf("create the zstd encoder: %w", err)
		}
		stream.compressor = compressor
	}
	stream.restart()
	return stream, nil
}

// Read reads the next bytes of the data object. A failure of the value stream is returned unwrapped.
func (s *dataObjectPutStream) Read(p []byte) (int, error) {
	for s.unread.Len() == 0 {
		if s.valueEnded {
			// Unwrapped, since io.Copy() recognizes the end of the stream only by comparing against io.EOF.
			return 0, io.EOF
		}
		if err := s.readValue(); err != nil {
			return 0, err
		}
	}
	// A bytes.Buffer read fails only when the buffer is empty, which unread is not.
	n, _ := s.unread.Read(p)
	return n, nil
}

// Reset restarts the data object from the first byte of its header.
func (s *dataObjectPutStream) Reset() error {
	if err := s.value.Reset(); err != nil {
		return fmt.Errorf("reset value stream: %w", err)
	}
	s.restart()
	return nil
}

// Close closes the value stream.
func (s *dataObjectPutStream) Close() error {
	if err := s.value.Close(); err != nil {
		return fmt.Errorf("close value stream: %w", err)
	}
	return nil
}

// restart sets the data object back to its first byte, with the header unread and none of the value read.
func (s *dataObjectPutStream) restart() {
	s.unread.Reset()
	s.unread.Write(serializeDataObjectHeader(s.config.Compression))
	if s.compressor != nil {
		s.compressor.Reset(&s.unread)
	}
	s.valueSize = 0
	s.valueEnded = false
}

// readValue reads the next bytes of the value stream and adds them to unread, compressed if the value is. A failure of
// the value stream is returned unwrapped.
func (s *dataObjectPutStream) readValue() error {
	n, err := s.value.Read(s.readBuffer)
	if n > 0 {
		if addErr := s.addValueBytes(s.readBuffer[:n]); addErr != nil {
			return addErr
		}
	}
	if errors.Is(err, io.EOF) {
		return s.endValue()
	}
	return err
}

// addValueBytes adds the next bytes of the value to unread, compressed if the value is. It fails once the value is
// larger than the store's limit.
func (s *dataObjectPutStream) addValueBytes(valueBytes []byte) error {
	s.valueSize += uint64(len(valueBytes))
	if err := lakecommon.CheckValueSize(s.valueSize, s.config.MaxValueSize); err != nil {
		return fmt.Errorf("invalid value: %w", err)
	}
	if s.compressor == nil {
		s.unread.Write(valueBytes)
		return nil
	}
	if _, err := s.compressor.Write(valueBytes); err != nil {
		return fmt.Errorf("compress the value: %w", err)
	}
	return nil
}

// endValue records that the value stream has ended, and adds the rest of the compressed value to unread.
func (s *dataObjectPutStream) endValue() error {
	s.valueEnded = true
	if s.compressor == nil {
		return nil
	}
	if err := s.compressor.Close(); err != nil {
		return fmt.Errorf("finish compressing the value: %w", err)
	}
	return nil
}
