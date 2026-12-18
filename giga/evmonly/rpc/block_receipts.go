package rpc

import (
	"context"
	"errors"
	"fmt"

	ethrpc "github.com/ethereum/go-ethereum/rpc"

	"github.com/sei-protocol/sei-chain/giga/evmonly/rpc/rpcerr"
	abevm "github.com/sei-protocol/sei-chain/sei-tendermint/autobahn/evm"
	"github.com/sei-protocol/sei-chain/sei-tendermint/libs/utils"
)

var (
	errBlockReceiptsNoBlock = errors.New("eth_getBlockReceipts requires a block number or hash")
	errBlockReceiptsPruned  = errors.New("eth_getBlockReceipts block receipts are pruned")
)

// GetBlockReceipts returns the receipts stored for a finalized block, in
// transaction index order. It returns nil for an unknown hash, a future
// height, or a block whose receipts are not yet
// indexed, and an error for a pruned height or pruned receipts. Current-state
// tags resolve to the latest block whose receipts are indexed.
func (api *blockAPI) GetBlockReceipts(ctx context.Context, blockNrOrHash ethrpc.BlockNumberOrHash) ([]map[string]any, error) {
	foundHeader, err := api.resolveReceiptsHeader(ctx, blockNrOrHash)
	block, ok := foundHeader.Get()
	if err != nil || !ok {
		return nil, err
	}
	height := uint64(block.Height)
	if _, latest := indexedRange(ctx, api.backend); height > latest {
		return nil, nil
	}
	found, err := api.backend.GetBlockReceipts(ctx, abevm.EvmHeight(height))
	if err != nil {
		return nil, fmt.Errorf("read receipts for block %d: %w", height, err)
	}
	records, ok := found.Get()
	if !ok {
		earliest, _ := indexedRange(ctx, api.backend)
		return nil, prunedError(errBlockReceiptsPruned, height, earliest)
	}
	blockHash := block.Hash()
	receipts := make([]map[string]any, len(records))
	for i, record := range records {
		receipts[i] = encodeReceipt(record.TxHash, record.Receipt, blockHash)
	}
	return receipts, nil
}

// resolveReceiptsHeader returns the header blockNrOrHash names. Current-state tags
// name the latest block whose receipts are indexed.
func (api *blockAPI) resolveReceiptsHeader(ctx context.Context, blockNrOrHash ethrpc.BlockNumberOrHash) (utils.Option[abevm.EvmBlockHeader], error) {
	if hash, ok := blockNrOrHash.Hash(); ok {
		found, err := api.backend.HeaderByHash(ctx, hash)
		return found, TranslateBlockError(err, utils.None[int64]())
	}
	number, ok := blockNrOrHash.Number()
	if !ok {
		return utils.None[abevm.EvmBlockHeader](), rpcerr.InvalidParams(errBlockReceiptsNoBlock)
	}
	kind, err := classifyBlockNumber(number)
	if err != nil {
		return utils.None[abevm.EvmBlockHeader](), err
	}
	if kind == headBlock {
		_, latest := indexedRange(ctx, api.backend)
		return fetchHeader(ctx, api.backend, utils.Some(utils.Clamp[int64](latest)))
	}
	height, err := api.requestedBlockHeight(ctx, number)
	if err != nil {
		return utils.None[abevm.EvmBlockHeader](), err
	}
	return fetchHeader(ctx, api.backend, height)
}
