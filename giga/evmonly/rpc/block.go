package rpc

import (
	"context"
	"errors"
	"fmt"
	"math"
	"math/big"

	"github.com/holiman/uint256"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/bitutil"
	"github.com/ethereum/go-ethereum/common/hexutil"
	ethtypes "github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/export"
	"github.com/ethereum/go-ethereum/params"
	ethrpc "github.com/ethereum/go-ethereum/rpc"

	"github.com/sei-protocol/sei-chain/giga/evmonly/rpc/rpcerr"
	receiptdb "github.com/sei-protocol/sei-chain/sei-db/receipt_db"
	receiptmetrics "github.com/sei-protocol/sei-chain/sei-db/receipt_db/metrics"
	abapp "github.com/sei-protocol/sei-chain/sei-tendermint/autobahn/app"
	abevm "github.com/sei-protocol/sei-chain/sei-tendermint/autobahn/evm"
	"github.com/sei-protocol/sei-chain/sei-tendermint/libs/utils"
	evmtypes "github.com/sei-protocol/sei-chain/x/evm/types"
)

var errZeroOrNegativeHeight = errors.New("height must be greater than zero")

type prunedBlockError struct {
	error
	height abevm.EvmHeight
	base   utils.Option[abevm.EvmHeight]
}

func (e *prunedBlockError) Error() string {
	if base, ok := e.base.Get(); ok {
		return fmt.Sprintf("height is not available (requested height: %d, base height: %d)", e.height, base)
	}
	return fmt.Sprintf("height is not available (requested height: %d)", e.height)
}

func (e *prunedBlockError) Unwrap() error { return e.error }

// translateBlockError returns the RPC error for a backend block lookup failure.
func translateBlockError(err error, height utils.Option[abevm.EvmHeight]) error {
	if !errors.Is(err, abevm.ErrPruned) {
		return err
	}
	base := utils.None[abevm.EvmHeight]()
	var pruned *abapp.PrunedError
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
func (api blockAPI) GetBlockByNumber(ctx context.Context, number ethrpc.BlockNumber, fullTx bool) (map[string]any, error) {
	height, err := api.requestedBlockHeight(ctx, number)
	if err != nil {
		return nil, err
	}
	if fullTx {
		found, err := api.fetchBlock(ctx, height)
		block, ok := found.Get()
		if err != nil || !ok {
			return nil, err
		}
		return api.encodeFullBlock(ctx, block)
	}

	if err := validateBlockLookupHeight(height); err != nil {
		return nil, ignoreMissingBlockError(err)
	}
	summary, err := api.backend.BlockHeaderWithTxHashesByNumber(ctx, height)
	if err != nil {
		return nil, translateBlockError(ignoreMissingBlockError(err), height)
	}
	return api.encodeBlockWithTxHashes(ctx, summary)
}

// GetBlockByHash returns the block with the given hash, or nil if hash is unknown.
func (api blockAPI) GetBlockByHash(ctx context.Context, hash common.Hash, fullTx bool) (map[string]any, error) {
	if fullTx {
		found, err := api.backend.BlockByHash(ctx, hash)
		block, ok := found.Get()
		if err != nil || !ok {
			return nil, translateBlockError(err, utils.None[abevm.EvmHeight]())
		}
		return api.encodeFullBlock(ctx, block)
	}

	summary, err := api.backend.BlockHeaderWithTxHashesByHash(ctx, hash)
	if err != nil {
		return nil, translateBlockError(err, utils.None[abevm.EvmHeight]())
	}
	return api.encodeBlockWithTxHashes(ctx, summary)
}

// GetBlockTransactionCountByNumber returns the number of transactions in the
// block for number, nil for a future height, or an error for a pruned height.
func (api blockAPI) GetBlockTransactionCountByNumber(ctx context.Context, number ethrpc.BlockNumber) (*hexutil.Uint, error) {
	height, err := api.requestedBlockHeight(ctx, number)
	if err != nil {
		return nil, err
	}
	if err := validateBlockLookupHeight(height); err != nil {
		return nil, ignoreMissingBlockError(err)
	}
	count, err := api.backend.BlockTxCountByNumber(ctx, height)
	if err != nil {
		return nil, translateBlockError(ignoreMissingBlockError(err), height)
	}
	n, ok := count.Get()
	if !ok {
		return nil, nil
	}
	value := hexutil.Uint(n)
	return &value, nil
}

// GetBlockTransactionCountByHash returns the number of transactions in the
// block with the given hash, or nil if hash is unknown.
func (api blockAPI) GetBlockTransactionCountByHash(ctx context.Context, hash common.Hash) (*hexutil.Uint, error) {
	count, err := api.backend.BlockTxCountByHash(ctx, hash)
	if err != nil {
		return nil, translateBlockError(err, utils.None[abevm.EvmHeight]())
	}
	n, ok := count.Get()
	if !ok {
		return nil, nil
	}
	value := hexutil.Uint(n)
	return &value, nil
}

// GetTransactionByBlockNumberAndIndex returns the transaction at index in the
// block for number, as eth_getBlockByNumber with full transactions lists it. It
// returns nil for a future height or an index past the end of the block, and an
// error for a pruned height.
func (api blockAPI) GetTransactionByBlockNumberAndIndex(ctx context.Context, number ethrpc.BlockNumber, index hexutil.Uint) (*export.RPCTransaction, error) {
	height, err := api.requestedBlockHeight(ctx, number)
	if err != nil {
		return nil, err
	}
	found, err := api.fetchBlock(ctx, height)
	block, ok := found.Get()
	if err != nil || !ok {
		return nil, err
	}
	return api.transactionAtIndex(ctx, block, index)
}

// GetTransactionByBlockHashAndIndex returns the transaction at index in the
// block with the given hash, as eth_getBlockByHash with full transactions lists
// it. It returns nil if hash is unknown or index is past the end of the block.
func (api blockAPI) GetTransactionByBlockHashAndIndex(ctx context.Context, hash common.Hash, index hexutil.Uint) (*export.RPCTransaction, error) {
	found, err := api.backend.BlockByHash(ctx, hash)
	block, ok := found.Get()
	if err != nil || !ok {
		return nil, translateBlockError(err, utils.None[abevm.EvmHeight]())
	}
	return api.transactionAtIndex(ctx, block, index)
}

// transactionAtIndex renders the transaction at index in block, or returns nil
// if index is past the end of the block.
func (api blockAPI) transactionAtIndex(ctx context.Context, block *abevm.EvmBlock, index hexutil.Uint) (*export.RPCTransaction, error) {
	i, ok := utils.SafeCast[int](uint(index))
	if !ok || i >= len(block.Txs) {
		return nil, nil
	}
	header, err := api.executionBlockHeader(ctx, block.EvmBlockHeader)
	if err != nil {
		return nil, err
	}
	return api.rpcTransaction(ctx, block, block.Hash(), i, header.Timestamp.Unix(), header.BaseFee.ToBig(), api.backend.EvmChainConfig())
}

// requestedBlockHeight resolves number, with earliest and 0x0 naming the earliest retained block.
func (api blockAPI) requestedBlockHeight(ctx context.Context, number ethrpc.BlockNumber) (utils.Option[abevm.EvmHeight], error) {
	kind, err := classifyBlockNumber(number)
	if err != nil {
		return utils.None[abevm.EvmHeight](), err
	}
	switch kind {
	case headBlock:
		return pinnedHead(ctx), nil
	case earliestBlock:
		return utils.Some(earliestRetainedHeight(api.backend)), nil
	default:
		return utils.Some(abevm.EvmHeight(number)), nil //nolint:gosec // The number was classified above.
	}
}

func (api blockAPI) fetchHeader(ctx context.Context, height utils.Option[abevm.EvmHeight]) (utils.Option[abevm.EvmBlockHeader], error) {
	if err := validateBlockLookupHeight(height); err != nil {
		return utils.None[abevm.EvmBlockHeader](), ignoreMissingBlockError(err)
	}
	found, err := api.backend.HeaderByNumber(ctx, height)
	if err != nil {
		return utils.None[abevm.EvmBlockHeader](), translateBlockError(ignoreMissingBlockError(err), height)
	}
	return found, nil
}

// fetchBlock returns the block at height, or the latest committed block when height is omitted.
// It returns None for an unknown height, and a resource unavailable error for a pruned height.
func (api blockAPI) fetchBlock(ctx context.Context, height utils.Option[abevm.EvmHeight]) (utils.Option[*abevm.EvmBlock], error) {
	if err := validateBlockLookupHeight(height); err != nil {
		return utils.None[*abevm.EvmBlock](), ignoreMissingBlockError(err)
	}
	found, err := api.backend.BlockByNumber(ctx, height)
	if err != nil {
		return utils.None[*abevm.EvmBlock](), translateBlockError(ignoreMissingBlockError(err), height)
	}
	return found, nil
}

// executionBlockAt returns the execution header of the block at height.
func (api blockAPI) executionBlockAt(ctx context.Context, height abevm.EvmHeight) (abevm.EvmBlockHeader, error) {
	if height == 0 {
		return abevm.EvmBlockHeader{}, nil
	}
	found, err := api.fetchHeader(ctx, utils.Some(height))
	if err != nil {
		return abevm.EvmBlockHeader{}, err
	}
	header, ok := found.Get()
	if !ok {
		return abevm.EvmBlockHeader{}, rpcerr.ResourceNotFound(fmt.Errorf("%w: %d", errBlockNotFound, height))
	}
	return api.executionBlockHeader(ctx, header)
}

// executionBlockHeader fills execution fields for blocks written before headers were persisted.
func (api blockAPI) executionBlockHeader(ctx context.Context, header abevm.EvmBlockHeader) (abevm.EvmBlockHeader, error) {
	if header.Height > math.MaxInt64 {
		return abevm.EvmBlockHeader{}, fmt.Errorf("block height %d exceeds int64 range", header.Height)
	}
	if header.GasLimit != 0 {
		return header, nil
	}
	header.GasLimit = api.backend.EvmGasLimit()
	baseFee, err := blockBaseFee(ctx, api.backend, header.Height)
	if err != nil {
		return abevm.EvmBlockHeader{}, err
	}
	fee, overflow := uint256.FromBig(baseFee)
	if fee == nil || overflow || baseFee.Sign() < 0 {
		return abevm.EvmBlockHeader{}, fmt.Errorf("invalid base fee for block %d: %v", header.Height, baseFee)
	}
	header.BaseFee = *fee
	return header, nil
}

// encodeFullBlock renders an eth_getBlockBy* response with full transactions.
func (api blockAPI) encodeFullBlock(ctx context.Context, block *abevm.EvmBlock) (map[string]any, error) {
	header, err := api.blockResponseHeader(ctx, block.EvmBlockHeader)
	if err != nil {
		return nil, err
	}
	blockUnix, baseFee := header.Timestamp.Unix(), header.BaseFee.ToBig()
	blockHash := block.Hash()
	transactions := make([]any, len(block.Txs))
	chainConfig := api.backend.EvmChainConfig()
	var size uint64
	for i, raw := range block.Txs {
		result, err := api.rpcTransaction(ctx, block, blockHash, i, blockUnix, baseFee, chainConfig)
		if err != nil {
			return nil, err
		}
		transactions[i] = result
		size += uint64(len(raw)) //nolint:gosec // Transaction lengths are non-negative.
	}
	return blockFields(header, blockHash, size, transactions, true), nil
}

func (api blockAPI) encodeBlockWithTxHashes(ctx context.Context, found utils.Option[receiptdb.EvmBlockHeaderWithTxHashes]) (map[string]any, error) {
	block, ok := found.Get()
	if !ok {
		return nil, nil
	}
	header, err := api.blockResponseHeader(ctx, block.EvmBlockHeader)
	if err != nil {
		return nil, err
	}
	hashes := block.TxHashes
	if hashes == nil {
		hashes = []common.Hash{}
	}
	return blockFields(header, block.Hash(), block.TxBytes, hashes, false), nil
}

func blockFields(header abevm.EvmBlockHeader, hash common.Hash, size uint64, transactions any, fullTx bool) map[string]any {
	result := headerFields(header, hash)
	result["size"] = hexutil.Uint64(size)
	result["uncles"] = []common.Hash{} // inapplicable to Sei
	result["transactions"] = transactions
	if fullTx {
		result["totalDifficulty"] = (*hexutil.Big)(big.NewInt(0)) // inapplicable to Sei
	}
	return result
}

// rpcTransaction renders the transaction at index in block as a full
// eth_getBlockBy* transaction entry, taking its sender from the stored receipt
// when the signature does not resolve one.
func (api blockAPI) rpcTransaction(ctx context.Context, block *abevm.EvmBlock, blockHash common.Hash, index int, blockUnix uint64, baseFee *big.Int, chainConfig *params.ChainConfig) (*export.RPCTransaction, error) {
	number := block.Height
	ethtx, err := decodeBlockTx(block.Txs[index], number, index)
	if err != nil {
		return nil, err
	}
	stored, err := api.receiptFor(ctx, ethtx.Hash())
	if err != nil {
		return nil, fmt.Errorf("read transaction receipt at block %d index %d: %w", number, index, err)
	}
	result := export.NewRPCTransaction(ethtx, blockHash, uint64(number), blockUnix, uint64(index), baseFee, chainConfig) //nolint:gosec // G115: number is a validated block height.
	if stored != nil {
		replaceFrom(result, stored)
	}
	return result, nil
}

// blockResponseHeader fills gas and bloom for blocks written without EVM metadata.
func (api blockAPI) blockResponseHeader(ctx context.Context, ref abevm.EvmBlockHeader) (abevm.EvmBlockHeader, error) {
	header, err := api.executionBlockHeader(ctx, ref)
	if err != nil {
		return abevm.EvmBlockHeader{}, err
	}
	if ref.GasLimit == 0 {
		header.GasUsed, header.LogsBloom, err = api.blockTotals(ctx, ref.Height)
	}
	return header, err
}

// headerFields returns the Ethereum JSON fields of header.
func headerFields(header abevm.EvmBlockHeader, hash common.Hash) map[string]any {
	return map[string]any{
		"number":           (*hexutil.Big)(new(big.Int).SetUint64(uint64(header.Height))),
		"hash":             hash,
		"parentHash":       header.ParentHash,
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

// receiptFor returns hash's stored receipt, or nil with a nil error when no
// receipt is stored for it.
func (api blockAPI) receiptFor(ctx context.Context, hash common.Hash) (*evmtypes.Receipt, error) {
	stored, err := api.backend.GetReceipt(ctx, hash)
	if errors.Is(err, receiptdb.ErrNotFound) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return stored, nil
}

// blockTotals returns block's gas total and the union of its receipts' logs blooms, taking the gas
// total from the block's stored stats when it has them. Both are zero when the store does not cover block.
func (api blockAPI) blockTotals(ctx context.Context, height abevm.EvmHeight) (uint64, ethtypes.Bloom, error) {
	// The totals cover this lane's block; superblocks merging lanes would need
	// combined totals instead.
	if height > math.MaxInt64 {
		return 0, ethtypes.Bloom{}, fmt.Errorf("block height %d exceeds int64 range", height)
	}
	if head, ok := api.backend.LatestReceiptVersion().Get(); !ok || height > head || height < api.backend.EarliestReceiptVersion() {
		return 0, ethtypes.Bloom{}, nil
	}
	stats, err := api.backend.GetBlockStats(ctx, height)
	statsRecorded := err == nil
	switch {
	case statsRecorded, errors.Is(err, receiptdb.ErrBlockStatsNotSupported):
	case errors.Is(err, receiptdb.ErrNotFound):
		// Pruned between the version check and the read.
		return 0, ethtypes.Bloom{}, nil
	default:
		return 0, ethtypes.Bloom{}, fmt.Errorf("read block stats for block %d: %w", height, err)
	}
	records, err := storedBlockReceiptRecords(api.backend, height)
	if err != nil {
		return 0, ethtypes.Bloom{}, err
	}
	gasUsed := stats.TotalGasUsed
	if !statsRecorded {
		gasUsed = receiptmetrics.ComputeBlockStats(records, nil).TotalGasUsed
	}
	var bloom ethtypes.Bloom
	for _, record := range records {
		if record.Receipt != nil {
			bitutil.ORBytes(bloom[:], bloom[:], record.Receipt.LogsBloom)
		}
	}
	return gasUsed, bloom, nil
}

func validateBlockLookupHeight(height utils.Option[abevm.EvmHeight]) error {
	if h, ok := height.Get(); ok && h == 0 {
		return rpcerr.InvalidParams(fmt.Errorf("%w (requested height: %d)", errZeroOrNegativeHeight, h))
	}
	return nil
}

func ignoreMissingBlockError(err error) error {
	if errors.Is(err, errBlockAboveHead) || errors.Is(err, errZeroOrNegativeHeight) {
		return nil
	}
	return err
}
