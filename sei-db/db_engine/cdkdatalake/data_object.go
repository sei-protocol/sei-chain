package cdkdatalake

import (
	"encoding/binary"
	"fmt"
	"io"
)

// DataSerializationSchema is the serialization schema of a data object.
type DataSerializationSchema uint32

// CurrentDataSerializationSchema is the serialization schema of the data objects this code writes.
const CurrentDataSerializationSchema DataSerializationSchema = 1

// CompressionSchema is the compression applied to the value a data object holds.
type CompressionSchema uint32

// CompressionNone is the compression schema of a value stored as is.
const CompressionNone CompressionSchema = 0

// DataObjectHeaderSize is the length of a data object's header: the serialization schema followed by the compression
// schema.
const DataObjectHeaderSize = 4 + 4

// SerializeDataObject returns the data object holding value.
func SerializeDataObject(value []byte) []byte {
	object := make([]byte, DataObjectHeaderSize, DataObjectHeaderSize+len(value))
	copy(object, serializeDataObjectHeader())
	return append(object, value...)
}

// DeserializeDataObject returns the value held by a data object written by SerializeDataObject(). The value shares
// object's memory.
func DeserializeDataObject(object []byte) ([]byte, error) {
	if len(object) < DataObjectHeaderSize {
		return nil, fmt.Errorf("data object is %d bytes, too short to hold a %d byte header",
			len(object), DataObjectHeaderSize)
	}
	if err := checkDataObjectHeader(object[:DataObjectHeaderSize]); err != nil {
		return nil, fmt.Errorf("invalid data object header: %w", err)
	}
	return object[DataObjectHeaderSize:], nil
}

// readDataObjectHeader reads and checks the header at the start of a data object, leaving reader at the first byte
// of the value.
func readDataObjectHeader(reader io.Reader) error {
	header := make([]byte, DataObjectHeaderSize)
	if _, err := io.ReadFull(reader, header); err != nil {
		return fmt.Errorf("read data object header: %w", err)
	}
	if err := checkDataObjectHeader(header); err != nil {
		return fmt.Errorf("invalid data object header: %w", err)
	}
	return nil
}

// serializeDataObjectHeader returns the header of a data object written by this version.
func serializeDataObjectHeader() []byte {
	header := make([]byte, DataObjectHeaderSize)
	binary.BigEndian.PutUint32(header[0:4], uint32(CurrentDataSerializationSchema))
	binary.BigEndian.PutUint32(header[4:8], uint32(CompressionNone))
	return header
}

// checkDataObjectHeader returns an error unless header is a data object header this version can read.
func checkDataObjectHeader(header []byte) error {
	schema := DataSerializationSchema(binary.BigEndian.Uint32(header[0:4]))
	if schema != CurrentDataSerializationSchema {
		return fmt.Errorf("unsupported data serialization schema %d", schema)
	}
	compression := CompressionSchema(binary.BigEndian.Uint32(header[4:8]))
	if compression != CompressionNone {
		return fmt.Errorf("unsupported compression schema %d", compression)
	}
	return nil
}
