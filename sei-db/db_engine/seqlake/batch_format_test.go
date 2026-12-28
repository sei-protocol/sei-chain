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

// encodeTestBatch returns a batch object holding values, as a store with config writes it.
func encodeTestBatch(t *testing.T, config DataLakeConfig, values [][]byte) []byte {
	bucket := memblob.OpenBucket(nil)
	t.Cleanup(func() { require.NoError(t, bucket.Close()) })
	storeBucket := newStoreBucket(bucket, "store")
	batch := BatchDescriptor{First: 0, Last: uint64(max(len(values), 1) - 1)}
	size := writeTestBatchObject(t, config, storeBucket, batch, values)
	object, err := bucket.ReadAll(context.Background(), storeBucket.batchObjectKey(batch))
	require.NoError(t, err)
	require.Equal(t, uint64(len(object)), size)
	return object
}

// writeTestBatchObject writes the object of batch, holding values, into storeBucket as a store with config writes it,
// and returns the object's size.
func writeTestBatchObject(
	t *testing.T,
	config DataLakeConfig,
	storeBucket *storeBucket,
	batch BatchDescriptor,
	values [][]byte,
) uint64 {
	compressor, err := zstd.NewWriter(nil, config.Zstd.EncoderOptions()...)
	require.NoError(t, err)
	header := batchObjectHeader{compression: config.Compression}
	result := lakecommon.NewWriteResult(batch.End())
	writer := openBatchObjectWriter(context.Background(), storeBucket, batch, header, result)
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

// decodeTestValue returns the value of the record at the provided position of a batch object, found through the
// object's index.
func decodeTestValue(
	decoder *zstd.Decoder,
	config DataLakeConfig,
	object []byte,
	position uint64,
) ([]byte, error) {
	header, err := parseBatchObjectHeader(object[:batchObjectHeaderSize])
	if err != nil {
		return nil, fmt.Errorf("parse header: %w", err)
	}
	size := uint64(len(object))
	offset, length, err := recordBoundsRange(size, position)
	if err != nil {
		return nil, fmt.Errorf("locate entries: %w", err)
	}
	start, end, err := parseRecordBounds(object[offset:offset+length], size, position)
	if err != nil {
		return nil, fmt.Errorf("parse entries: %w", err)
	}
	stored, err := parseRecord(object[start:end], lakecommon.MaxStoredValueSize(config.MaxValueSize))
	if err != nil {
		return nil, fmt.Errorf("parse record: %w", err)
	}
	value, err := decompressValue(decoder, header.compression, stored)
	if err != nil {
		return nil, fmt.Errorf("decompress: %w", err)
	}
	return value, nil
}

// decodeTestRecords returns the values of the first count records of a batch object, read in order from its first
// record, and checks that the object's index follows them.
func decodeTestRecords(t *testing.T, decoder *zstd.Decoder, object []byte, count int) [][]byte {
	header, err := parseBatchObjectHeader(object[:batchObjectHeaderSize])
	require.NoError(t, err)
	var values [][]byte
	offset := uint64(batchObjectHeaderSize)
	for range count {
		length := binary.BigEndian.Uint64(object[offset : offset+recordLengthSize])
		offset += recordLengthSize
		value, err := decompressValue(decoder, header.compression, object[offset:offset+length])
		require.NoError(t, err)
		values = append(values, value)
		offset += length
	}
	require.Equal(t, uint64(len(object))-offset, uint64(count)*indexEntrySize, "the index follows the records")
	return values
}

// requireSameValues checks that two lists of values hold equal bytes, treating nil and empty values as equal.
func requireSameValues(t *testing.T, expected [][]byte, actual [][]byte, description string) {
	require.Len(t, actual, len(expected), description)
	for i := range expected {
		require.True(t, bytes.Equal(expected[i], actual[i]), "%s, value %d", description, i)
	}
}

func TestBatchObjectNames(t *testing.T) {
	single := BatchDescriptor{First: 7, Last: 7}
	require.Equal(t, "00000000000000000007", single.ObjectName())
	ranged := BatchDescriptor{First: 100, Last: 199}
	require.Equal(t, "00000000000000000100-00000000000000000199", ranged.ObjectName())
	require.Equal(t, uint64(100), ranged.Len())
	require.Equal(t, uint64(200), ranged.End())

	for _, batch := range []BatchDescriptor{single, ranged, {First: 0, Last: math.MaxUint64 - 1}} {
		parsed, err := parseBatchObjectName(batch.ObjectName())
		require.NoError(t, err)
		require.Equal(t, batch, parsed)
	}
	malformed := []string{"", "7", "metadata", "00000000000000000009-00000000000000000003",
		"00000000000000000009-00000000000000000009", "00000000000000000001-", "0000000000000000000x"}
	for _, name := range malformed {
		_, err := parseBatchObjectName(name)
		require.Error(t, err, name)
	}
}

func TestPrefixesAtOrAboveCoverExactlyTheNamesAtOrAbove(t *testing.T) {
	random := rand.New(rand.NewSource(1))
	var names []string
	for range 2000 {
		first := uint64(random.Int63n(100_000))
		if random.Intn(2) == 0 {
			names = append(names, BatchDescriptor{First: first, Last: first}.ObjectName())
		} else {
			last := first + uint64(random.Intn(50)) + 1
			names = append(names, BatchDescriptor{First: first, Last: last}.ObjectName())
		}
	}
	names = append(names, BatchDescriptor{First: math.MaxUint64 - 1, Last: math.MaxUint64 - 1}.ObjectName())
	sort.Strings(names)

	for _, key := range []uint64{0, 1, 9, 10, 4567, 49_999, 99_999, 100_000, math.MaxUint64 - 1} {
		var expected []string
		for _, name := range names {
			batch, err := parseBatchObjectName(name)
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

func TestBatchObjectRoundTrips(t *testing.T) {
	random := rand.New(rand.NewSource(2))
	incompressible := make([]byte, 300)
	random.Read(incompressible)
	values := [][]byte{nil, []byte("a"), bytes.Repeat([]byte("block "), 40), incompressible, {}, []byte("last")}
	compressions := []lakecommon.CompressionSchema{lakecommon.CompressionNone, lakecommon.CompressionZstd}
	for _, compression := range compressions {
		config := newTestConfig(t)
		config.Compression = compression
		decoder := newTestDecoder(t, config)
		// Each prefix of the values is the object of a partial batch.
		for count := 1; count <= len(values); count++ {
			description := fmt.Sprintf("compression %d, %d values", compression, count)
			object := encodeTestBatch(t, config, values[:count])
			var indexed [][]byte
			for position := range count {
				value, err := decodeTestValue(decoder, config, object, uint64(position))
				require.NoError(t, err, description)
				indexed = append(indexed, value)
			}
			requireSameValues(t, values[:count], indexed, description+", read through the index")
			requireSameValues(t, values[:count], decodeTestRecords(t, decoder, object, count),
				description+", read in order")
		}
	}
}

func TestBatchObjectHeaderRoundTrips(t *testing.T) {
	for _, header := range []batchObjectHeader{
		{nonce: 0, compression: lakecommon.CompressionNone},
		{nonce: 7, compression: lakecommon.CompressionZstd},
		{nonce: math.MaxUint32, compression: lakecommon.CompressionZstd},
	} {
		data := serializeBatchObjectHeader(header)
		require.Len(t, data, batchObjectHeaderSize)
		parsed, err := parseBatchObjectHeader(data)
		require.NoError(t, err)
		require.Equal(t, header, parsed)
	}

	data := serializeBatchObjectHeader(batchObjectHeader{nonce: 1, compression: lakecommon.CompressionZstd})
	binary.BigEndian.PutUint32(data[0:4], batchObjectVersion+1)
	_, err := parseBatchObjectHeader(data)
	require.ErrorContains(t, err, "unsupported batch object version")
	data = serializeBatchObjectHeader(batchObjectHeader{nonce: 1, compression: lakecommon.CompressionZstd})
	binary.BigEndian.PutUint32(data[8:12], 99)
	_, err = parseBatchObjectHeader(data)
	require.ErrorContains(t, err, "invalid compression")
}

func TestBatchObjectCompressesEachValue(t *testing.T) {
	config := newTestConfig(t)
	values := [][]byte{bytes.Repeat([]byte("a receipt that repeats itself "), 100)}
	compressed := encodeTestBatch(t, config, values)
	config.Compression = lakecommon.CompressionNone
	uncompressed := encodeTestBatch(t, config, values)
	require.Less(t, len(compressed), len(uncompressed)/4)
}

func TestBatchObjectIndexRejectsCorruption(t *testing.T) {
	config := newTestConfig(t)
	object := encodeTestBatch(t, config, [][]byte{[]byte("a"), []byte("bb"), []byte("ccc")})
	size := uint64(len(object))

	_, _, err := recordBoundsRange(batchObjectHeaderSize+3*indexEntrySize, 3)
	require.ErrorContains(t, err, "too few to hold an index entry")
	_, _, err = recordBoundsRange(batchObjectHeaderSize-1, 0)
	require.ErrorContains(t, err, "too few to hold an index entry")

	offset, length, err := recordBoundsRange(size, 1)
	require.NoError(t, err)
	start, end, err := parseRecordBounds(object[offset:offset+length], size, 1)
	require.NoError(t, err)
	entries := object[offset : offset+length]
	_, _, err = parseRecordBounds(withIndexEntry(entries, 0, start), size, 1)
	require.ErrorContains(t, err, "do not fit", "a record too short to hold its stored length")
	_, _, err = parseRecordBounds(withIndexEntry(entries, 0, size), size, 1)
	require.ErrorContains(t, err, "do not fit", "a record overlapping the index")
	_, _, err = parseRecordBounds(withIndexEntry(entries, 1, 0), size, 1)
	require.ErrorContains(t, err, "do not fit", "a record overlapping the header")
	_, _, err = parseRecordBounds(withIndexEntry(entries, 1, end+1), size, 1)
	require.ErrorContains(t, err, "do not fit", "a record ending before it starts")

	record := slices.Clone(object[start:end])
	stored, err := parseRecord(record, lakecommon.MaxStoredValueSize(config.MaxValueSize))
	require.NoError(t, err)
	_, err = parseRecord(record, uint64(len(stored))-1)
	require.ErrorContains(t, err, "larger than the limit")
	_, err = parseRecord(record[:recordLengthSize-1], 0)
	require.ErrorContains(t, err, "too few to hold its stored length")
	binary.BigEndian.PutUint64(record, uint64(len(stored))+1)
	_, err = parseRecord(record, 0)
	require.ErrorContains(t, err, "but the index gives it")
}

// withIndexEntry returns a copy of the provided index entries with the entry at the provided position replaced.
func withIndexEntry(entries []byte, entry int, value uint64) []byte {
	replaced := slices.Clone(entries)
	binary.BigEndian.PutUint64(replaced[entry*indexEntrySize:], value)
	return replaced
}
