package seqlake

import (
	"bytes"
	"encoding/binary"
	"fmt"
	"io"
	"math"
	"math/rand"
	"slices"
	"sort"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/sei-protocol/sei-chain/sei-db/common/threading"
)

// newTestPool returns a pool that is closed when the test ends.
func newTestPool(t *testing.T) threading.Pool {
	pool := threading.NewFixedPool("test", 2, 2)
	t.Cleanup(pool.Close)
	return pool
}

// newTestCodec returns the value codec of a store with config.
func newTestCodec(t *testing.T, config DataLakeConfig) *valueCodec {
	codec, err := newValueCodec(config, newTestPool(t))
	require.NoError(t, err)
	return codec
}

// encodeTestBatch returns a batch object holding values, as a store with config writes it.
func encodeTestBatch(t *testing.T, config DataLakeConfig, values [][]byte) []byte {
	var object bytes.Buffer
	encoder, err := newBatchObjectEncoder(&object, newTestCodec(t, config))
	require.NoError(t, err)
	for _, value := range values {
		require.NoError(t, encoder.Add(value))
	}
	require.NoError(t, encoder.Finish())
	require.Equal(t, int64(object.Len()), encoder.Written())
	return object.Bytes()
}

// decodeTestValue returns the value of the record at the provided position of a batch object, found through the
// object's index.
func decodeTestValue(codec *valueCodec, object []byte, position uint64) ([]byte, error) {
	compression, err := parseBatchObjectHeader(object[:batchObjectHeaderSize])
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
	stored, err := parseRecord(object[start:end], codec.MaxStoredValueSize())
	if err != nil {
		return nil, fmt.Errorf("parse record: %w", err)
	}
	value, err := codec.Decompress(compression, stored)
	if err != nil {
		return nil, fmt.Errorf("decompress: %w", err)
	}
	return value, nil
}

// decodeTestRecords returns the values of the first count records of a batch object, read in order from its first
// record, and checks that the object's index follows them.
func decodeTestRecords(t *testing.T, codec *valueCodec, object []byte, count int) [][]byte {
	compression, err := parseBatchObjectHeader(object[:batchObjectHeaderSize])
	require.NoError(t, err)
	var values [][]byte
	offset := uint64(batchObjectHeaderSize)
	for range count {
		length := binary.BigEndian.Uint64(object[offset : offset+recordLengthSize])
		offset += recordLengthSize
		value, err := codec.Decompress(compression, object[offset:offset+length])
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
	single := batchRange{First: 7, Last: 7}
	require.Equal(t, "00000000000000000007", single.ObjectName())
	ranged := batchRange{First: 100, Last: 199}
	require.Equal(t, "00000000000000000100-00000000000000000199", ranged.ObjectName())
	require.Equal(t, uint64(100), ranged.Len())
	require.Equal(t, uint64(200), ranged.End())

	for _, batch := range []batchRange{single, ranged, {First: 0, Last: math.MaxUint64 - 1}} {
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
			names = append(names, batchRange{First: first, Last: first}.ObjectName())
		} else {
			last := first + uint64(random.Intn(50)) + 1
			names = append(names, batchRange{First: first, Last: last}.ObjectName())
		}
	}
	names = append(names, batchRange{First: math.MaxUint64 - 1, Last: math.MaxUint64 - 1}.ObjectName())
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
	history := newBatchHistory(nil).WithEntry(10, 4).WithEntry(18, 3)
	batch, ok := history.BatchOf(9)
	require.False(t, ok)
	require.Equal(t, batchRange{}, batch)
	for key, expected := range map[uint64]batchRange{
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

	replaced := history.WithEntry(18, 5)
	require.Equal(t, []historyEntry{{start: 10, batchSize: 4}, {start: 18, batchSize: 5}}, replaced.Entries())
	require.Equal(t, []historyEntry{{start: 10, batchSize: 4}, {start: 18, batchSize: 3}}, history.Entries(),
		"a derived history leaves the original alone")
	require.Equal(t, []historyEntry{{start: 10, batchSize: 4}}, history.Before(18).Entries())

	require.Equal(t, []historyEntry{{start: 10, batchSize: 4}}, history.Recorded(18, 0),
		"an entry no committed batch has reached is not recorded")
	require.Equal(t, history.Entries(), history.Recorded(21, 17))
	require.Equal(t, []historyEntry{{start: 18, batchSize: 3}}, history.Recorded(21, 18),
		"an entry whose every batch is deleted is dropped")
	require.NoError(t, validateHistoryEntries(history.Entries()))
	require.Error(t, validateHistoryEntries([]historyEntry{{start: 5, batchSize: 1}, {start: 5, batchSize: 2}}))
	require.Error(t, validateHistoryEntries([]historyEntry{{start: 5, batchSize: 0}}))
}

func TestStoreMetadataRoundTrips(t *testing.T) {
	metadata := storeMetadata{
		sequenceNumber:             9,
		scheduledDeletionWatermark: 12,
		deletionWatermark:          10,
		durableWatermark:           24,
		history: newBatchHistory(
			[]historyEntry{{start: 10, batchSize: 4}, {start: 18, batchSize: 3}}),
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
		history:                    newBatchHistory([]historyEntry{{start: 4, batchSize: 4}}),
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
	unordered.history = newBatchHistory([]historyEntry{{start: 4, batchSize: 4}, {start: 4, batchSize: 2}})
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
	for _, compression := range []CompressionSchema{CompressionNone, CompressionZstd} {
		config := newTestConfig(t)
		config.Compression = compression
		codec := newTestCodec(t, config)
		// Each prefix of the values is the object of a partial batch.
		for count := 1; count <= len(values); count++ {
			description := fmt.Sprintf("compression %d, %d values", compression, count)
			object := encodeTestBatch(t, config, values[:count])
			var indexed [][]byte
			for position := range count {
				value, err := decodeTestValue(codec, object, uint64(position))
				require.NoError(t, err, description)
				indexed = append(indexed, value)
			}
			requireSameValues(t, values[:count], indexed, description+", read through the index")
			requireSameValues(t, values[:count], decodeTestRecords(t, codec, object, count),
				description+", read in order")
		}
	}
}

func TestBatchObjectContinuationMatchesAWholeObject(t *testing.T) {
	config := newTestConfig(t)
	codec := newTestCodec(t, config)
	values := [][]byte{[]byte("first"), {}, bytes.Repeat([]byte("third "), 30), []byte("fourth"), []byte("fifth")}
	whole := encodeTestBatch(t, config, values)
	for prefixCount := 1; prefixCount < len(values); prefixCount++ {
		partial := encodeTestBatch(t, config, values[:prefixCount])
		recordsEnd := uint64(len(partial)) - uint64(prefixCount)*indexEntrySize

		var continued bytes.Buffer
		continued.Write(partial[:batchObjectHeaderSize])
		uploader := &batchUploader{codec: codec}
		// The records are copied from the whole object too, as after a crash that lost the metadata of the
		// continuation.
		for _, source := range [][]byte{partial, whole} {
			continued.Truncate(batchObjectHeaderSize)
			records := bytes.NewReader(source[batchObjectHeaderSize:])
			recordEnds, err := uploader.copyRecords(records, &continued, uint64(prefixCount), recordsEnd)
			require.NoError(t, err, "%d records", prefixCount)
			encoder := newContinuingBatchObjectEncoder(&continued, codec, config.Compression, recordEnds)
			for _, value := range values[prefixCount:] {
				require.NoError(t, encoder.Add(value))
			}
			require.NoError(t, encoder.Finish())
			require.Equal(t, int64(continued.Len()), encoder.Written())
			require.Equal(t, whole, continued.Bytes(), "%d records", prefixCount)
		}
	}

	partial := encodeTestBatch(t, config, values[:2])
	recordsEnd := uint64(len(partial)) - 2*indexEntrySize
	uploader := &batchUploader{codec: codec}
	_, err := uploader.copyRecords(bytes.NewReader(partial[batchObjectHeaderSize:]), io.Discard, 2, recordsEnd-1)
	require.ErrorContains(t, err, "past the end of the records")
	_, err = uploader.copyRecords(bytes.NewReader(partial[batchObjectHeaderSize:]), io.Discard, 1, recordsEnd)
	require.ErrorContains(t, err, "the records end at offset")
}

func TestBatchObjectCompressesEachValue(t *testing.T) {
	config := newTestConfig(t)
	values := [][]byte{bytes.Repeat([]byte("a receipt that repeats itself "), 100)}
	compressed := encodeTestBatch(t, config, values)
	config.Compression = CompressionNone
	uncompressed := encodeTestBatch(t, config, values)
	require.Less(t, len(compressed), len(uncompressed)/4)
}

func TestBatchObjectIndexRejectsCorruption(t *testing.T) {
	config := newTestConfig(t)
	codec := newTestCodec(t, config)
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
	stored, err := parseRecord(record, codec.MaxStoredValueSize())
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
