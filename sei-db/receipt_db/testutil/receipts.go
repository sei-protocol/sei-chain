package receiptfixture

import (
	"context"
	"fmt"
	"math"
	"math/big"

	"github.com/ethereum/go-ethereum/common/bitutil"
	ethtypes "github.com/ethereum/go-ethereum/core/types"

	receiptdb "github.com/sei-protocol/sei-chain/sei-db/receipt_db"
	receipttypes "github.com/sei-protocol/sei-chain/sei-db/receipt_db/types"
	abevm "github.com/sei-protocol/sei-chain/sei-tendermint/autobahn/evm"
)

type baseFeeKey struct{}

type blockContext interface {
	Context() context.Context
	BlockHeight() int64
}

// WithBlockBaseFee attaches a base fee to a receipt fixture.
func WithBlockBaseFee[T interface {
	blockContext
	WithContext(context.Context) T
}](ctx T, baseFee *big.Int) T {
	return ctx.WithContext(context.WithValue(fixtureContext(ctx), baseFeeKey{}, baseFee))
}

func fixtureContext(ctx blockContext) context.Context {
	if request := ctx.Context(); request != nil {
		return request
	}
	return context.Background()
}

// SetReceipts writes fixture receipts without finalized header metadata.
func SetReceipts(store receiptdb.GigaReceiptStore, ctx blockContext, records []receipttypes.ReceiptRecord) error {
	height := ctx.BlockHeight()
	if height < 0 {
		return fmt.Errorf("receipt block height must not be negative: %d", height)
	}
	request := fixtureContext(ctx)
	baseFee, _ := request.Value(baseFeeKey{}).(*big.Int)
	return SetReceiptsAtHeight(store, request, abevm.EvmHeight(height), baseFee, records) //nolint:gosec // Negative heights were rejected.
}

// SetReceiptsAtHeight writes fixture receipts at height without finalized header metadata.
func SetReceiptsAtHeight(store receiptdb.GigaReceiptStore, ctx context.Context, height abevm.EvmHeight, baseFee *big.Int, records []receipttypes.ReceiptRecord) error {
	writer, ok := store.(interface {
		SetReceiptsForTesting(context.Context, abevm.EvmHeight, *big.Int, []receipttypes.ReceiptRecord) error
	})
	if !ok {
		return fmt.Errorf("receipt store %T cannot write fixtures without headers", store)
	}
	return writer.SetReceiptsForTesting(ctx, height, baseFee, records)
}

// SetBlockForTesting stores receipts with a synthetic header and byte count for tests and benchmarks.
func SetBlockForTesting(ctx context.Context, store receiptdb.GigaReceiptStore, height abevm.EvmHeight, records []receipttypes.ReceiptRecord) error {
	header := abevm.EvmBlockHeader{Height: height, GasLimit: math.MaxUint64, TxRoot: ethtypes.EmptyTxsHash}
	for _, record := range records {
		if record.Receipt != nil {
			header.GasUsed += record.Receipt.GasUsed
			bitutil.ORBytes(header.LogsBloom[:], header.LogsBloom[:], record.Receipt.LogsBloom)
		}
	}
	return store.SetBlock(ctx, header, uint64(len(records)), records) //nolint:gosec // Each synthetic transaction contributes one byte.
}
