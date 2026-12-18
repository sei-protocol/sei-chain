package receiptdb

import (
	"context"
	"fmt"

	"github.com/ethereum/go-ethereum/common"
	ethtypes "github.com/ethereum/go-ethereum/core/types"
	"github.com/holiman/uint256"

	sdk "github.com/sei-protocol/sei-chain/sei-cosmos/types"
	"github.com/sei-protocol/sei-chain/sei-tendermint/libs/utils"
)

// BlockHeader is the RPC metadata stored with a block's receipts.
type BlockHeader struct {
	Number     uint64
	Hash       common.Hash
	ParentHash common.Hash
	UnixNano   uint64
	BaseFee    uint256.Int
	GasLimit   uint64
	GasUsed    uint64
	LogsBloom  ethtypes.Bloom
	TxRoot     common.Hash
	TxCount    uint64
	TxBytes    uint64
}

type blockHeaderKey struct{}

// WithBlockHeader associates header with the receipt write for ctx's block.
func WithBlockHeader(ctx sdk.Context, header BlockHeader) sdk.Context {
	return ctx.WithContext(context.WithValue(ctx.Context(), blockHeaderKey{}, header))
}

// ReceiptBlockHeader returns the header associated with this receipt write.
func ReceiptBlockHeader(ctx sdk.Context) (utils.Option[BlockHeader], error) {
	header, ok := ctx.Context().Value(blockHeaderKey{}).(BlockHeader)
	if !ok {
		return utils.None[BlockHeader](), nil
	}
	if height, ok := utils.SafeCast[uint64](ctx.BlockHeight()); !ok || height == 0 || header.Number != height {
		return utils.None[BlockHeader](), fmt.Errorf("header block %d does not match receipt block %d", header.Number, ctx.BlockHeight())
	}
	return utils.Some(header), nil
}
