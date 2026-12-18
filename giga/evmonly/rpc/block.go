package rpc

import (
	"context"
	"errors"
	"fmt"
	"math/big"

	"github.com/holiman/uint256"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
	ethtypes "github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/export"
	"github.com/ethereum/go-ethereum/params"
	ethrpc "github.com/ethereum/go-ethereum/rpc"

	"github.com/sei-protocol/sei-chain/giga/evmonly/rpc/rpcerr"
	receiptdb "github.com/sei-protocol/sei-chain/sei-db/receipt_db"
	receiptmetrics "github.com/sei-protocol/sei-chain/sei-db/receipt_db/metrics"
	abevm "github.com/sei-protocol/sei-chain/sei-tendermint/autobahn/evm"
	"github.com/sei-protocol/sei-chain/sei-tendermint/libs/utils"
)

var errZeroOrNegativeHeight = errors.New("height must be greater than zero")

type prunedBlockError struct {
	error
	height int64
	base   utils.Option[int64]
}

func (e *prunedBlockError) Error() string {
	if base, ok := e.base.Get(); ok {
		return fmt.Sprintf("height is not available (requested height: %d, base height: %d)", e.height, base)
	}
	return fmt.Sprintf("height is not available (requested height: %d)", e.height)
}

func (e *prunedBlockError) Unwrap() error { return e.error }

// TranslateBlockError returns the error a block lookup failed with as the RPC reports it: one naming the pruned
// height when err is abevm.ErrPruned, and err itself otherwise. The height err carries takes precedence over height.
func TranslateBlockError(err error, height utils.Option[int64]) error {
	if !errors.Is(err, abevm.ErrPruned) {
		return err
	}
	base := utils.None[int64]()
	var pruned *abevm.PrunedError
	if errors.As(err, &pruned) {
		height = utils.Some(pruned.Height)
		base = pruned.Base
	}
	if h, ok := height.Get(); ok {
		return rpcerr.ResourceUnavailable(&prunedBlockError{error: err, height: h, base: base})
	}
	return rpcerr.ResourceUnavailable(err)
}

type blockAPI struct {
	backend Backend
}

// GetBlockByNumber returns the block for number, nil for a future height, or an
// error for a pruned height.
func (api *blockAPI) GetBlockByNumber(ctx context.Context, number ethrpc.BlockNumber, fullTx bool) (map[string]any, error) {
	if fullTx {
		block, err := api.resolveBlockByNumber(ctx, number)
		if err != nil || block == nil {
			return nil, err
		}
		return api.encodeFullBlock(ctx, block)
	}
	height, err := api.requestedBlockHeight(ctx, number)
	if err != nil {
		return nil, err
	}
	found, err := fetchBlockResult(ctx, api.backend, height, api.backend.BlockHeaderWithTxHashesByNumber)
	return api.encodeBlockSummary(ctx, found, err)
}

// GetBlockByHash returns the block with the given hash, or nil if hash is unknown.
func (api *blockAPI) GetBlockByHash(ctx context.Context, hash common.Hash, fullTx bool) (map[string]any, error) {
	if fullTx {
		block, err := resolveBlockByHash(ctx, api.backend, hash)
		if err != nil || block == nil {
			return nil, err
		}
		return api.encodeFullBlock(ctx, block)
	}
	found, err := api.backend.BlockHeaderWithTxHashesByHash(ctx, hash)
	return api.encodeBlockSummary(ctx, found, TranslateBlockError(err, utils.None[int64]()))
}

// GetBlockTransactionCountByNumber returns the finalized block's transaction count.
func (api *blockAPI) GetBlockTransactionCountByNumber(ctx context.Context, number ethrpc.BlockNumber) (*hexutil.Uint, error) {
	height, err := api.requestedBlockHeight(ctx, number)
	if err != nil {
		return nil, err
	}
	found, err := fetchBlockResult(ctx, api.backend, height, api.backend.BlockTxCountByNumber)
	return transactionCount(found), err
}

// GetBlockTransactionCountByHash returns the finalized block's transaction count.
func (api *blockAPI) GetBlockTransactionCountByHash(ctx context.Context, hash common.Hash) (*hexutil.Uint, error) {
	found, err := api.backend.BlockTxCountByHash(ctx, hash)
	return transactionCount(found), TranslateBlockError(err, utils.None[int64]())
}

// GetTransactionByBlockNumberAndIndex returns the transaction at index in the
// block for number, as eth_getBlockByNumber with full transactions lists it. It
// returns nil for a future height or an index past the end of the block, and an
// error for a pruned height.
func (api *blockAPI) GetTransactionByBlockNumberAndIndex(ctx context.Context, number ethrpc.BlockNumber, index hexutil.Uint) (*export.RPCTransaction, error) {
	block, err := api.resolveBlockByNumber(ctx, number)
	if err != nil || block == nil {
		return nil, err
	}
	return api.transactionAtIndex(ctx, block, index)
}

// GetTransactionByBlockHashAndIndex returns the transaction at index in the
// block with the given hash, as eth_getBlockByHash with full transactions lists
// it. It returns nil if hash is unknown or index is past the end of the block.
func (api *blockAPI) GetTransactionByBlockHashAndIndex(ctx context.Context, hash common.Hash, index hexutil.Uint) (*export.RPCTransaction, error) {
	block, err := resolveBlockByHash(ctx, api.backend, hash)
	if err != nil || block == nil {
		return nil, err
	}
	return api.transactionAtIndex(ctx, block, index)
}

// transactionAtIndex renders the transaction at index in block, or returns nil
// if index is past the end of the block.
func (api *blockAPI) transactionAtIndex(ctx context.Context, block *abevm.EvmBlock, index hexutil.Uint) (*export.RPCTransaction, error) {
	i, ok := utils.SafeCast[int](uint(index))
	if !ok || i >= len(block.Txs) {
		return nil, nil
	}
	baseFee, err := executionBaseFee(ctx, api.backend, block)
	if err != nil {
		return nil, err
	}
	return api.rpcTransaction(ctx, block, i, block.Timestamp.Unix(), baseFee, api.backend.EvmChainConfig())
}

func transactionCount(found utils.Option[uint]) *hexutil.Uint {
	count, ok := found.Get()
	if !ok {
		return nil
	}
	value := hexutil.Uint(count)
	return &value
}

// resolveBlockByHash returns the block with the given hash, or a nil block if
// hash is unknown.
func resolveBlockByHash(ctx context.Context, backend Backend, hash common.Hash) (*abevm.EvmBlock, error) {
	found, err := backend.BlockByHash(ctx, hash)
	if err != nil {
		return nil, TranslateBlockError(err, utils.None[int64]())
	}
	block, ok := found.Get()
	if !ok {
		return nil, nil
	}
	return block, nil
}

// resolveBlockByNumber returns the block number names, with earliest and 0x0 naming the earliest
// block served. It returns a nil block for a future height, and abevm.ErrPruned for a height
// neither this node nor the archive holds.
func (api *blockAPI) resolveBlockByNumber(ctx context.Context, number ethrpc.BlockNumber) (*abevm.EvmBlock, error) {
	height, err := api.requestedBlockHeight(ctx, number)
	if err != nil {
		return nil, err
	}
	return fetchBlock(ctx, api.backend, height)
}

func (api *blockAPI) requestedBlockHeight(ctx context.Context, number ethrpc.BlockNumber) (utils.Option[int64], error) {
	kind, err := classifyBlockNumber(number)
	if err != nil {
		return utils.None[int64](), err
	}
	switch kind {
	case headBlock:
		return pinnedHead(ctx), nil
	case earliestBlock:
		return utils.Some(earliestHeight(ctx, api.backend)), nil
	default:
		return utils.Some(number.Int64()), nil
	}
}

// fetchBlock returns the block at height, or the latest committed block when height is omitted.
// It returns nil for an unknown height, and a resource unavailable error for a pruned height.
func fetchBlock(ctx context.Context, backend Backend, height utils.Option[int64]) (*abevm.EvmBlock, error) {
	found, err := fetchBlockResult(ctx, backend, height, backend.BlockByNumber)
	return found.Or(nil), err
}

// fetchHeader returns the finalized header at height, or the latest when omitted.
func fetchHeader(ctx context.Context, backend Backend, height utils.Option[int64]) (utils.Option[abevm.EvmBlockHeader], error) {
	return fetchBlockResult(ctx, backend, height, backend.HeaderByNumber)
}

func fetchBlockResult[T any](
	ctx context.Context,
	backend Backend,
	height utils.Option[int64],
	lookup func(context.Context, utils.Option[abevm.EvmHeight]) (utils.Option[T], error),
) (utils.Option[T], error) {
	found, err := lookupBlockByNumber(ctx, backend, height, lookup)
	if errors.Is(err, errZeroOrNegativeHeight) {
		return utils.None[T](), nil
	}
	return found, err
}

// executionBlockAt returns the execution context of the block at height. Block 0, which no store
// holds, carries only its number and a zero base fee.
func executionBlockAt(ctx context.Context, backend Backend, height int64) (abevm.EvmBlockHeader, error) {
	if height == 0 {
		return abevm.EvmBlockHeader{}, nil
	}
	found, err := fetchHeader(ctx, backend, utils.Some(height))
	if err != nil {
		return abevm.EvmBlockHeader{}, err
	}
	header, ok := found.Get()
	if !ok {
		return abevm.EvmBlockHeader{}, rpcerr.ResourceNotFound(fmt.Errorf("%w: %d", errBlockNotFound, height))
	}
	return executionBlockHeader(ctx, backend, header)
}

func executionBaseFee(ctx context.Context, backend Backend, block *abevm.EvmBlock) (*big.Int, error) {
	header, err := executionBlockHeader(ctx, backend, block.EvmBlockHeader)
	if err != nil {
		return nil, err
	}
	return header.BaseFee.ToBig(), nil
}

// executionBlockHeader fills execution fields for blocks written before headers were persisted.
func executionBlockHeader(ctx context.Context, backend Backend, header abevm.EvmBlockHeader) (abevm.EvmBlockHeader, error) {
	height, ok := utils.SafeCast[int64](header.Height)
	if !ok {
		return abevm.EvmBlockHeader{}, fmt.Errorf("block height %d exceeds int64 range", header.Height)
	}
	if header.GasLimit == 0 {
		header.GasLimit = backend.EvmGasLimit()
		baseFee, err := blockBaseFee(ctx, backend, height)
		if err != nil {
			return abevm.EvmBlockHeader{}, err
		}
		fee, overflow := uint256.FromBig(baseFee)
		if fee == nil || overflow || baseFee.Sign() < 0 {
			return abevm.EvmBlockHeader{}, fmt.Errorf("invalid base fee for block %d: %v", height, baseFee)
		}
		header.BaseFee = *fee
	}
	return header, nil
}

func executionHeader(ctx context.Context, backend Backend, block abevm.EvmBlockHeader) (*ethtypes.Header, error) {
	header, err := executionBlockHeader(ctx, backend, block)
	if err != nil {
		return nil, err
	}
	return &ethtypes.Header{
		ParentHash: header.ParentHash, Number: new(big.Int).SetUint64(uint64(header.Height)), GasLimit: header.GasLimit,
		Time: header.Timestamp.Unix(), Difficulty: new(big.Int), BaseFee: header.BaseFee.ToBig(), MixDigest: header.PrevRandao(),
	}, nil
}

// encodeFullBlock renders an eth_getBlockBy* response with full transactions.
func (api *blockAPI) encodeFullBlock(ctx context.Context, block *abevm.EvmBlock) (map[string]any, error) {
	header, err := blockResponseHeader(ctx, api.backend, block.EvmBlockHeader)
	if err != nil {
		return nil, err
	}
	transactions := make([]any, len(block.Txs))
	baseFee := header.BaseFee.ToBig()
	chainConfig := api.backend.EvmChainConfig()
	var size uint64
	for i, raw := range block.Txs {
		result, err := api.rpcTransaction(ctx, block, i, header.Timestamp.Unix(), baseFee, chainConfig)
		if err != nil {
			return nil, err
		}
		transactions[i] = result
		size += uint64(len(raw)) //nolint:gosec // Slice lengths are non-negative.
	}
	result := blockFields(header, size, transactions)
	result["totalDifficulty"] = (*hexutil.Big)(big.NewInt(0)) // inapplicable to Sei
	return result, nil
}

func (api *blockAPI) encodeBlockSummary(ctx context.Context, found utils.Option[abevm.EvmBlockHeaderWithTxHashes], err error) (map[string]any, error) {
	block, ok := found.Get()
	if err != nil || !ok {
		return nil, err
	}
	header, err := blockResponseHeader(ctx, api.backend, block.EvmBlockHeader)
	if err != nil {
		return nil, err
	}
	transactions := make([]any, len(block.TxHashes))
	for i, hash := range block.TxHashes {
		transactions[i] = hash
	}
	return blockFields(header, block.TxBytes, transactions), nil
}

func blockFields(header abevm.EvmBlockHeader, size uint64, transactions any) map[string]any {
	result := headerFields(header)
	result["size"] = hexutil.Uint64(size)
	result["uncles"] = []common.Hash{} // inapplicable to Sei
	result["transactions"] = transactions
	return result
}

// rpcTransaction renders the transaction at index in block as a full
// eth_getBlockBy* transaction entry, taking its sender from the chain's record
// of the transaction when the signature does not resolve one.
func (api *blockAPI) rpcTransaction(ctx context.Context, block *abevm.EvmBlock, index int, blockUnix uint64, baseFee *big.Int, chainConfig *params.ChainConfig) (*export.RPCTransaction, error) {
	number, ok := utils.SafeCast[int64](block.Height)
	if !ok {
		return nil, fmt.Errorf("block height %d exceeds int64 range", block.Height)
	}
	ethtx, err := decodeBlockTx(block.Txs[index], number, index)
	if err != nil {
		return nil, err
	}
	result := export.NewRPCTransaction(ethtx, block.Hash(), uint64(number), blockUnix, uint64(index), baseFee, chainConfig) //nolint:gosec // G115: number is a validated block height.
	if result.From == (common.Address{}) {
		// The signature did not resolve a sender, an edge case for some legacy transaction shapes.
		found, err := transactionByHash(ctx, api.backend, ethtx.Hash())
		if err != nil {
			return nil, fmt.Errorf("read the sender of the transaction at block %d index %d: %w", number, index, err)
		}
		if tx, ok := found.Get(); ok {
			result.From = tx.Sender
		}
	}
	return result, nil
}

// blockResponseHeader fills gas and bloom for blocks written without header metadata.
func blockResponseHeader(ctx context.Context, backend Backend, ref abevm.EvmBlockHeader) (abevm.EvmBlockHeader, error) {
	header, err := executionBlockHeader(ctx, backend, ref)
	if err != nil {
		return abevm.EvmBlockHeader{}, err
	}
	if ref.TxRoot == (common.Hash{}) {
		header.GasUsed, header.LogsBloom, err = blockTotals(ctx, backend, ref.Height)
	}
	return header, err
}

// headerFields returns the Ethereum JSON fields of header.
func headerFields(header abevm.EvmBlockHeader) map[string]any {
	return map[string]any{
		"number":           (*hexutil.Big)(new(big.Int).SetUint64(uint64(header.Height))),
		"hash":             header.Hash(),
		"parentHash":       rpcParentHash(header),
		"nonce":            ethtypes.BlockNonce{}, // inapplicable to Sei
		"mixHash":          header.PrevRandao(),
		"sha3Uncles":       ethtypes.EmptyUncleHash, // inapplicable to Sei
		"logsBloom":        header.LogsBloom,
		"stateRoot":        common.Hash{},
		"miner":            common.Address{},
		"difficulty":       (*hexutil.Big)(big.NewInt(0)), // inapplicable to Sei
		"extraData":        hexutil.Bytes{},               // inapplicable to Sei
		"gasLimit":         hexutil.Uint64(header.GasLimit),
		"gasUsed":          hexutil.Uint64(header.GasUsed),
		"timestamp":        hexutil.Uint64(header.Timestamp.Unix()),
		"milliTimestamp":   hexutil.Uint64(header.Timestamp.UnixMilli()),
		"transactionsRoot": header.TxRoot,
		"receiptsRoot":     common.Hash{},
		"baseFeePerGas":    (*hexutil.Big)(header.BaseFee.ToBig()),
	}
}

// rpcParentHash returns the EVM identifier of the parent of header.
func rpcParentHash(header abevm.EvmBlockHeader) common.Hash {
	if header.Height == 0 || header.ParentHash == (common.Hash{}) {
		return common.Hash{}
	}
	return (abevm.EvmBlockHeader{Height: header.Height - 1}).Hash()
}

// blockTotals reads the gas total and bloom for a block with no persisted header.
func blockTotals(ctx context.Context, backend Backend, height abevm.EvmHeight) (uint64, ethtypes.Bloom, error) {
	if _, ok := utils.SafeCast[int64](height); !ok {
		return 0, ethtypes.Bloom{}, fmt.Errorf("block height %d exceeds int64 range", height)
	}

	if head, ok := backend.LatestReceiptVersion().Get(); !ok || height > head {
		return 0, ethtypes.Bloom{}, nil
	}
	stats, err := backend.GetBlockStats(ctx, height)
	switch {
	case errors.Is(err, receiptdb.ErrNotFound):
		return 0, ethtypes.Bloom{}, nil
	case errors.Is(err, receiptdb.ErrBlockStatsNotSupported):
		found, err := backend.GetBlockReceipts(ctx, height)
		if err != nil {
			return 0, ethtypes.Bloom{}, fmt.Errorf("read receipts for block %d: %w", height, err)
		}
		records := found.Or(nil)
		return receiptmetrics.ComputeBlockStats(records, nil).TotalGasUsed, receiptmetrics.LogsBloom(records), nil
	case err != nil:
		return 0, ethtypes.Bloom{}, fmt.Errorf("read block stats for block %d: %w", height, err)
	}
	bloom, err := backend.BlockBloom(ctx, height)
	if err != nil {
		return 0, ethtypes.Bloom{}, fmt.Errorf("read logs bloom for block %d: %w", height, err)
	}
	return stats.TotalGasUsed, bloom, nil
}

// loadBackendBlock returns a block or an error identifying an invalid, future, or pruned height.
func loadBackendBlock(ctx context.Context, backend Backend, height utils.Option[int64]) (*abevm.EvmBlock, error) {
	found, err := lookupBlockByNumber(ctx, backend, height, backend.BlockByNumber)
	if err != nil {
		return nil, err
	}
	block, ok := found.Get()
	if !ok {
		return nil, errBlockAboveHead
	}
	return block, nil
}

func lookupBlockByNumber[T any](
	ctx context.Context,
	backend Backend,
	height utils.Option[int64],
	lookup func(context.Context, utils.Option[abevm.EvmHeight]) (utils.Option[T], error),
) (utils.Option[T], error) {
	if h, ok := height.Get(); ok && h <= 0 {
		return utils.None[T](), rpcerr.InvalidParams(fmt.Errorf("%w (requested height: %d)", errZeroOrNegativeHeight, h))
	}
	found, err := lookup(ctx, height.Map(utils.Clamp[abevm.EvmHeight]))
	if errors.Is(err, abevm.ErrPruned) && !height.IsPresent() {
		height = utils.Some(backend.EvmBlockNumber().Load())
	}
	return found, TranslateBlockError(err, height)
}
