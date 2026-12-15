package sparselake

import (
	"bytes"
	"encoding/binary"
	"fmt"
	"io"
	"math/rand"
	"testing"

	"github.com/klauspost/compress/zstd"
	"github.com/stretchr/testify/require"

	"github.com/sei-protocol/sei-chain/sei-db/common/threading"
	"github.com/sei-protocol/sei-chain/sei-tendermint/libs/utils"
)

// testCompressions lists every compression schema a store can write.
var testCompressions = []CompressionSchema{CompressionNone, CompressionZstd}

// testDataObjectHeader returns a data object header with the given serialization and compression schemas.
func testDataObjectHeader(schema DataSerializationSchema, compression CompressionSchema) []byte {
	header := make([]byte, DataObjectHeaderSize)
	binary.BigEndian.PutUint32(header[0:4], uint32(schema))
	binary.BigEndian.PutUint32(header[4:8], uint32(compression))
	return header
}

// testCodec writes and reads data objects through the streams a store writes and reads them with.
type testCodec struct {
	// The configuration of the store whose streams are used.
	config SparseDataLakeConfig
}

// newTestCodec returns a codec using the streams of a store with config.
func newTestCodec(_ *testing.T, config SparseDataLakeConfig) *testCodec {
	return &testCodec{config: config}
}

// Serialize returns the data object holding value.
func (c *testCodec) Serialize(value []byte) ([]byte, error) {
	stream, err := newDataObjectPutStream(newTestStream(value), c.config)
	if err != nil {
		return nil, fmt.Errorf("open: %w", err)
	}
	object, err := io.ReadAll(stream)
	if err != nil {
		return nil, fmt.Errorf("read: %w", err)
	}
	return object, nil
}

// Deserialize returns the value data object holds.
func (c *testCodec) Deserialize(object []byte) ([]byte, error) {
	return readTestDataObjectStream(object, c.config)
}

// testDataObject returns the data object holding value, as a store with the default configuration writes it.
func testDataObject(t *testing.T, value []byte) []byte {
	object, err := newTestCodec(t, DefaultSparseDataLakeConfig()).Serialize(value)
	require.NoError(t, err)
	return object
}

// testCompressionConfig returns the default configuration, writing values compressed with compression.
func testCompressionConfig(compression CompressionSchema) SparseDataLakeConfig {
	config := DefaultSparseDataLakeConfig()
	config.Compression = compression
	return config
}

// newTestPool returns a pool that is closed when the test ends.
func newTestPool(t *testing.T) threading.Pool {
	pool := threading.NewFixedPool("test", 2, 2)
	t.Cleanup(pool.Close)
	return pool
}

// noPool returns the pool argument that has a store run a pool of its own.
func noPool() utils.Option[threading.Pool] {
	return utils.None[threading.Pool]()
}

// testValues returns values of interesting sizes and content: empty, short, compressible and spanning several zstd
// blocks, and incompressible.
func testValues() [][]byte {
	incompressible := make([]byte, 3<<20+17) // 3 MiB + 17 B
	rand.New(rand.NewSource(1)).Read(incompressible)
	return [][]byte{
		nil,
		{},
		[]byte("value"),
		bytes.Repeat([]byte("snapshot"), 1<<10), // 8 KiB
		bytes.Repeat([]byte("compressible block data "), 200_000),
		incompressible,
	}
}

// readTestDataObjectStream returns the value read through a get stream over object.
func readTestDataObjectStream(object []byte, config SparseDataLakeConfig) ([]byte, error) {
	stream, err := openDataObjectGetStream(io.NopCloser(bytes.NewReader(object)), config)
	if err != nil {
		return nil, fmt.Errorf("open: %w", err)
	}
	defer func() { _ = stream.Close() }()
	value, err := io.ReadAll(stream)
	if err != nil {
		return nil, fmt.Errorf("read: %w", err)
	}
	return value, nil
}

func TestDataObjectRoundTrip(t *testing.T) {
	for _, compression := range testCompressions {
		config := testCompressionConfig(compression)
		codec := newTestCodec(t, config)
		for _, value := range testValues() {
			object, err := codec.Serialize(value)
			require.NoError(t, err)
			require.Equal(t, testDataObjectHeader(CurrentDataSerializationSchema, compression),
				object[:DataObjectHeaderSize])

			deserialized, err := codec.Deserialize(object)
			require.NoError(t, err)
			require.Equal(t, len(value), len(deserialized))
			require.True(t, bytes.Equal(value, deserialized))

			streamed, err := readTestDataObjectStream(object, config)
			require.NoError(t, err)
			require.True(t, bytes.Equal(value, streamed))
		}
	}
}

func TestDataObjectCompressesCompressibleValues(t *testing.T) {
	value := bytes.Repeat([]byte("compressible block data "), 200_000)
	object, err := newTestCodec(t, testCompressionConfig(CompressionZstd)).Serialize(value)
	require.NoError(t, err)
	require.Less(t, len(object), len(value)/10)
}

func TestDataObjectIsReadWhateverCompressionTheReaderWrites(t *testing.T) {
	value := bytes.Repeat([]byte("snapshot"), 1<<10) // 8 KiB
	for _, writerCompression := range testCompressions {
		object, err := newTestCodec(t, testCompressionConfig(writerCompression)).Serialize(value)
		require.NoError(t, err)
		for _, readerCompression := range testCompressions {
			readerConfig := testCompressionConfig(readerCompression)
			deserialized, err := newTestCodec(t, readerConfig).Deserialize(object)
			require.NoError(t, err)
			require.Equal(t, value, deserialized)
			streamed, err := readTestDataObjectStream(object, readerConfig)
			require.NoError(t, err)
			require.Equal(t, value, streamed)
		}
	}
}

func TestDataObjectRejectsUnsupportedSerializationSchema(t *testing.T) {
	object := append(testDataObjectHeader(CurrentDataSerializationSchema+1, CompressionNone), []byte("value")...)
	_, err := newTestCodec(t, DefaultSparseDataLakeConfig()).Deserialize(object)
	require.ErrorContains(t, err, "unsupported data serialization schema 2")
	_, err = readDataObjectHeader(bytes.NewReader(object))
	require.ErrorContains(t, err, "unsupported data serialization schema 2")
}

func TestDataObjectRejectsUnsupportedCompression(t *testing.T) {
	object := append(testDataObjectHeader(CurrentDataSerializationSchema, 2), []byte("value")...)
	_, err := newTestCodec(t, DefaultSparseDataLakeConfig()).Deserialize(object)
	require.ErrorContains(t, err, "unsupported compression schema 2")
	_, err = readDataObjectHeader(bytes.NewReader(object))
	require.ErrorContains(t, err, "unsupported compression schema 2")
}

func TestDataObjectRejectsTruncatedHeader(t *testing.T) {
	codec := newTestCodec(t, DefaultSparseDataLakeConfig())
	for length := 0; length < DataObjectHeaderSize; length++ {
		object := testDataObject(t, nil)[:length]
		_, err := codec.Deserialize(object)
		require.ErrorContains(t, err, "read data object header", length)
		_, err = readDataObjectHeader(bytes.NewReader(object))
		require.ErrorContains(t, err, "read data object header", length)
	}
}

func TestDataObjectRejectsValuesAboveTheLimit(t *testing.T) {
	value := bytes.Repeat([]byte("snapshot"), 1<<10) // 8 KiB
	for _, compression := range testCompressions {
		config := testCompressionConfig(compression)
		config.MaxValueSize = 0
		object, err := newTestCodec(t, config).Serialize(value)
		require.NoError(t, err)

		config.MaxValueSize = uint64(len(value))
		_, err = newTestCodec(t, config).Deserialize(object)
		require.NoError(t, err, compression)
		_, err = readTestDataObjectStream(object, config)
		require.NoError(t, err, compression)

		config.MaxValueSize = uint64(len(value)) - 1
		_, err = newTestCodec(t, config).Deserialize(object)
		require.ErrorContains(t, err, "larger than the limit", compression)
		_, err = readTestDataObjectStream(object, config)
		require.ErrorContains(t, err, "larger than the limit", compression)
	}
}

func TestDataObjectRejectsWindowsAboveTheDecoderLimit(t *testing.T) {
	value := bytes.Repeat([]byte("snapshot"), 12<<20/8) // 12 MiB
	writerConfig := testCompressionConfig(CompressionZstd)
	writerConfig.Zstd.WindowSize = 16 << 20           // 16 MiB
	writerConfig.Zstd.MaxDecoderWindowSize = 16 << 20 // 16 MiB
	object, err := newTestCodec(t, writerConfig).Serialize(value)
	require.NoError(t, err)
	deserialized, err := newTestCodec(t, writerConfig).Deserialize(object)
	require.NoError(t, err)
	require.Equal(t, value, deserialized)

	readerConfig := testCompressionConfig(CompressionZstd)
	require.Less(t, readerConfig.Zstd.MaxDecoderWindowSize, len(value))
	// zstd reports the window as too large on the whole-value path, and as a size beyond its limit on the stream
	// path.
	_, err = newTestCodec(t, readerConfig).Deserialize(object)
	require.ErrorContains(t, err, "exceed")
	_, err = readTestDataObjectStream(object, readerConfig)
	require.ErrorContains(t, err, "exceed")
}

func TestDataObjectGetStreamLimitsStoredBytes(t *testing.T) {
	config := testCompressionConfig(CompressionZstd)
	config.MaxValueSize = 4 << 10 // 4 KiB
	// A zstd stream of nothing but skippable frames holds no value bytes, however long it is.
	object := testDataObjectHeader(CurrentDataSerializationSchema, CompressionZstd)
	padding := make([]byte, 1<<10) // 1 KiB
	for range 8 {
		object = append(object, 0x50, 0x2a, 0x4d, 0x18)
		object = binary.LittleEndian.AppendUint32(object, uint32(len(padding)))
		object = append(object, padding...)
	}
	require.Greater(t, uint64(len(object)), DataObjectHeaderSize+maxStoredValueSize(config.MaxValueSize))

	_, err := readTestDataObjectStream(object, config)
	require.ErrorContains(t, err, "stored value is larger than the limit")

	config.MaxValueSize = 0
	value, err := readTestDataObjectStream(object, config)
	require.NoError(t, err)
	require.Empty(t, value)
}

func TestMaxStoredValueSizeBoundsTheObjectsThisPackageWrites(t *testing.T) {
	random := rand.New(rand.NewSource(2))
	sizes := []int{1, zstd.MinWindowSize - 1, zstd.MinWindowSize, zstd.MinWindowSize + 1, 3*zstd.MinWindowSize + 17,
		1<<20 + 3, 5<<20 + 7} // 1 MiB + 3 B, 5 MiB + 7 B
	for _, windowSize := range []int{zstd.MinWindowSize, DefaultZstdConfig().WindowSize} {
		config := testCompressionConfig(CompressionZstd)
		config.Zstd.WindowSize = windowSize
		codec := newTestCodec(t, config)
		for _, size := range sizes {
			value := make([]byte, size)
			random.Read(value)
			object, err := codec.Serialize(value)
			require.NoError(t, err)
			limit := DataObjectHeaderSize + maxStoredValueSize(uint64(size))
			require.LessOrEqual(t, uint64(len(object)), limit,
				"window size %d, value size %d", windowSize, size)

			stream, err := newDataObjectPutStream(newTestStream(value), config)
			require.NoError(t, err)
			streamed, err := io.ReadAll(stream)
			require.NoError(t, err)
			require.LessOrEqual(t, uint64(len(streamed)), limit,
				"streamed, window size %d, value size %d", windowSize, size)
		}
	}
}

func TestMaxStoredValueSizeMeansNoLimitForNoLimit(t *testing.T) {
	require.Equal(t, uint64(0), maxStoredValueSize(0))
}

func TestSizeLimitedReaderStopsAtTheLimit(t *testing.T) {
	data := []byte("0123456789")

	read, err := io.ReadAll(limitSize(bytes.NewReader(data), uint64(len(data)), "data"))
	require.NoError(t, err)
	require.Equal(t, data, read)

	reader := limitSize(bytes.NewReader(data), uint64(len(data))-1, "data")
	buffer := make([]byte, 64)
	n, err := reader.Read(buffer)
	require.ErrorContains(t, err, "data is larger than the limit of 9 bytes")
	require.Equal(t, data[:len(data)-1], buffer[:n])

	unlimited := bytes.NewReader(data)
	require.Same(t, unlimited, limitSize(unlimited, 0, "data"))
}
