package sparselake

import (
	"encoding/binary"
	"fmt"
	"io"

	"github.com/sei-protocol/sei-chain/sei-db/db_engine/seqlake/lakecommon"
)

// DataSerializationSchema is the serialization schema of a value file.
type DataSerializationSchema uint32

// CurrentDataSerializationSchema is the serialization schema of the value files this code writes.
const CurrentDataSerializationSchema DataSerializationSchema = 1

// ValueFileHeaderSize is the length of a value file's header: the serialization schema followed by the compression
// schema.
const ValueFileHeaderSize = 4 + 4

// Reads and checks the header at the start of a value file, leaving the provided reader at the first byte of the
// stored value. Returns the compression of the value.
func readValueFileHeader(reader io.Reader) (lakecommon.CompressionSchema, error) {
	header := make([]byte, ValueFileHeaderSize)
	if _, err := io.ReadFull(reader, header); err != nil {
		return 0, fmt.Errorf("read value file header: %w", err)
	}
	compression, err := parseValueFileHeader(header)
	if err != nil {
		return 0, fmt.Errorf("invalid value file header: %w", err)
	}
	return compression, nil
}

// Returns the header of a value file written by this version whose value uses the provided compression.
func serializeValueFileHeader(compression lakecommon.CompressionSchema) []byte {
	header := make([]byte, ValueFileHeaderSize)
	binary.BigEndian.PutUint32(header[0:4], uint32(CurrentDataSerializationSchema))
	binary.BigEndian.PutUint32(header[4:8], uint32(compression))
	return header
}

// Returns the compression of the value held by the value file with the provided header, or an error unless this
// version can read the value file.
func parseValueFileHeader(header []byte) (lakecommon.CompressionSchema, error) {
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
