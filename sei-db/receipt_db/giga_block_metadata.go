package receiptdb

import (
	"context"
	"fmt"
	"math"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/bitutil"
	ethtypes "github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/rlp"

	sdk "github.com/sei-protocol/sei-chain/sei-cosmos/types"
	receipttypes "github.com/sei-protocol/sei-chain/sei-db/receipt_db/types"
	abevm "github.com/sei-protocol/sei-chain/sei-tendermint/autobahn/evm"
	"github.com/sei-protocol/sei-chain/sei-tendermint/libs/utils"
)

type blockHeaderKey struct{}

const blockHeaderVersion byte = 1

// WithBlockHeader attaches a finalized EVM header to the receipt write.
func WithBlockHeader(ctx sdk.Context, header abevm.EvmBlockHeader) sdk.Context {
	ctx = WithBlockBaseFee(ctx, header.BaseFee.ToBig())
	return ctx.WithContext(context.WithValue(ctx.Context(), blockHeaderKey{}, header))
}

// ReceiptBlockHeader returns the validated header attached to a receipt write, if present.
func ReceiptBlockHeader(ctx sdk.Context, receipts []receipttypes.ReceiptRecord) (utils.Option[abevm.EvmBlockHeader], error) {
	if ctx.Context() == nil {
		return utils.None[abevm.EvmBlockHeader](), nil
	}
	header, ok := ctx.Context().Value(blockHeaderKey{}).(abevm.EvmBlockHeader)
	if !ok {
		return utils.None[abevm.EvmBlockHeader](), nil
	}
	if err := validateBlockHeader(header); err != nil {
		return utils.None[abevm.EvmBlockHeader](), err
	}
	if int64(header.Height) != ctx.BlockHeight() { //nolint:gosec // Validated above.
		return utils.None[abevm.EvmBlockHeader](), fmt.Errorf("EVM header height %d does not match receipt write at %d", header.Height, ctx.BlockHeight())
	}
	var gasUsed uint64
	var bloom ethtypes.Bloom
	for i, record := range receipts {
		receipt := record.Receipt
		if receipt == nil || receipt.BlockNumber != uint64(header.Height) || uint64(receipt.TransactionIndex) != uint64(i) { //nolint:gosec // i is a slice index.
			return utils.None[abevm.EvmBlockHeader](), fmt.Errorf("invalid receipt %d for EVM block %d", i, header.Height)
		}
		if receipt.GasUsed > header.GasUsed-gasUsed {
			return utils.None[abevm.EvmBlockHeader](), fmt.Errorf("receipt gas exceeds EVM block %d gas used", header.Height)
		}
		if len(receipt.LogsBloom) != 0 && len(receipt.LogsBloom) != len(bloom) {
			return utils.None[abevm.EvmBlockHeader](), fmt.Errorf("invalid bloom for receipt %d in EVM block %d", i, header.Height)
		}
		gasUsed += receipt.GasUsed
		bitutil.ORBytes(bloom[:], bloom[:], receipt.LogsBloom)
	}
	if gasUsed != header.GasUsed || bloom != header.LogsBloom {
		return utils.None[abevm.EvmBlockHeader](), fmt.Errorf("receipts disagree with EVM block %d gas used or logs bloom", header.Height)
	}
	return utils.Some(header), nil
}

// EncodeBlockHeader encodes a finalized EVM header for receipt storage.
func EncodeBlockHeader(header abevm.EvmBlockHeader) ([]byte, error) {
	raw, err := rlp.EncodeToBytes(header)
	if err != nil {
		return nil, err
	}
	return append([]byte{blockHeaderVersion}, raw...), nil
}

// DecodeBlockHeader decodes a stored EVM header.
func DecodeBlockHeader(raw []byte) (abevm.EvmBlockHeader, error) {
	var header abevm.EvmBlockHeader
	if len(raw) == 0 || raw[0] != blockHeaderVersion {
		return header, fmt.Errorf("invalid EVM block header encoding")
	}
	if err := rlp.DecodeBytes(raw[1:], &header); err != nil {
		return header, err
	}
	return header, validateBlockHeader(header)
}

func validateBlockHeader(header abevm.EvmBlockHeader) error {
	if header.Height == 0 || header.Height > math.MaxInt64 {
		return fmt.Errorf("invalid EVM block height %d", header.Height)
	}
	if header.GasLimit == 0 || header.GasUsed > header.GasLimit {
		return fmt.Errorf("invalid gas used %d or limit %d for EVM block %d", header.GasUsed, header.GasLimit, header.Height)
	}
	return nil
}

// BlockHeaderReader reads retained EVM headers.
type BlockHeaderReader interface {
	GetBlockMetadata(context.Context, abevm.EvmHeight) (utils.Option[abevm.EvmBlockHeader], error)
	GetBlockMetadataByHash(context.Context, common.Hash) (utils.Option[abevm.EvmBlockHeader], error)
}
