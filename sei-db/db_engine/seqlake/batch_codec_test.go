package seqlake

import (
	"bytes"
	"context"
	"encoding/binary"
	"fmt"
	"math"
	"math/rand"
	"slices"
	"sort"
	"strings"
	"testing"

	"github.com/klauspost/compress/zstd"
	"github.com/stretchr/testify/require"
	"gocloud.dev/blob/memblob"

	"github.com/sei-protocol/sei-chain/sei-db/db_engine/seqlake/lakecommon"
)

// newTestDecoder returns the zstd decoder of a store with config.
func newTestDecoder(t *testing.T, config DataLakeConfig) *zstd.Decoder {
	decoder, err := zstd.NewReader(nil, config.Zstd.DecoderOptions(config.MaxValueSize)...)
	require.NoError(t, err)
	return decoder
}

// encodeTestBatch returns the batch file of a batch of keyCount keys holding values for its first keys, as a store with
// config writes it.
func encodeTestBatch(t *testing.T, config DataLakeConfig, keyCount uint64, values [][]byte) []byte {
	bucket := memblob.OpenBucket(nil)
	t.Cleanup(func() { require.NoError(t, bucket.Close()) })
	storeBucket := newStoreBucket(bucket, "store")
	batch := BatchDescriptor{First: 0, Last: keyCount - 1}
	size := writeTestBatchFileWithValues(t, config, storeBucket, batch, values)
	file, err := bucket.ReadAll(context.Background(), storeBucket.batchFileKey(batch))
	require.NoError(t, err)
	require.Equal(t, uint64(len(file)), size)
	return file
}

// writeTestBatchFileWithValues writes the batch file of batch, holding values, into storeBucket as a store with config
// writes it, and returns the batch file's size.
func writeTestBatchFileWithValues(
	t *testing.T,
	config DataLakeConfig,
	storeBucket *storeBucket,
	batch BatchDescriptor,
	values [][]byte,
) uint64 {
	compressor, err := zstd.NewWriter(nil, config.Zstd.EncoderOptions()...)
	require.NoError(t, err)
	result := lakecommon.NewWriteResult(batch.End())
	writer := openBatchFileWriter(context.Background(), storeBucket, batch, config.Compression, result)
	for _, value := range values {
		stored := value
		if config.Compression == lakecommon.CompressionZstd {
			stored = compressor.EncodeAll(value, nil)
		}
		writer.WriteNextValue(stored)
	}
	size, err := writer.Close()
	require.NoError(t, err)
	return size
}

// decodeTestValues returns the first count values of a batch file, read in order, and checks that the last of them
// ends the batch file.
func decodeTestValues(t *testing.T, decoder *zstd.Decoder, file []byte, count int) [][]byte {
	compression, err := parseBatchHeader(file[:batchHeaderSize])
	require.NoError(t, err)
	var values [][]byte
	offset := uint64(batchHeaderSize)
	for range count {
		length := binary.BigEndian.Uint64(file[offset : offset+lengthPrefixSize])
		offset += lengthPrefixSize
		value, err := decompressValue(decoder, compression, file[offset:offset+length], 0)
		require.NoError(t, err)
		values = append(values, value)
		offset += length
	}
	require.Equal(t, uint64(len(file)), offset, "the last value ends the batch file")
	return values
}

// requireSameValues checks that two lists of values hold equal bytes, treating nil and empty values as equal.
func requireSameValues(t *testing.T, expected [][]byte, actual [][]byte, description string) {
	require.Len(t, actual, len(expected), description)
	for i := range expected {
		require.True(t, bytes.Equal(expected[i], actual[i]), "%s, value %d", description, i)
	}
}

func TestBatchFileNames(t *testing.T) {
	single := BatchDescriptor{First: 7, Last: 7}
	require.Equal(t, "00000000000000000007", single.FileName())
	ranged := BatchDescriptor{First: 100, Last: 199}
	require.Equal(t, "00000000000000000100-00000000000000000199", ranged.FileName())
	require.Equal(t, uint64(100), ranged.Len())
	require.Equal(t, uint64(200), ranged.End())

	for _, batch := range []BatchDescriptor{single, ranged, {First: 0, Last: math.MaxUint64 - 1}} {
		parsed, err := parseBatchFileName(batch.FileName())
		require.NoError(t, err)
		require.Equal(t, batch, parsed)
	}
	malformed := []string{"", "7", "metadata", "00000000000000000009-00000000000000000003",
		"00000000000000000009-00000000000000000009", "00000000000000000001-", "0000000000000000000x"}
	for _, name := range malformed {
		_, err := parseBatchFileName(name)
		require.Error(t, err, name)
	}
}

func TestPrefixesAtOrAboveCoverExactlyTheNamesAtOrAbove(t *testing.T) {
	random := rand.New(rand.NewSource(1))
	var names []string
	for range 2000 {
		first := uint64(random.Int63n(100_000))
		if random.Intn(2) == 0 {
			names = append(names, BatchDescriptor{First: first, Last: first}.FileName())
		} else {
			last := first + uint64(random.Intn(50)) + 1
			names = append(names, BatchDescriptor{First: first, Last: last}.FileName())
		}
	}
	names = append(names, BatchDescriptor{First: math.MaxUint64 - 1, Last: math.MaxUint64 - 1}.FileName())
	sort.Strings(names)

	for _, key := range []uint64{0, 1, 9, 10, 4567, 49_999, 99_999, 100_000, math.MaxUint64 - 1} {
		var expected []string
		for _, name := range names {
			batch, err := parseBatchFileName(name)
			require.NoError(t, err)
			if batch.First >= key {
				expected = append(expected, name)
			}
		}
		var listed []string
		for _, prefix := range prefixesAtOrAbove(key) {
			for _, name := range names {
				if strings.HasPrefix(name, prefix) {
					listed = append(listed, name)
				}
			}
		}
		require.Equal(t, expected, listed, "key %d", key)
	}
}

func TestBatchHistory(t *testing.T) {
	history := newBatchHistory(nil).WithBatchSizeFrom(10, 4).WithBatchSizeFrom(18, 3)
	batch, ok := history.BatchOf(9)
	require.False(t, ok)
	require.Equal(t, BatchDescriptor{}, batch)
	for key, expected := range map[uint64]BatchDescriptor{
		10: {First: 10, Last: 13},
		13: {First: 10, Last: 13},
		17: {First: 14, Last: 17},
		18: {First: 18, Last: 20},
		22: {First: 21, Last: 23},
	} {
		batch, ok := history.BatchOf(key)
		require.True(t, ok)
		require.Equal(t, expected, batch, "key %d", key)
	}
	size, ok := history.LastBatchSize()
	require.True(t, ok)
	require.Equal(t, uint64(3), size)

	replaced := history.WithBatchSizeFrom(18, 5)
	require.Equal(t, []BatchSizeChange{{start: 10, batchSize: 4}, {start: 18, batchSize: 5}}, replaced.Changes())
	require.Equal(t, []BatchSizeChange{{start: 10, batchSize: 4}, {start: 18, batchSize: 3}}, history.Changes(),
		"a derived history leaves the original alone")

	require.Equal(t, []BatchSizeChange{{start: 10, batchSize: 4}}, history.TrimmedTo(0, 18).Changes(),
		"a change starting at or above the end of the range is dropped")
	require.Equal(t, history.Changes(), history.TrimmedTo(17, 21).Changes())
	require.Equal(t, []BatchSizeChange{{start: 18, batchSize: 3}}, history.TrimmedTo(18, 21).Changes(),
		"a change covering no key of the range is dropped")
	require.NoError(t, validateBatchSizeChanges(history.Changes()))
	require.Error(t, validateBatchSizeChanges(
		[]BatchSizeChange{{start: 5, batchSize: 1}, {start: 5, batchSize: 2}}))
	require.Error(t, validateBatchSizeChanges([]BatchSizeChange{{start: 5, batchSize: 0}}))
}

func TestStoreMetadataRoundTrips(t *testing.T) {
	metadata := storeMetadata{
		sequenceNumber:             9,
		scheduledDeletionWatermark: 12,
		deletionWatermark:          10,
		durableWatermark:           24,
		history: newBatchHistory(
			[]BatchSizeChange{{start: 10, batchSize: 4}, {start: 18, batchSize: 3}}),
	}
	parsed, err := deserializeStoreMetadata(metadata.Serialize())
	require.NoError(t, err)
	require.Equal(t, metadata, parsed)
	require.True(t, metadata.SameContent(parsed))
	parsed.sequenceNumber++
	require.True(t, metadata.SameContent(parsed), "the sequence number is not content")

	partial := metadata
	partial.durableWatermark = 23
	partial.partialBatchFileSize = 100
	parsed, err = deserializeStoreMetadata(partial.Serialize())
	require.NoError(t, err)
	require.Equal(t, partial, parsed)
	require.False(t, metadata.SameContent(partial))
}

func TestStoreMetadataRejectsBadData(t *testing.T) {
	metadata := storeMetadata{
		sequenceNumber:             1,
		scheduledDeletionWatermark: 4,
		deletionWatermark:          4,
		durableWatermark:           8,
		history:                    newBatchHistory([]BatchSizeChange{{start: 4, batchSize: 4}}),
	}
	data := metadata.Serialize()
	corrupt := func(mutate func([]byte)) []byte {
		changed := slices.Clone(data)
		mutate(changed)
		return changed
	}
	bad := map[string][]byte{
		"truncated":           data[:len(data)-1],
		"too short":           data[:6],
		"version":             corrupt(func(d []byte) { d[3] = 9 }),
		"sparse store kind":   corrupt(func(d []byte) { d[7] = 2 }),
		"sequence number 0":   corrupt(func(d []byte) { binary.BigEndian.PutUint64(d[8:16], 0) }),
		"deletion above sdw":  corrupt(func(d []byte) { binary.BigEndian.PutUint64(d[24:32], 5) }),
		"entry count":         corrupt(func(d []byte) { binary.BigEndian.PutUint32(d[48:52], 2) }),
		"zero batch size":     corrupt(func(d []byte) { binary.BigEndian.PutUint64(d[60:68], 0) }),
		"partial at a batch":  corrupt(func(d []byte) { binary.BigEndian.PutUint64(d[40:48], 50) }),
		"mid batch, no part":  corrupt(func(d []byte) { binary.BigEndian.PutUint64(d[32:40], 6) }),
		"trailing history":    append(slices.Clone(data), 1),
		"unordered histories": nil,
	}
	unordered := metadata
	unordered.history = newBatchHistory([]BatchSizeChange{{start: 4, batchSize: 4}, {start: 4, batchSize: 2}})
	bad["unordered histories"] = unordered.Serialize()
	for name, data := range bad {
		_, err := deserializeStoreMetadata(data)
		require.Error(t, err, name)
	}
	_, err := deserializeStoreMetadata(bad["sparse store kind"])
	require.ErrorContains(t, err, "not of a sequential store")
}

func TestBatchFileRoundTrips(t *testing.T) {
	random := rand.New(rand.NewSource(2))
	incompressible := make([]byte, 300)
	random.Read(incompressible)
	values := [][]byte{nil, []byte("a"), bytes.Repeat([]byte("block "), 40), incompressible, {}, []byte("last")}
	compressions := []lakecommon.CompressionSchema{lakecommon.CompressionNone, lakecommon.CompressionZstd}
	for _, compression := range compressions {
		config := newTestConfig(t)
		config.Compression = compression
		decoder := newTestDecoder(t, config)
		keyCount := uint64(len(values))
		// Each prefix of the values is the batch file of a partial batch.
		for count := 1; count <= len(values); count++ {
			description := fmt.Sprintf("compression %d, %d values", compression, count)
			file := encodeTestBatch(t, config, keyCount, values[:count])
			requireSameValues(t, values[:count], decodeTestValues(t, decoder, file, count), description)
		}
	}
}

func TestBatchFileHeaderRoundTrips(t *testing.T) {
	compressions := []lakecommon.CompressionSchema{lakecommon.CompressionNone, lakecommon.CompressionZstd}
	for _, compression := range compressions {
		data := serializeBatchHeader(compression)
		require.Len(t, data, batchHeaderSize)
		parsed, err := parseBatchHeader(data)
		require.NoError(t, err)
		require.Equal(t, compression, parsed)
	}

	data := serializeBatchHeader(lakecommon.CompressionZstd)
	binary.BigEndian.PutUint32(data[0:4], batchFormatVersion+1)
	_, err := parseBatchHeader(data)
	require.ErrorContains(t, err, "unsupported batch file version")
	data = serializeBatchHeader(lakecommon.CompressionZstd)
	binary.BigEndian.PutUint32(data[4:8], 99)
	_, err = parseBatchHeader(data)
	require.ErrorContains(t, err, "invalid compression")
}

func TestBatchFileCompressesEachValue(t *testing.T) {
	config := newTestConfig(t)
	values := [][]byte{bytes.Repeat([]byte("a receipt that repeats itself "), 100)}
	compressed := encodeTestBatch(t, config, 1, values)
	config.Compression = lakecommon.CompressionNone
	uncompressed := encodeTestBatch(t, config, 1, values)
	require.Less(t, len(compressed), len(uncompressed)/4)
}

// readTestBatchFile opens a reader at startKey of a batch file of batch holding the provided bytes, and reads every
// value of the batch from there. Returns the first failure.
func readTestBatchFile(
	t *testing.T,
	config DataLakeConfig,
	batch BatchDescriptor,
	file []byte,
	startKey uint64,
) error {
	ctx := context.Background()
	bucket := memblob.OpenBucket(nil)
	t.Cleanup(func() { require.NoError(t, bucket.Close()) })
	storeBucket := newStoreBucket(bucket, "store")
	require.NoError(t, bucket.WriteAll(ctx, storeBucket.batchFileKey(batch), file, nil))
	reader, found, err := openBatchFileReader(ctx, storeBucket, config, batch, startKey)
	if err != nil {
		return err
	}
	require.True(t, found)
	defer func() { require.NoError(t, reader.Close()) }()
	for {
		_, _, ok, err := reader.Next(ctx)
		if err != nil || !ok {
			return err
		}
	}
}

func TestBatchFileReaderRejectsCorruption(t *testing.T) {
	config := newTestConfig(t)
	config.Compression = lakecommon.CompressionNone
	batch := BatchDescriptor{First: 0, Last: 2}
	values := [][]byte{[]byte("a"), bytes.Repeat([]byte("b"), 1000), []byte("ccc")}
	file := encodeTestBatch(t, config, batch.Len(), values)
	// The offset of the stored length of the value of key 1.
	secondValue := uint64(batchHeaderSize + lengthPrefixSize + 1)
	for _, startKey := range []uint64{0, 2} {
		require.NoError(t, readTestBatchFile(t, config, batch, file, startKey), "an intact batch file")

		longer := slices.Clone(file)
		binary.BigEndian.PutUint64(longer[secondValue:], uint64(len(file))-secondValue-lengthPrefixSize+1)
		err := readTestBatchFile(t, config, batch, longer, startKey)
		require.ErrorContains(t, err, "past the end of the batch file", "a value running past the end")

		limited := config
		limited.MaxValueSize = 100
		err = readTestBatchFile(t, limited, batch, file, startKey)
		require.ErrorContains(t, err, "larger than the limit", "a value larger than the limit")

		err = readTestBatchFile(t, config, batch, append(slices.Clone(file), 0), startKey)
		require.ErrorContains(t, err, "bytes after its last value", "bytes after the last value")

		err = readTestBatchFile(t, config, batch, file[:secondValue+lengthPrefixSize-1], startKey)
		require.ErrorContains(t, err, "too few to hold a value", "a batch file ending inside a stored length")
	}
}
