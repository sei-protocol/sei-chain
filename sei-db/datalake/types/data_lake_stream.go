package types

import "io"

var _ io.Reader = DataLakeStream(nil)

// DataLakeStream is a value read as a stream.
type DataLakeStream interface {
	// Read reads the next bytes of the stream into p, with the semantics of io.Reader.
	Read(p []byte) (n int, err error)

	// Close releases the stream's resources. No other method is called afterwards.
	Close() error
}
