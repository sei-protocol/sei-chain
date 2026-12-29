package seqlake

// putRequest asks the loop to accept a put.
type putRequest struct {
	// The key to write.
	key uint64

	// The value.
	value []byte

	// Receives nil once the put is accepted, or the reason it was rejected.
	reply chan error
}

// pruneRequest asks the loop to delete every key below a bound.
type pruneRequest struct {
	// The lowest key to keep.
	key uint64

	// Receives nil once the prune is accepted, or the reason it failed.
	reply chan error
}

// closeRequest asks the loop to make every completed batch durable and exit.
type closeRequest struct{}

// boundsRequest asks the loop for the store's watermarks, first key and key count.
type boundsRequest struct {
	// Receives the answer.
	reply chan storeBounds
}

// storeBounds answers a boundsRequest.
type storeBounds struct {
	// Every key strictly less than this watermark is durable.
	watermark uint64

	// The lowest key whose batch file may still exist in the backing store.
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
