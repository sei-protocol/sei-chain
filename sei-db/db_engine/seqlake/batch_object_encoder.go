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

// batchObjectEncoder writes a batch object to a stream: its header, then its values in frames, each frame ending once
// it reaches the frame size. Not goroutine safe.
type batchObjectEncoder struct {
	// Receives the object's bytes.
	out io.Writer

	// Compresses the frames.
	codec *frameCodec

	// The compression of the object's frames.
	compression CompressionSchema

	// The number of uncompressed bytes at which a frame ends.
	frameSize uint64

	// The current frame's uncompressed entries.
	frame []byte

	// The number of bytes written to out.
	written int64
}

// Returns an encoder writing to the provided writer, having written the object's header.
func newBatchObjectEncoder(
	out io.Writer,
	codec *frameCodec,
	// The number of uncompressed bytes at which a frame ends.
	frameSize uint64,
) (*batchObjectEncoder, error) {
	e := &batchObjectEncoder{out: out, codec: codec, compression: codec.Compression(), frameSize: frameSize}
	if err := e.write(serializeBatchObjectHeader(e.compression)); err != nil {
		return nil, fmt.Errorf("write header: %w", err)
	}
	return e, nil
}

// Returns an encoder appending frames to an object whose header and first frames are already written to the provided
// writer.
func newContinuingBatchObjectEncoder(
	out io.Writer,
	codec *frameCodec,
	// The compression the object's header names.
	compression CompressionSchema,
	// The number of uncompressed bytes at which a frame ends.
	frameSize uint64,
	// The number of bytes of the object already written.
	prefixLength uint64,
) *batchObjectEncoder {
	return &batchObjectEncoder{
		out:         out,
		codec:       codec,
		compression: compression,
		frameSize:   frameSize,
		written:     int64(prefixLength), //nolint:gosec // an object never nears 2^63 bytes
	}
}

// Appends the provided value to the object, writing the current frame once it reaches the frame size.
func (e *batchObjectEncoder) Add(value []byte) error {
	e.frame = binary.BigEndian.AppendUint64(e.frame, uint64(len(value)))
	e.frame = append(e.frame, value...)
	if uint64(len(e.frame)) < e.frameSize {
		return nil
	}
	if err := e.writeFrame(); err != nil {
		return fmt.Errorf("write frame: %w", err)
	}
	return nil
}

// Finish writes the last frame, if any value is not yet written.
func (e *batchObjectEncoder) Finish() error {
	if len(e.frame) == 0 {
		return nil
	}
	if err := e.writeFrame(); err != nil {
		return fmt.Errorf("write last frame: %w", err)
	}
	return nil
}

// Written returns the number of bytes written so far.
func (e *batchObjectEncoder) Written() int64 {
	return e.written
}

// writeFrame writes the current frame, stored with its length before it, and starts a new one.
func (e *batchObjectEncoder) writeFrame() error {
	stored := e.codec.Compress(e.compression, e.frame)
	length := binary.BigEndian.AppendUint64(nil, uint64(len(stored)))
	if err := e.write(length); err != nil {
		return fmt.Errorf("write frame length: %w", err)
	}
	if err := e.write(stored); err != nil {
		return fmt.Errorf("write stored frame: %w", err)
	}
	e.frame = e.frame[:0]
	return nil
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

// Returns the header of a batch object whose frames use the provided compression.
func serializeBatchObjectHeader(compression CompressionSchema) []byte {
	header := make([]byte, batchObjectHeaderSize)
	binary.BigEndian.PutUint32(header[0:4], batchObjectVersion)
	binary.BigEndian.PutUint32(header[4:8], uint32(compression))
	return header
}

// Returns the compression of the frames of the batch object with the provided header, or an error unless this version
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
