package evm

import "math/big"

// BlockStatus says whether the store answering a query about a block holds the data asked for. Each status describes
// that store alone.
type BlockStatus uint8

const (
	// BlockFound means the store holds the data.
	BlockFound BlockStatus = 1
	// BlockPruned means the block is at or below the store's head and the store no longer holds its data.
	BlockPruned BlockStatus = 2
	// BlockAboveHead means the block is above the store's head.
	BlockAboveHead BlockStatus = 3
	// DataTypeNotStored means the store never stores this kind of data, for any block.
	DataTypeNotStored BlockStatus = 4
)

// BaseFee is the outcome of looking up the base fee of one block.
type BaseFee struct {
	Status BlockStatus
	// Fee is the block's base fee, set only when Status is BlockFound.
	Fee *big.Int
}
