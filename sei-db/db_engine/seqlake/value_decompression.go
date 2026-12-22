package seqlake

import (
	"fmt"

	"github.com/klauspost/compress/zstd"

	"github.com/sei-protocol/sei-chain/sei-db/db_engine/seqlake/lakecommon"
)

// Returns the value stored as the provided bytes with the provided compression, or an error if the compression is
// unsupported or the bytes do not decompress.
func decompressValue(
	// Decompresses zstd values.
	decoder *zstd.Decoder,
	compression lakecommon.CompressionSchema,
	stored []byte,
) ([]byte, error) {
	switch compression {
	case lakecommon.CompressionNone:
		return stored, nil
	case lakecommon.CompressionZstd:
		value, err := decoder.DecodeAll(stored, nil)
		if err != nil {
			return nil, fmt.Errorf("decompress value: %w", err)
		}
		return value, nil
	default:
		return nil, fmt.Errorf("unsupported compression %d", compression)
	}
}
