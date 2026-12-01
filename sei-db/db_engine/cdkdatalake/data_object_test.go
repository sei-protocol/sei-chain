package cdkdatalake

import (
	"bytes"
	"encoding/binary"
	"io"
	"testing"

	"github.com/stretchr/testify/require"
)

// testDataObjectHeader returns a data object header with the given serialization and compression schemas.
func testDataObjectHeader(schema DataSerializationSchema, compression CompressionSchema) []byte {
	header := make([]byte, DataObjectHeaderSize)
	binary.BigEndian.PutUint32(header[0:4], uint32(schema))
	binary.BigEndian.PutUint32(header[4:8], uint32(compression))
	return header
}

func TestDataObjectRoundTrip(t *testing.T) {
	for _, value := range [][]byte{nil, {}, []byte("value"), bytes.Repeat([]byte("snapshot"), 1<<10)} {
		object := SerializeDataObject(value)
		header := testDataObjectHeader(CurrentDataSerializationSchema, CompressionNone)
		require.Equal(t, header, object[:DataObjectHeaderSize])
		deserialized, err := DeserializeDataObject(object)
		require.NoError(t, err)
		require.Equal(t, len(value), len(deserialized))
		require.True(t, bytes.Equal(value, deserialized))

		reader := bytes.NewReader(object)
		require.NoError(t, readDataObjectHeader(reader))
		streamed, err := io.ReadAll(reader)
		require.NoError(t, err)
		require.True(t, bytes.Equal(value, streamed))
	}
}

func TestDataObjectRejectsUnsupportedSerializationSchema(t *testing.T) {
	object := append(testDataObjectHeader(CurrentDataSerializationSchema+1, CompressionNone), []byte("value")...)
	_, err := DeserializeDataObject(object)
	require.ErrorContains(t, err, "unsupported data serialization schema 2")
	err = readDataObjectHeader(bytes.NewReader(object))
	require.ErrorContains(t, err, "unsupported data serialization schema 2")
}

func TestDataObjectRejectsUnsupportedCompression(t *testing.T) {
	object := append(testDataObjectHeader(CurrentDataSerializationSchema, 1), []byte("value")...)
	_, err := DeserializeDataObject(object)
	require.ErrorContains(t, err, "unsupported compression schema 1")
	require.ErrorContains(t, readDataObjectHeader(bytes.NewReader(object)), "unsupported compression schema 1")
}

func TestDataObjectRejectsTruncatedHeader(t *testing.T) {
	for length := 0; length < DataObjectHeaderSize; length++ {
		object := SerializeDataObject(nil)[:length]
		_, err := DeserializeDataObject(object)
		require.ErrorContains(t, err, "too short", length)
		err = readDataObjectHeader(bytes.NewReader(object))
		require.ErrorContains(t, err, "read data object header", length)
	}
}
