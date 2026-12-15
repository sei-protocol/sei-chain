package seqlake

// readView is what a read of a store's values needs, fixed when the read starts.
type readView struct {
	// Opens the store's objects.
	reader *bucketReader

	// Decompresses the objects' frames.
	codec *frameCodec

	// The store's configuration.
	config DataLakeConfig

	// The batch size history covering every key the read may visit.
	history batchHistory

	// One above the highest key the read may visit.
	end uint64

	// The sequence number of the metadata the read started from.
	minSequenceNumber uint64
}
