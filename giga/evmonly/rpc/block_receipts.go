package rpc

import (
	"context"
	"errors"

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
	header, err := api.resolveReceiptsHeader(ctx, blockNrOrHash)
	if err != nil || header == nil {
		return nil, err
	}
	height := uint64(header.Height)
	if _, latest := indexedRange(ctx, api.backend); height > latest {
		return nil, nil
	}
	records, err := storedBlockReceiptRecords(api.backend, header.Height)
	if err != nil {
		return nil, err
	}
	// Checked after the read, so a retention floor that rose during it is caught too.
	if earliest, _ := indexedRange(ctx, api.backend); height < earliest {
		return nil, prunedError(errBlockReceiptsPruned, height, earliest)
	}
	blockHash := header.Hash()
	receipts := make([]map[string]any, len(records))
	for i, record := range records {
		receipts[i] = encodeReceipt(record.TxHash, record.Receipt, blockHash)
	}
	return receipts, nil
}

// resolveReceiptsHeader returns the header blockNrOrHash names, or nil
// when there is none. Current-state tags name the latest block whose receipts
// are indexed rather than the committed head.
func (api *blockAPI) resolveReceiptsHeader(ctx context.Context, blockNrOrHash ethrpc.BlockNumberOrHash) (*abevm.EvmBlockHeader, error) {
	if hash, ok := blockNrOrHash.Hash(); ok {
		return resolveHeaderByHash(ctx, api.backend, hash)
	}
	number, ok := blockNrOrHash.Number()
	if !ok {
		return nil, rpcerr.InvalidParams(errBlockReceiptsNoBlock)
	}
	kind, err := classifyBlockNumber(number)
	if err != nil {
		return nil, err
	}
	if kind == headBlock {
		_, latest := indexedRange(ctx, api.backend)
		return fetchHeader(ctx, api.backend, utils.Some(abevm.EvmHeight(latest)))
	}
	height, err := requestedBlockHeight(ctx, api.backend, number)
	if err != nil {
		return nil, err
	}
	return fetchHeader(ctx, api.backend, height)
}
