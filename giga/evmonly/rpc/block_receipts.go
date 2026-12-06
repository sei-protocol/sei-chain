package rpc

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"

	ethrpc "github.com/ethereum/go-ethereum/rpc"

	abevm "github.com/sei-protocol/sei-chain/sei-tendermint/autobahn/evm"
	"github.com/sei-protocol/sei-chain/sei-tendermint/libs/utils"
)

var (
	errBlockReceiptsNoBlock = errors.New("eth_getBlockReceipts requires a block number or hash")
	errBlockReceiptsPruned  = errors.New("eth_getBlockReceipts block receipts are pruned")
	// errBlockReceiptsLoadAborted is what readers waiting on a load that panicked observe.
	errBlockReceiptsLoadAborted = errors.New("eth_getBlockReceipts load aborted")
)

// GetBlockReceipts returns the receipts stored for a finalized block, in
// transaction index order. It returns nil for an unknown hash, a future
// height, or a block whose receipts are not yet
// indexed, and an error for a pruned height or pruned receipts. Current-state
// tags resolve to the latest block whose receipts are indexed. Each receipt is
// encoded as eth_getTransactionReceipt encodes it.
func (api *blockAPI) GetBlockReceipts(ctx context.Context, blockNrOrHash ethrpc.BlockNumberOrHash) (json.RawMessage, error) {
	block, err := api.resolveReceiptsBlock(ctx, blockNrOrHash)
	if err != nil || block == nil {
		return nil, err
	}
	height := uint64(block.Height)
	if _, latest := indexedRange(ctx, api.backend, api.store); height > latest {
		return nil, nil
	}
	// Receipts of a finalized block never change, so every reader of a block shares one encoding.
	encoded, err := api.receipts.get(ctx, block.Hash, func() (json.RawMessage, error) {
		records, err := blockReceiptRecords(ctx, api.store, block)
		if err != nil {
			return nil, err
		}
		// Encoding receipts directly costs a fraction of marshalling one map per receipt.
		return appendBlockReceiptsJSON(make([]byte, 0, blockReceiptsJSONLen(records)), records, block.Hash), nil
	})
	if err != nil {
		return nil, err
	}
	// Checked after the read, so a retention floor that rose during it is caught too.
	if earliest, _ := indexedRange(ctx, api.backend, api.store); height < earliest {
		return nil, fmt.Errorf("%w: block %d; earliest available block is %d", errBlockReceiptsPruned, height, earliest)
	}
	return encoded, nil
}

// resolveReceiptsBlock returns the block blockNrOrHash names, or a nil block
// when there is none. Current-state tags name the latest block whose receipts
// are indexed rather than the committed head.
func (api *blockAPI) resolveReceiptsBlock(ctx context.Context, blockNrOrHash ethrpc.BlockNumberOrHash) (*abevm.EvmBlock, error) {
	if hash, ok := blockNrOrHash.Hash(); ok {
		return api.resolveBlockByHash(ctx, hash)
	}
	number, ok := blockNrOrHash.Number()
	if !ok {
		return nil, &invalidParamsError{error: errBlockReceiptsNoBlock}
	}
	kind, err := classifyBlockNumber(number)
	if err != nil {
		return nil, err
	}
	if kind == headBlock {
		_, latest := indexedRange(ctx, api.backend, api.store)
		return api.fetchBlock(ctx, utils.Some(int64(latest))) //nolint:gosec // G115: an indexed height fits in int64.
	}
	return api.resolveBlockByNumber(ctx, number)
}
