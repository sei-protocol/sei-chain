package bootstrap

// BlockStatus says whether a read view could be opened over the requested range of blocks.
type BlockStatus uint8

const (
	// BlockFound means the local stores or the archive hold every block in the range.
	BlockFound BlockStatus = 1
	// BlockPruned means a block in the range is held neither by the local stores nor by the archive.
	BlockPruned BlockStatus = 2
	// BlockAboveHead means a block in the range is above the head of one of the stores.
	BlockAboveHead BlockStatus = 3
)
