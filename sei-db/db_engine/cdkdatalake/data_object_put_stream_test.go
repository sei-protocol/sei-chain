package cdkdatalake

import (
	"bytes"
	"io"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestDataObjectPutStreamEmitsHeaderThenValue(t *testing.T) {
	value := bytes.Repeat([]byte("snapshot"), 1<<10)
	source := newTestStream(value)
	stream := newDataObjectPutStream(source)

	streamed, err := io.ReadAll(stream)
	require.NoError(t, err)
	require.Equal(t, SerializeDataObject(value), streamed)

	require.NoError(t, stream.Reset())
	require.Equal(t, 1, source.resets)
	streamed, err = io.ReadAll(stream)
	require.NoError(t, err)
	require.Equal(t, SerializeDataObject(value), streamed)

	require.NoError(t, stream.Close())
	require.True(t, source.closed)
}

func TestDataObjectPutStreamPassesValueErrorsThroughUnwrapped(t *testing.T) {
	source := newTestStream([]byte("value"))
	source.readErr = io.ErrClosedPipe
	stream := newDataObjectPutStream(source)

	header := make([]byte, DataObjectHeaderSize)
	_, err := io.ReadFull(stream, header)
	require.NoError(t, err)
	_, err = stream.Read(make([]byte, 1))
	require.Equal(t, io.ErrClosedPipe, err)
}
