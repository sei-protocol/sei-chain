package seqlake

import (
	"encoding/binary"
	"fmt"
	"io"
)

// batchObjectVersion is the serialization version of a batch object.
const batchObjectVersion uint32 = 1

// batchObjectHeaderSize is the length of a batch object's header: the version followed by the compression schema.
const batchObjectHeaderSize = 4 + 4

// batchObjectEncoder writes a batch object to a stream: its header, then a record holding each value, then, at
// Finish(), the index of the records. Not goroutine safe.
type batchObjectEncoder struct {
	// Receives the object's bytes.
	out io.Writer

	// Compresses the values.
	codec *valueCodec

	// The compression of the object's values.
	compression CompressionSchema

	// The end offset of each record written, in key order.
	recordEnds []uint64

	// The number of bytes written to out.
	written int64
}

// Returns an encoder writing to the provided writer, having written the object's header.
func newBatchObjectEncoder(out io.Writer, codec *valueCodec) (*batchObjectEncoder, error) {
	e := &batchObjectEncoder{out: out, codec: codec, compression: codec.Compression()}
	if err := e.write(serializeBatchObjectHeader(e.compression)); err != nil {
		return nil, fmt.Errorf("write header: %w", err)
	}
	return e, nil
}

// Returns an encoder appending records to an object whose header and first records are already written to the provided
// writer.
func newContinuingBatchObjectEncoder(
	out io.Writer,
	codec *valueCodec,
	// The compression the object's header names.
	compression CompressionSchema,
	// The end offset of each record already written, in key order.
	recordEnds []uint64,
) *batchObjectEncoder {
	written := uint64(batchObjectHeaderSize)
	if len(recordEnds) > 0 {
		written = recordEnds[len(recordEnds)-1]
	}
	return &batchObjectEncoder{
		out:         out,
		codec:       codec,
		compression: compression,
		recordEnds:  recordEnds,
		written:     int64(written), //nolint:gosec // an object never nears 2^63 bytes
	}
}

// Appends a record holding the provided value to the object.
func (e *batchObjectEncoder) Add(value []byte) error {
	stored := e.codec.Compress(e.compression, value)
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

// Returns the header of a batch object whose values use the provided compression.
func serializeBatchObjectHeader(compression CompressionSchema) []byte {
	header := make([]byte, batchObjectHeaderSize)
	binary.BigEndian.PutUint32(header[0:4], batchObjectVersion)
	binary.BigEndian.PutUint32(header[4:8], uint32(compression))
	return header
}

// Returns the compression of the values of the batch object with the provided header, or an error unless this version
// can read the object.
func parseBatchObjectHeader(header []byte) (CompressionSchema, error) {
	version := binary.BigEndian.Uint32(header[0:4])
	if version != batchObjectVersion {
		return 0, fmt.Errorf("unsupported batch object version %d", version)
	}
	compression := CompressionSchema(binary.BigEndian.Uint32(header[4:8]))
	if err := compression.Validate(); err != nil {
		return 0, fmt.Errorf("invalid compression: %w", err)
	}
	return compression, nil
}
