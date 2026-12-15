package cdkdatalake

import (
	"bytes"
	"io"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestDataObjectPutStreamRoundTrips(t *testing.T) {
	for _, compression := range testCompressions {
		config := testCompressionConfig(compression)
		codec := newTestCodec(t, config)
		for _, value := range testValues() {
			source := newTestStream(value)
			stream, err := newDataObjectPutStream(source, config)
			require.NoError(t, err)

			streamed, err := io.ReadAll(stream)
			require.NoError(t, err)
			require.Equal(t, testDataObjectHeader(CurrentDataSerializationSchema, compression),
				streamed[:DataObjectHeaderSize])
			deserialized, err := codec.Deserialize(streamed)
			require.NoError(t, err)
			require.True(t, bytes.Equal(value, deserialized),
				"compression %d, value size %d", compression, len(value))

			require.NoError(t, stream.Reset())
			require.Equal(t, 1, source.resets)
			restreamed, err := io.ReadAll(stream)
			require.NoError(t, err)
			require.True(t, bytes.Equal(streamed, restreamed),
				"compression %d, value size %d", compression, len(value))

			require.NoError(t, stream.Close())
			require.True(t, source.closed)
		}
	}
}

func TestDataObjectPutStreamPassesValueErrorsThroughUnwrapped(t *testing.T) {
	for _, compression := range testCompressions {
		source := newTestStream([]byte("value"))
		source.readErr = io.ErrClosedPipe
		stream, err := newDataObjectPutStream(source, testCompressionConfig(compression))
		require.NoError(t, err)

		header := make([]byte, DataObjectHeaderSize)
		_, err = io.ReadFull(stream, header)
		require.NoError(t, err)
		_, err = stream.Read(make([]byte, 1))
		require.Equal(t, io.ErrClosedPipe, err)
	}
}

func TestDataObjectPutStreamRejectsValuesAboveTheLimit(t *testing.T) {
	value := bytes.Repeat([]byte("snapshot"), 1<<10) // 8 KiB
	for _, compression := range testCompressions {
		config := testCompressionConfig(compression)

		config.MaxValueSize = uint64(len(value))
		stream, err := newDataObjectPutStream(newTestStream(value), config)
		require.NoError(t, err)
		_, err = io.ReadAll(stream)
		require.NoError(t, err, compression)

		config.MaxValueSize = uint64(len(value)) - 1
		stream, err = newDataObjectPutStream(newTestStream(value), config)
		require.NoError(t, err)
		_, err = io.ReadAll(stream)
		require.ErrorContains(t, err, "larger than the limit", compression)
	}
}
