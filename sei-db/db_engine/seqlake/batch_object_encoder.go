package seqlake

import (
	"encoding/binary"
	"fmt"
	"io"

	"github.com/sei-protocol/sei-chain/sei-db/db_engine/seqlake/lakecommon"
)

// batchObjectVersion is the serialization version of a batch object.
const batchObjectVersion uint32 = 1

// batchObjectHeaderSize is the length of a batch object's header: the version, the nonce, then the compression schema.
const batchObjectHeaderSize = 4 + 4 + 4

// batchObjectHeader is the content of a batch object's header after its version.
type batchObjectHeader struct {
	// Grows each time the object is written again under its name. A reader whose reads of the object start and end
	// with the same nonce read a single version of it.
	nonce uint32

	// The compression of the object's values.
	compression lakecommon.CompressionSchema
}

// batchObjectEncoder writes a batch object to a stream: its header, then a record holding each stored value, then, at
// Finish(), the index of the records. Not goroutine safe.
type batchObjectEncoder struct {
	// Receives the object's bytes.
	out io.Writer

	// The end offset of each record written, in key order.
	recordEnds []uint64

	// The number of bytes written to out.
	written int64
}

// Returns an encoder writing to the provided writer, having written the provided header.
func newBatchObjectEncoder(out io.Writer, header batchObjectHeader) (*batchObjectEncoder, error) {
	e := &batchObjectEncoder{out: out}
	if err := e.write(serializeBatchObjectHeader(header)); err != nil {
		return nil, fmt.Errorf("write header: %w", err)
	}
	return e, nil
}

// Appends a record holding the provided value, already stored with the object's compression.
func (e *batchObjectEncoder) Add(stored []byte) error {
	if err := e.write(binary.BigEndian.AppendUint64(nil, uint64(len(stored)))); err != nil {
		return fmt.Errorf("write stored length: %w", err)
	}
	if err := e.write(stored); err != nil {
		return fmt.Errorf("write stored value: %w", err)
	}
	e.recordEnds = append(e.recordEnds, uint64(e.written)) //nolint:gosec // Written() is never negative
	return nil
}

// Finish writes the index of the records written. No value may be added afterwards.
func (e *batchObjectEncoder) Finish() error {
	if err := e.write(serializeBatchObjectIndex(e.recordEnds)); err != nil {
		return fmt.Errorf("write index: %w", err)
	}
	return nil
}

// Written returns the number of bytes written so far.
func (e *batchObjectEncoder) Written() int64 {
	return e.written
}

// Writes the provided bytes to the encoder's output.
func (e *batchObjectEncoder) write(data []byte) error {
	n, err := e.out.Write(data)
	e.written += int64(n)
	if err != nil {
		return fmt.Errorf("write %d bytes: %w", len(data), err)
	}
	return nil
}

// Returns the serialized header of a batch object, version included.
func serializeBatchObjectHeader(header batchObjectHeader) []byte {
	data := make([]byte, batchObjectHeaderSize)
	binary.BigEndian.PutUint32(data[0:4], batchObjectVersion)
	binary.BigEndian.PutUint32(data[4:8], header.nonce)
	binary.BigEndian.PutUint32(data[8:12], uint32(header.compression))
	return data
}

// Returns the header of the batch object whose first batchObjectHeaderSize bytes are the provided data, or an error
// unless this version can read the object.
func parseBatchObjectHeader(data []byte) (batchObjectHeader, error) {
	version := binary.BigEndian.Uint32(data[0:4])
	if version != batchObjectVersion {
		return batchObjectHeader{}, fmt.Errorf("unsupported batch object version %d", version)
	}
	header := batchObjectHeader{
		nonce:       binary.BigEndian.Uint32(data[4:8]),
		compression: lakecommon.CompressionSchema(binary.BigEndian.Uint32(data[8:12])),
	}
	if err := header.compression.Validate(); err != nil {
		return batchObjectHeader{}, fmt.Errorf("invalid compression: %w", err)
	}
	return header, nil
}
