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

	"github.com/sei-protocol/sei-chain/sei-db/db_engine/seqlake/lakecommon"
)

// testCompressions lists every compression schema a store can write.
var testCompressions = []lakecommon.CompressionSchema{lakecommon.CompressionNone, lakecommon.CompressionZstd}

// testValueFileHeader returns a value file header with the given serialization and compression schemas.
func testValueFileHeader(schema DataSerializationSchema, compression lakecommon.CompressionSchema) []byte {
	header := make([]byte, ValueFileHeaderSize)
	binary.BigEndian.PutUint32(header[0:4], uint32(schema))
	binary.BigEndian.PutUint32(header[4:8], uint32(compression))
	return header
}

// testCodec writes and reads value files through the streams a store writes and reads them with.
type testCodec struct {
	// The configuration of the store whose streams are used.
	config SparseDataLakeConfig
}

// newTestCodec returns a codec using the streams of a store with config.
func newTestCodec(_ *testing.T, config SparseDataLakeConfig) *testCodec {
	return &testCodec{config: config}
}

// Serialize returns the value file holding value.
func (c *testCodec) Serialize(value []byte) ([]byte, error) {
	stream, err := newValueFilePutStream(newTestStream(value), c.config)
	if err != nil {
		return nil, fmt.Errorf("open: %w", err)
	}
	file, err := io.ReadAll(stream)
	if err != nil {
		return nil, fmt.Errorf("read: %w", err)
	}
	return file, nil
}

// Deserialize returns the value the provided value file holds.
func (c *testCodec) Deserialize(file []byte) ([]byte, error) {
	return readTestValueFileStream(file, c.config)
}

// testValueFile returns the value file holding value, as a store with the default configuration writes it.
func testValueFile(t *testing.T, value []byte) []byte {
	file, err := newTestCodec(t, DefaultSparseDataLakeConfig()).Serialize(value)
	require.NoError(t, err)
	return file
}

// testCompressionConfig returns the default configuration, writing values compressed with compression.
func testCompressionConfig(compression lakecommon.CompressionSchema) SparseDataLakeConfig {
	config := DefaultSparseDataLakeConfig()
	config.Compression = compression
	return config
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

// readTestValueFileStream returns the value read through a get stream over value file.
func readTestValueFileStream(file []byte, config SparseDataLakeConfig) ([]byte, error) {
	stream, err := openValueFileGetStream(io.NopCloser(bytes.NewReader(file)), config)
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

func TestValueFileRoundTrip(t *testing.T) {
	for _, compression := range testCompressions {
		config := testCompressionConfig(compression)
		codec := newTestCodec(t, config)
		for _, value := range testValues() {
			file, err := codec.Serialize(value)
			require.NoError(t, err)
			require.Equal(t, testValueFileHeader(CurrentDataSerializationSchema, compression),
				file[:ValueFileHeaderSize])

			deserialized, err := codec.Deserialize(file)
			require.NoError(t, err)
			require.Equal(t, len(value), len(deserialized))
			require.True(t, bytes.Equal(value, deserialized))

			streamed, err := readTestValueFileStream(file, config)
			require.NoError(t, err)
			require.True(t, bytes.Equal(value, streamed))
		}
	}
}

func TestValueFileCompressesCompressibleValues(t *testing.T) {
	value := bytes.Repeat([]byte("compressible block data "), 200_000)
	file, err := newTestCodec(t, testCompressionConfig(lakecommon.CompressionZstd)).Serialize(value)
	require.NoError(t, err)
	require.Less(t, len(file), len(value)/10)
}

func TestValueFileIsReadWhateverCompressionTheReaderWrites(t *testing.T) {
	value := bytes.Repeat([]byte("snapshot"), 1<<10) // 8 KiB
	for _, writerCompression := range testCompressions {
		file, err := newTestCodec(t, testCompressionConfig(writerCompression)).Serialize(value)
		require.NoError(t, err)
		for _, readerCompression := range testCompressions {
			readerConfig := testCompressionConfig(readerCompression)
			deserialized, err := newTestCodec(t, readerConfig).Deserialize(file)
			require.NoError(t, err)
			require.Equal(t, value, deserialized)
			streamed, err := readTestValueFileStream(file, readerConfig)
			require.NoError(t, err)
			require.Equal(t, value, streamed)
		}
	}
}

func TestValueFileRejectsUnsupportedSerializationSchema(t *testing.T) {
	header := testValueFileHeader(CurrentDataSerializationSchema+1, lakecommon.CompressionNone)
	file := append(header, []byte("value")...)
	_, err := newTestCodec(t, DefaultSparseDataLakeConfig()).Deserialize(file)
	require.ErrorContains(t, err, "unsupported data serialization schema 2")
	_, err = readValueFileHeader(bytes.NewReader(file))
	require.ErrorContains(t, err, "unsupported data serialization schema 2")
}

func TestValueFileRejectsUnsupportedCompression(t *testing.T) {
	file := append(testValueFileHeader(CurrentDataSerializationSchema, 2), []byte("value")...)
	_, err := newTestCodec(t, DefaultSparseDataLakeConfig()).Deserialize(file)
	require.ErrorContains(t, err, "unsupported compression schema 2")
	_, err = readValueFileHeader(bytes.NewReader(file))
	require.ErrorContains(t, err, "unsupported compression schema 2")
}

func TestValueFileRejectsTruncatedHeader(t *testing.T) {
	codec := newTestCodec(t, DefaultSparseDataLakeConfig())
	for length := 0; length < ValueFileHeaderSize; length++ {
		file := testValueFile(t, nil)[:length]
		_, err := codec.Deserialize(file)
		require.ErrorContains(t, err, "read value file header", length)
		_, err = readValueFileHeader(bytes.NewReader(file))
		require.ErrorContains(t, err, "read value file header", length)
	}
}

func TestValueFileRejectsValuesAboveTheLimit(t *testing.T) {
	value := bytes.Repeat([]byte("snapshot"), 1<<10) // 8 KiB
	for _, compression := range testCompressions {
		config := testCompressionConfig(compression)
		config.MaxValueSize = 0
		file, err := newTestCodec(t, config).Serialize(value)
		require.NoError(t, err)

		config.MaxValueSize = uint64(len(value))
		_, err = newTestCodec(t, config).Deserialize(file)
		require.NoError(t, err, compression)
		_, err = readTestValueFileStream(file, config)
		require.NoError(t, err, compression)

		config.MaxValueSize = uint64(len(value)) - 1
		_, err = newTestCodec(t, config).Deserialize(file)
		require.ErrorContains(t, err, "larger than the limit", compression)
		_, err = readTestValueFileStream(file, config)
		require.ErrorContains(t, err, "larger than the limit", compression)
	}
}

func TestValueFileRejectsWindowsAboveTheDecoderLimit(t *testing.T) {
	value := bytes.Repeat([]byte("snapshot"), 12<<20/8) // 12 MiB
	writerConfig := testCompressionConfig(lakecommon.CompressionZstd)
	writerConfig.Zstd.WindowSize = 16 << 20           // 16 MiB
	writerConfig.Zstd.MaxDecoderWindowSize = 16 << 20 // 16 MiB
	file, err := newTestCodec(t, writerConfig).Serialize(value)
	require.NoError(t, err)
	deserialized, err := newTestCodec(t, writerConfig).Deserialize(file)
	require.NoError(t, err)
	require.Equal(t, value, deserialized)

	readerConfig := testCompressionConfig(lakecommon.CompressionZstd)
	require.Less(t, readerConfig.Zstd.MaxDecoderWindowSize, len(value))
	// zstd reports the window as too large on the whole-value path, and as a size beyond its limit on the stream
	// path.
	_, err = newTestCodec(t, readerConfig).Deserialize(file)
	require.ErrorContains(t, err, "exceed")
	_, err = readTestValueFileStream(file, readerConfig)
	require.ErrorContains(t, err, "exceed")
}

func TestValueFileGetStreamLimitsStoredBytes(t *testing.T) {
	config := testCompressionConfig(lakecommon.CompressionZstd)
	config.MaxValueSize = 4 << 10 // 4 KiB
	// A zstd stream of nothing but skippable frames holds no value bytes, however long it is.
	file := testValueFileHeader(CurrentDataSerializationSchema, lakecommon.CompressionZstd)
	padding := make([]byte, 1<<10) // 1 KiB
	for range 8 {
		file = append(file, 0x50, 0x2a, 0x4d, 0x18)
		file = binary.LittleEndian.AppendUint32(file, uint32(len(padding)))
		file = append(file, padding...)
	}
	require.Greater(t, uint64(len(file)), ValueFileHeaderSize+lakecommon.MaxStoredValueSize(config.MaxValueSize))

	_, err := readTestValueFileStream(file, config)
	require.ErrorContains(t, err, "stored value is larger than the limit")

	config.MaxValueSize = 0
	value, err := readTestValueFileStream(file, config)
	require.NoError(t, err)
	require.Empty(t, value)
}

func TestMaxStoredValueSizeBoundsTheValueFilesThisPackageWrites(t *testing.T) {
	random := rand.New(rand.NewSource(2))
	sizes := []int{1, zstd.MinWindowSize - 1, zstd.MinWindowSize, zstd.MinWindowSize + 1, 3*zstd.MinWindowSize + 17,
		1<<20 + 3, 5<<20 + 7} // 1 MiB + 3 B, 5 MiB + 7 B
	for _, windowSize := range []int{zstd.MinWindowSize, lakecommon.DefaultZstdConfig().WindowSize} {
		config := testCompressionConfig(lakecommon.CompressionZstd)
		config.Zstd.WindowSize = windowSize
		codec := newTestCodec(t, config)
		for _, size := range sizes {
			value := make([]byte, size)
			random.Read(value)
			file, err := codec.Serialize(value)
			require.NoError(t, err)
			limit := ValueFileHeaderSize + lakecommon.MaxStoredValueSize(uint64(size))
			require.LessOrEqual(t, uint64(len(file)), limit,
				"window size %d, value size %d", windowSize, size)

			stream, err := newValueFilePutStream(newTestStream(value), config)
			require.NoError(t, err)
			streamed, err := io.ReadAll(stream)
			require.NoError(t, err)
			require.LessOrEqual(t, uint64(len(streamed)), limit,
				"streamed, window size %d, value size %d", windowSize, size)
		}
	}
}

func TestMaxStoredValueSizeMeansNoLimitForNoLimit(t *testing.T) {
	require.Equal(t, uint64(0), lakecommon.MaxStoredValueSize(0))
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
