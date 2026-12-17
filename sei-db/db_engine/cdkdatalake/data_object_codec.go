package cdkdatalake

import (
	"fmt"

	"github.com/klauspost/compress/zstd"

	"github.com/sei-protocol/sei-chain/sei-db/common/threading"
)

// dataObjectCodec serializes and deserializes data objects, compressing values if configured to. It is goroutine safe.
type dataObjectCodec struct {
	// The store's configuration.
	config DataLakeConfig

	// Runs each compression and decompression.
	pool threading.Pool

	// Compresses values.
	encoder *zstd.Encoder

	// Decompresses values, refusing one larger than the store's limit.
	decoder *zstd.Decoder
}

// newDataObjectCodec returns a codec that serializes and deserializes data objects as config specifies.
func newDataObjectCodec(
	config DataLakeConfig,
	// Runs the codec's compression and decompression. Must stay open while the codec is in use.
	pool threading.Pool,
) (*dataObjectCodec, error) {
	concurrency := config.Zstd.Concurrency
	encoder, err := zstd.NewWriter(nil, config.Zstd.encoderOptions(concurrency)...)
	if err != nil {
		return nil, fmt.Errorf("create the zstd encoder: %w", err)
	}
	decoder, err := zstd.NewReader(nil, config.Zstd.decoderOptions(concurrency, config.MaxValueSize)...)
	if err != nil {
		return nil, fmt.Errorf("create the zstd decoder: %w", err)
	}
	return &dataObjectCodec{config: config, pool: pool, encoder: encoder, decoder: decoder}, nil
}

// Serialize returns the data object holding value, compressed as the store's configuration selects.
func (c *dataObjectCodec) Serialize(value []byte) ([]byte, error) {
	var object []byte
	var err error
	done := make(chan struct{})
	c.pool.Submit(func() {
		defer close(done)
		object, err = c.serialize(value)
	})
	<-done
	return object, err
}

// Deserialize returns the value held by a data object, whatever its compression. It fails when the value is larger
// than the store's limit. An uncompressed value shares object's memory.
func (c *dataObjectCodec) Deserialize(object []byte) ([]byte, error) {
	var value []byte
	var err error
	done := make(chan struct{})
	c.pool.Submit(func() {
		defer close(done)
		value, err = c.deserialize(object)
	})
	<-done
	return value, err
}

// serialize returns the data object holding value, on the calling goroutine.
func (c *dataObjectCodec) serialize(value []byte) ([]byte, error) {
	capacity := DataObjectHeaderSize + maxStoredValueSize(uint64(len(value)))
	object := append(make([]byte, 0, capacity), serializeDataObjectHeader(c.config.Compression)...)
	switch c.config.Compression {
	case CompressionNone:
		return append(object, value...), nil
	case CompressionZstd:
		return c.encoder.EncodeAll(value, object), nil
	default:
		return nil, fmt.Errorf("unsupported compression schema %d", c.config.Compression)
	}
}

// deserialize returns the value held by a data object, on the calling goroutine.
func (c *dataObjectCodec) deserialize(object []byte) ([]byte, error) {
	if len(object) < DataObjectHeaderSize {
		return nil, fmt.Errorf("data object is %d bytes, too short to hold a %d byte header",
			len(object), DataObjectHeaderSize)
	}
	compression, err := parseDataObjectHeader(object[:DataObjectHeaderSize])
	if err != nil {
		return nil, fmt.Errorf("invalid data object header: %w", err)
	}
	stored := object[DataObjectHeaderSize:]
	switch compression {
	case CompressionNone:
		if err := checkValueSize(uint64(len(stored)), c.config.MaxValueSize); err != nil {
			return nil, fmt.Errorf("invalid value: %w", err)
		}
		return stored, nil
	case CompressionZstd:
		value, err := c.decoder.DecodeAll(stored, nil)
		if err != nil {
			return nil, fmt.Errorf("decompress the value: %w", err)
		}
		if err := checkValueSize(uint64(len(value)), c.config.MaxValueSize); err != nil {
			return nil, fmt.Errorf("invalid value: %w", err)
		}
		return value, nil
	default:
		return nil, fmt.Errorf("unsupported compression schema %d", compression)
	}
}
