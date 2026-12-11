package receiptdb

import (
	"context"
	"maps"
	"math"
	"slices"

	"github.com/ethereum/go-ethereum/common/bitutil"
	"github.com/holiman/uint256"
	receipttypes "github.com/sei-protocol/sei-chain/sei-db/receipt_db/types"
	abevm "github.com/sei-protocol/sei-chain/sei-tendermint/autobahn/evm"
	"github.com/sei-protocol/sei-chain/sei-tendermint/autobahn/types"
)

// SetBlockForTesting stores receipts with a synthetic header for tests and benchmarks.
func SetBlockForTesting(ctx context.Context, store GigaReceiptStore, height abevm.EvmHeight, baseFee uint256.Int, records []receipttypes.ReceiptRecord) error {
	block := BlockMetadata{
		EvmBlockHeader: abevm.EvmBlockHeader{Height: height, BaseFee: baseFee, GasLimit: math.MaxUint64},
		RoadHeight:     types.RoadHeight(height),
	}
	for _, record := range records {
		if record.Receipt == nil {
			continue
		}
		block.GasUsed += record.Receipt.GasUsed
		bitutil.ORBytes(block.LogsBloom[:], block.LogsBloom[:], record.Receipt.LogsBloom)
	}
	block.Hash = block.EvmBlockHeader.Hash()
	return store.SetBlock(ctx, block, records)
}

// SetBlocksForTesting stores synthetic blocks grouped by their receipts' heights.
func SetBlocksForTesting(ctx context.Context, store GigaReceiptStore, records []receipttypes.ReceiptRecord) error {
	byHeight := make(map[abevm.EvmHeight][]receipttypes.ReceiptRecord)
	for _, record := range records {
		height := abevm.EvmHeight(record.Receipt.BlockNumber)
		byHeight[height] = append(byHeight[height], record)
	}
	for _, height := range slices.Sorted(maps.Keys(byHeight)) {
		if err := SetBlockForTesting(ctx, store, height, uint256.Int{}, byHeight[height]); err != nil {
			return err
		}
	}
	return nil
}
