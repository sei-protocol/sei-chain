package sparselake

import (
	datalaketypes "github.com/sei-protocol/sei-chain/sei-db/datalake/types"
	"github.com/sei-protocol/sei-chain/sei-db/db_engine/seqlake/lakecommon"
)

// streamPutWrite writes the bytes read from a stream at a key.
type streamPutWrite struct {
	// The key written.
	key uint64

	// The value written. Closed when the write finishes.
	stream datalaketypes.DataLakeStream

	// Receives the outcome.
	result *lakecommon.WriteResult
}

// deleteWrite deletes a key.
type deleteWrite struct {
	// The key deleted.
	key uint64

	// Receives the outcome.
	result *lakecommon.WriteResult
}

// metadataWrite replaces the content of the store's metadata object.
type metadataWrite struct {
	// The new content of the metadata object.
	data []byte

	// Receives the outcome.
	result *lakecommon.WriteResult
}
