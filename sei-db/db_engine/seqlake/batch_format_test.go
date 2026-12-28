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
	header := batchHeader{compression: config.Compression}
	result := lakecommon.NewWriteResult(batch.End())
	writer := openBatchFileWriter(context.Background(), storeBucket, batch, header, result)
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

// decodeTestValue returns the value at the provided position of a batch file, found through the
// batch file's index.
func decodeTestValue(
	decoder *zstd.Decoder,
	config DataLakeConfig,
	file []byte,
	// The number of keys in the batch file's batch.
	keyCount uint64,
	position uint64,
) ([]byte, error) {
	header, err := parseBatchHeader(file[:batchHeaderSize])
	if err != nil {
		return nil, fmt.Errorf("parse header: %w", err)
	}
	size := uint64(len(file))
	offset, length, err := locateIndexEntries(size, keyCount, position)
	if err != nil {
		return nil, fmt.Errorf("locate entries: %w", err)
	}
	start, end, err := parseValueBounds(file[offset:offset+length], size, keyCount, position)
	if err != nil {
		return nil, fmt.Errorf("parse entries: %w", err)
	}
	stored, err := parseValue(file[start:end], lakecommon.MaxStoredValueSize(config.MaxValueSize))
	if err != nil {
		return nil, fmt.Errorf("parse value: %w", err)
	}
	value, err := decompressValue(decoder, header.compression, stored)
	if err != nil {
		return nil, fmt.Errorf("decompress: %w", err)
	}
	return value, nil
}

// decodeTestValues returns the values of the first count values of the batch file of a batch of keyCount keys, read in
// order from its first value, and checks that the batch file's index follows them, zero past the last value.
func decodeTestValues(t *testing.T, decoder *zstd.Decoder, file []byte, keyCount uint64, count int) [][]byte {
	header, err := parseBatchHeader(file[:batchHeaderSize])
	require.NoError(t, err)
	var values [][]byte
	offset := uint64(batchHeaderSize)
	for range count {
		length := binary.BigEndian.Uint64(file[offset : offset+lengthPrefixSize])
		offset += lengthPrefixSize
		value, err := decompressValue(decoder, header.compression, file[offset:offset+length])
		require.NoError(t, err)
		values = append(values, value)
		offset += length
	}
	require.Equal(t, uint64(len(file))-offset, keyCount*indexEntrySize, "the index follows the values")
	for position := uint64(count); position < keyCount; position++ {
		entry := offset + position*indexEntrySize
		require.Zero(t, binary.BigEndian.Uint64(file[entry:entry+indexEntrySize]),
			"the entry of key %d", position)
	}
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
	partial.partialBatchLength = 100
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
			var indexed [][]byte
			for position := range count {
				value, err := decodeTestValue(decoder, config, file, keyCount, uint64(position))
				require.NoError(t, err, description)
				indexed = append(indexed, value)
			}
			requireSameValues(t, values[:count], indexed, description+", read through the index")
			if count < len(values) {
				_, err := decodeTestValue(decoder, config, file, keyCount, uint64(count))
				require.ErrorContains(t, err, "holds no value", description+", past the last value")
			}
			requireSameValues(t, values[:count], decodeTestValues(t, decoder, file, keyCount, count),
				description+", read in order")
		}
	}
}

func TestBatchFileHeaderRoundTrips(t *testing.T) {
	for _, header := range []batchHeader{
		{nonce: 0, compression: lakecommon.CompressionNone},
		{nonce: 7, compression: lakecommon.CompressionZstd},
		{nonce: math.MaxUint32, compression: lakecommon.CompressionZstd},
	} {
		data := serializeBatchHeader(header)
		require.Len(t, data, batchHeaderSize)
		parsed, err := parseBatchHeader(data)
		require.NoError(t, err)
		require.Equal(t, header, parsed)
	}

	data := serializeBatchHeader(batchHeader{nonce: 1, compression: lakecommon.CompressionZstd})
	binary.BigEndian.PutUint32(data[0:4], batchFormatVersion+1)
	_, err := parseBatchHeader(data)
	require.ErrorContains(t, err, "unsupported batch file version")
	data = serializeBatchHeader(batchHeader{nonce: 1, compression: lakecommon.CompressionZstd})
	binary.BigEndian.PutUint32(data[8:12], 99)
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

func TestBatchFileIndexRejectsCorruption(t *testing.T) {
	config := newTestConfig(t)
	file := encodeTestBatch(t, config, 3, [][]byte{[]byte("a"), []byte("bb"), []byte("ccc")})
	size := uint64(len(file))

	_, _, err := locateIndexEntries(batchHeaderSize+2*indexEntrySize, 3, 0)
	require.ErrorContains(t, err, "too few to hold the header and an index")
	_, _, err = locateIndexEntries(batchHeaderSize-1, 1, 0)
	require.ErrorContains(t, err, "too few to hold the header and an index")

	offset, length, err := locateIndexEntries(size, 3, 1)
	require.NoError(t, err)
	start, end, err := parseValueBounds(file[offset:offset+length], size, 3, 1)
	require.NoError(t, err)
	entries := file[offset : offset+length]
	_, _, err = parseValueBounds(withIndexEntry(entries, 1, start), size, 3, 1)
	require.ErrorContains(t, err, "do not fit", "a value too short to hold its stored length")
	_, _, err = parseValueBounds(withIndexEntry(entries, 1, size), size, 3, 1)
	require.ErrorContains(t, err, "do not fit", "a value overlapping the index")
	_, _, err = parseValueBounds(withIndexEntry(entries, 0, 1), size, 3, 1)
	require.ErrorContains(t, err, "do not fit", "a value overlapping the header")
	_, _, err = parseValueBounds(withIndexEntry(entries, 0, end+1), size, 3, 1)
	require.ErrorContains(t, err, "do not fit", "a value ending before it starts")
	_, _, err = parseValueBounds(withIndexEntry(entries, 1, 0), size, 3, 1)
	require.ErrorContains(t, err, "holds no value", "a key with no value")

	lengthAndValue := slices.Clone(file[start:end])
	stored, err := parseValue(lengthAndValue, lakecommon.MaxStoredValueSize(config.MaxValueSize))
	require.NoError(t, err)
	_, err = parseValue(lengthAndValue, uint64(len(stored))-1)
	require.ErrorContains(t, err, "larger than the limit")
	_, err = parseValue(lengthAndValue[:lengthPrefixSize-1], 0)
	require.ErrorContains(t, err, "too few to hold a value's stored length")
	binary.BigEndian.PutUint64(lengthAndValue, uint64(len(stored))+1)
	_, err = parseValue(lengthAndValue, 0)
	require.ErrorContains(t, err, "but the index gives it")
}

// withIndexEntry returns a copy of the provided index entries with the entry at the provided position replaced.
func withIndexEntry(entries []byte, entry int, value uint64) []byte {
	replaced := slices.Clone(entries)
	binary.BigEndian.PutUint64(replaced[entry*indexEntrySize:], value)
	return replaced
}
