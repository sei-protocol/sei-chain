package cdkdatalake

import (
	"fmt"

	datalaketypes "github.com/sei-protocol/sei-chain/sei-db/datalake/types"
)

var _ datalaketypes.DataLakeStream = (*dataObjectPutStream)(nil)

// dataObjectPutStream is the stream a stream put writes: the data object header followed by the bytes of the
// caller's value stream.
type dataObjectPutStream struct {
	// The header bytes not yet returned by Read().
	unreadHeader []byte

	// The caller's value stream.
	value datalaketypes.DataLakeStream
}

// newDataObjectPutStream returns the stream a stream put of value writes. Closing it closes value.
func newDataObjectPutStream(value datalaketypes.DataLakeStream) *dataObjectPutStream {
	return &dataObjectPutStream{
		unreadHeader: serializeDataObjectHeader(),
		value:        value,
	}
}

// Read reads the next bytes of the data object.
func (s *dataObjectPutStream) Read(p []byte) (int, error) {
	if len(s.unreadHeader) > 0 {
		n := copy(p, s.unreadHeader)
		s.unreadHeader = s.unreadHeader[n:]
		return n, nil
	}
	// Unwrapped, since io.Copy() recognizes the end of the stream only by comparing against io.EOF.
	return s.value.Read(p)
}

// Reset restarts the data object from the first byte of its header.
func (s *dataObjectPutStream) Reset() error {
	if err := s.value.Reset(); err != nil {
		return fmt.Errorf("reset value stream: %w", err)
	}
	s.unreadHeader = serializeDataObjectHeader()
	return nil
}

// Close closes the value stream.
func (s *dataObjectPutStream) Close() error {
	if err := s.value.Close(); err != nil {
		return fmt.Errorf("close value stream: %w", err)
	}
	return nil
}
