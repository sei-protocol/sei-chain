package sparselake

import (
	"encoding/binary"
	"fmt"
	"io"

	"github.com/sei-protocol/sei-chain/sei-db/db_engine/seqlake/lakecommon"
)

// DataSerializationSchema is the serialization schema of a data object.
type DataSerializationSchema uint32

// CurrentDataSerializationSchema is the serialization schema of the data objects this code writes.
const CurrentDataSerializationSchema DataSerializationSchema = 1

// DataObjectHeaderSize is the length of a data object's header: the serialization schema followed by the compression
// schema.
const DataObjectHeaderSize = 4 + 4

// Reads and checks the header at the start of a data object, leaving the provided reader at the first byte of the
// stored value. Returns the compression of the value.
func readDataObjectHeader(reader io.Reader) (lakecommon.CompressionSchema, error) {
	header := make([]byte, DataObjectHeaderSize)
	if _, err := io.ReadFull(reader, header); err != nil {
		return 0, fmt.Errorf("read data object header: %w", err)
	}
	compression, err := parseDataObjectHeader(header)
	if err != nil {
		return 0, fmt.Errorf("invalid data object header: %w", err)
	}
	return compression, nil
}

// Returns the header of a data object written by this version whose value uses the provided compression.
func serializeDataObjectHeader(compression lakecommon.CompressionSchema) []byte {
	header := make([]byte, DataObjectHeaderSize)
	binary.BigEndian.PutUint32(header[0:4], uint32(CurrentDataSerializationSchema))
	binary.BigEndian.PutUint32(header[4:8], uint32(compression))
	return header
}

// Returns the compression of the value held by the data object with the provided header, or an error unless this
// version can read the object.
func parseDataObjectHeader(header []byte) (lakecommon.CompressionSchema, error) {
	schema := DataSerializationSchema(binary.BigEndian.Uint32(header[0:4]))
	if schema != CurrentDataSerializationSchema {
		return 0, fmt.Errorf("unsupported data serialization schema %d", schema)
	}
	compression := lakecommon.CompressionSchema(binary.BigEndian.Uint32(header[4:8]))
	if err := compression.Validate(); err != nil {
		return 0, fmt.Errorf("invalid compression: %w", err)
	}
	return compression, nil
}
