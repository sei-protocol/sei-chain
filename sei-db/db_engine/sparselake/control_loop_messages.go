package sparselake

import datalaketypes "github.com/sei-protocol/sei-chain/sei-db/datalake/types"

// putRequest asks the loop to accept a put.
type putRequest struct {
	// The key to write.
	key uint64

	// The value. The loop closes it if the put is rejected.
	stream datalaketypes.DataLakeStream

	// Receives nil once the put is accepted, or the reason it was rejected.
	reply chan error
}

// deleteRequest asks the loop to delete a key.
type deleteRequest struct {
	// The key to delete.
	key uint64

	// Receives nil once the delete is accepted, or the reason it failed.
	reply chan error
}

// pruneRequest asks the loop to delete every key below a bound.
type pruneRequest struct {
	// The lowest key to keep.
	key uint64

	// Receives nil once the prune is accepted, or the reason it failed.
	reply chan error
}

// closeRequest asks the loop to make every accepted write durable and exit.
type closeRequest struct{}

// keysRequest asks the loop for the keys in the store.
type keysRequest struct {
	// Receives the keys accepted and not deleted, in ascending order.
	reply chan []uint64
}

// boundsRequest asks the loop for the store's watermarks, first key and key count.
type boundsRequest struct {
	// Receives the answer.
	reply chan storeBounds
}

// storeBounds answers a boundsRequest.
type storeBounds struct {
	// Every accepted write to a key strictly less than this watermark is durable.
	watermark uint64

	// The lowest key whose value file may still exist in the backing store.
	deletionWatermark uint64

	// The lowest key in the store.
	firstKey uint64

	// False if the store is empty.
	firstKeyOK bool

	// One above the highest key the store has accepted.
	nextKey uint64

	// The number of keys in the store.
	keyCount uint64
}

// queuedPut is an accepted put not yet handed to the put writer.
type queuedPut struct {
	// The key written.
	key uint64

	// The value written. Closed by the put writer, or by the loop if the store stops first.
	stream datalaketypes.DataLakeStream
}
