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
	writer, ok := store.(interface {
		SetReceiptsForTesting(context.Context, int64, *big.Int, []receipttypes.ReceiptRecord) error
	})
	if !ok {
		return fmt.Errorf("receipt store %T cannot write fixtures without headers", store)
	}
	request := fixtureContext(ctx)
	baseFee, _ := request.Value(baseFeeKey{}).(*big.Int)
	return writer.SetReceiptsForTesting(request, ctx.BlockHeight(), baseFee, records)
}

// SetBlockForTesting stores receipts with a synthetic header for tests and benchmarks.
func SetBlockForTesting(ctx context.Context, store receiptdb.GigaReceiptStore, height abevm.EvmHeight, records []receipttypes.ReceiptRecord) error {
	header := abevm.EvmBlockHeader{Height: height, GasLimit: math.MaxUint64, TxRoot: ethtypes.EmptyTxsHash}
	for _, record := range records {
		if record.Receipt != nil {
			header.GasUsed += record.Receipt.GasUsed
			bitutil.ORBytes(header.LogsBloom[:], header.LogsBloom[:], record.Receipt.LogsBloom)
		}
	}
	return store.SetBlock(ctx, header, 0, records)
}
