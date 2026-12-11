package receiptdb

import (
	"fmt"
	"math"

	"github.com/ethereum/go-ethereum/common"

	abevm "github.com/sei-protocol/sei-chain/sei-tendermint/autobahn/evm"

	"github.com/sei-protocol/sei-chain/sei-tendermint/autobahn/types"
)

// BlockMetadata contains an EVM block's header context and its owning RoadBlock.
type BlockMetadata struct {
	abevm.EvmBlockHeader
	RoadHeight types.RoadHeight
	// MoreInRoadBlock indicates that another EVM chunk follows in the same RoadBlock.
	MoreInRoadBlock bool
	// TODO: Remove the stored hash once execution and hash reporting use EvmBlockHeader.Hash().
	Hash common.Hash
}

// Validate checks the supported EVM height and gas bounds.
func (b BlockMetadata) Validate() error {
	// TODO: Remove the int64 height restriction once storage versions are decoupled from EVM heights.
	if b.Height == 0 || b.Height > math.MaxInt64 {
		return fmt.Errorf("EVM block height %d must be positive and fit in int64", b.Height)
	}
	if b.GasLimit == 0 {
		return fmt.Errorf("EVM block gas limit must be positive")
	}
	if b.GasUsed > b.GasLimit {
		return fmt.Errorf("block gas used %d exceeds supported gas limit %d", b.GasUsed, b.GasLimit)
	}
	return nil
}
