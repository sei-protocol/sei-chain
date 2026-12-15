package seqlake

import (
	"bytes"
	"encoding/binary"
	"fmt"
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

// newTestCodec returns the frame codec of a store with config.
func newTestCodec(t *testing.T, config DataLakeConfig) *frameCodec {
	codec, err := newFrameCodec(config, newTestPool(t))
	require.NoError(t, err)
	return codec
}

// encodeTestBatch returns a batch object holding values, as a store with config writes it.
func encodeTestBatch(t *testing.T, config DataLakeConfig, values [][]byte) []byte {
	var object bytes.Buffer
	encoder, err := newBatchObjectEncoder(&object, newTestCodec(t, config), config.FrameSize)
	require.NoError(t, err)
	for _, value := range values {
		require.NoError(t, encoder.Add(value))
	}
	require.NoError(t, encoder.Finish())
	require.Equal(t, int64(object.Len()), encoder.Written())
	return object.Bytes()
}

// decodeTestBatch returns the values of each frame of a batch object, read with config.
func decodeTestBatch(t *testing.T, config DataLakeConfig, object []byte) ([][][]byte, error) {
	codec := newTestCodec(t, config)
	compression, err := parseBatchObjectHeader(object[:batchObjectHeaderSize])
	if err != nil {
		return nil, fmt.Errorf("parse header: %w", err)
	}
	var frames [][][]byte
	for offset := uint64(batchObjectHeaderSize); offset < uint64(len(object)); {
		length := binary.BigEndian.Uint64(object[offset : offset+frameLengthSize])
		offset += frameLengthSize
		values, err := codec.Decompress(compression, object[offset:offset+length])
		if err != nil {
			return nil, fmt.Errorf("decompress: %w", err)
		}
		frames = append(frames, values)
		offset += length
	}
	return frames, nil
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
		for _, frameSize := range []uint64{1, 64, 1 << 20} {
			config := newTestConfig(t)
			config.Compression = compression
			config.FrameSize = frameSize
			frames, err := decodeTestBatch(t, config, encodeTestBatch(t, config, values))
			require.NoError(t, err)
			var decoded [][]byte
			for _, frame := range frames {
				decoded = append(decoded, frame...)
			}
			require.Len(t, decoded, len(values))
			for i := range values {
				require.True(t, bytes.Equal(values[i], decoded[i]),
					"compression %d, frame size %d, value %d", compression, frameSize, i)
			}
			switch frameSize {
			case 1:
				require.Len(t, frames, len(values), "a frame ends at its first value")
			case 1 << 20:
				require.Len(t, frames, 1, "every value fits one frame")
			}
		}
	}
}

func TestBatchObjectCompressesAcrossValues(t *testing.T) {
	config := newTestConfig(t)
	config.FrameSize = 1 << 20
	var values [][]byte
	for i := range 100 {
		value := fmt.Sprintf("a block that resembles its neighbours closely, number %d", i)
		values = append(values, []byte(value))
	}
	compressed := encodeTestBatch(t, config, values)
	config.Compression = CompressionNone
	uncompressed := encodeTestBatch(t, config, values)
	require.Less(t, len(compressed), len(uncompressed)/4)
}

func TestFrameValuesRejectCorruption(t *testing.T) {
	frame := binary.BigEndian.AppendUint64(nil, 3)
	frame = append(frame, "abc"...)
	values, err := parseFrameValues(frame, 0)
	require.NoError(t, err)
	require.Equal(t, [][]byte{[]byte("abc")}, values)

	_, err = parseFrameValues(nil, 0)
	require.ErrorContains(t, err, "no value")
	_, err = parseFrameValues(frame[:5], 0)
	require.ErrorContains(t, err, "inside the length")
	_, err = parseFrameValues(frame[:10], 0)
	require.ErrorContains(t, err, "holds only")
	_, err = parseFrameValues(frame, 2)
	require.ErrorContains(t, err, "larger than the limit")
}
