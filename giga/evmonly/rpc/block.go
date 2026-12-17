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
	receipttypes "github.com/sei-protocol/sei-chain/sei-db/receipt_db/types"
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

// indexedBlockReader serves block responses using the local receipt index.
type indexedBlockReader interface {
	IndexedBlockHeaderByNumber(context.Context, utils.Option[abevm.EvmHeight]) (utils.Option[abevm.EvmBlockHeader], error)
	IndexedBlockHeaderByHash(context.Context, common.Hash) (utils.Option[abevm.EvmBlockHeader], error)
	BlockTxCount(context.Context, abevm.EvmBlockHeader) (utils.Option[uint32], error)
	BlockHeaderWithTxHashes(context.Context, abevm.EvmBlockHeader) (utils.Option[receiptdb.EvmBlockHeaderWithTxHashes], error)
}

// GetBlockByNumber returns the block for number, nil for a future height, or an
// error for a pruned height.
func (api *blockAPI) GetBlockByNumber(ctx context.Context, number ethrpc.BlockNumber, fullTx bool) (map[string]any, error) {
	return api.getBlock(ctx, ethrpc.BlockNumberOrHashWithNumber(number), fullTx)
}

// GetBlockByHash returns the block with the given hash, or nil if hash is unknown.
func (api *blockAPI) GetBlockByHash(ctx context.Context, hash common.Hash, fullTx bool) (map[string]any, error) {
	return api.getBlock(ctx, ethrpc.BlockNumberOrHashWithHash(hash, false), fullTx)
}

func (api *blockAPI) getBlock(ctx context.Context, selector ethrpc.BlockNumberOrHash, fullTx bool) (map[string]any, error) {
	var resolved utils.Option[abevm.EvmHeight]
	if indexed, ok := api.backend.(indexedBlockReader); ok && !fullTx {
		found, err := indexedHeaderForBlockQuery(ctx, api.backend, indexed, selector)
		if err != nil {
			return nil, err
		}
		if header, ok := found.Get(); ok {
			summary, err := indexed.BlockHeaderWithTxHashes(ctx, header)
			if err != nil {
				return nil, err
			}
			if block, ok := summary.Get(); ok {
				transactions := block.TxHashes
				if transactions == nil {
					transactions = []common.Hash{}
				}
				return blockFields(block.EvmBlockHeader, block.Hash(), block.TxBytes, transactions, false), nil
			}
			resolved = utils.Some(header.Height)
		}
	}

	block, err := api.fullBlockForQuery(ctx, selector, resolved)
	if err != nil || block == nil {
		return nil, err
	}
	return api.encodeBlock(ctx, block, fullTx)
}

// GetBlockTransactionCountByNumber returns the number of transactions in the
// block for number, nil for a future height, or an error for a pruned height.
func (api *blockAPI) GetBlockTransactionCountByNumber(ctx context.Context, number ethrpc.BlockNumber) (*hexutil.Uint, error) {
	return api.blockTransactionCount(ctx, ethrpc.BlockNumberOrHashWithNumber(number))
}

// GetBlockTransactionCountByHash returns the number of transactions in the
// block with the given hash, or nil if hash is unknown.
func (api *blockAPI) GetBlockTransactionCountByHash(ctx context.Context, hash common.Hash) (*hexutil.Uint, error) {
	return api.blockTransactionCount(ctx, ethrpc.BlockNumberOrHashWithHash(hash, false))
}

func (api *blockAPI) blockTransactionCount(ctx context.Context, selector ethrpc.BlockNumberOrHash) (*hexutil.Uint, error) {
	var resolved utils.Option[abevm.EvmHeight]
	if indexed, ok := api.backend.(indexedBlockReader); ok {
		found, err := indexedHeaderForBlockQuery(ctx, api.backend, indexed, selector)
		if err != nil {
			return nil, err
		}
		if header, ok := found.Get(); ok {
			count, err := indexed.BlockTxCount(ctx, header)
			if err != nil {
				return nil, err
			}
			if n, ok := count.Get(); ok {
				count := hexutil.Uint(n)
				return &count, nil
			}
			resolved = utils.Some(header.Height)
		}
	}

	block, err := api.fullBlockForQuery(ctx, selector, resolved)
	if err != nil || block == nil {
		return nil, err
	}
	return transactionCount(block), nil
}

func indexedHeaderForBlockQuery(ctx context.Context, backend Backend, indexed indexedBlockReader, selector ethrpc.BlockNumberOrHash) (utils.Option[abevm.EvmBlockHeader], error) {
	if hash, ok := selector.Hash(); ok {
		header, err := indexed.IndexedBlockHeaderByHash(ctx, hash)
		return header, translateBlockError(err, utils.None[abevm.EvmHeight]())
	}
	number, _ := selector.Number()
	height, err := requestedBlockHeight(ctx, backend, number)
	if err != nil {
		return utils.None[abevm.EvmBlockHeader](), err
	}
	header, err := indexed.IndexedBlockHeaderByNumber(ctx, height)
	return header, translateBlockError(err, height)
}

func (api *blockAPI) fullBlockForQuery(ctx context.Context, selector ethrpc.BlockNumberOrHash, resolved utils.Option[abevm.EvmHeight]) (*abevm.EvmBlock, error) {
	if hash, ok := selector.Hash(); ok {
		return resolveBlockByHash(ctx, api.backend, hash)
	}
	if resolved.IsPresent() {
		return fetchBlock(ctx, api.backend, resolved)
	}
	number, _ := selector.Number()
	return api.resolveBlockByNumber(ctx, number)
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
	header, err := executionBlockHeader(ctx, api.backend, block.EvmBlockHeader)
	if err != nil {
		return nil, err
	}
	return api.rpcTransaction(ctx, block, block.Hash(), i, header.Timestamp.Unix(), header.BaseFee.ToBig(), api.backend.EvmChainConfig())
}

// transactionCount returns the number of transactions in block.
func transactionCount(block *abevm.EvmBlock) *hexutil.Uint {
	count := hexutil.Uint(len(block.Txs)) //nolint:gosec // Slice lengths are non-negative.
	return &count
}

// resolveBlockByHash returns the block with the given hash, or a nil block if
// hash is unknown.
func resolveBlockByHash(ctx context.Context, backend Backend, hash common.Hash) (*abevm.EvmBlock, error) {
	found, err := backend.BlockByHash(ctx, hash)
	if err != nil {
		return nil, translateBlockError(err, utils.None[abevm.EvmHeight]())
	}
	block, ok := found.Get()
	if !ok {
		return nil, nil
	}
	return block, nil
}

// resolveBlockByNumber returns the block number names, with earliest and 0x0 naming the earliest
// block the receipt store retains. It returns a nil block for a future height, and abevm.ErrPruned
// for a pruned height.
func (api *blockAPI) resolveBlockByNumber(ctx context.Context, number ethrpc.BlockNumber) (*abevm.EvmBlock, error) {
	height, err := requestedBlockHeight(ctx, api.backend, number)
	if err != nil {
		return nil, err
	}
	return fetchBlock(ctx, api.backend, height)
}

func requestedBlockHeight(ctx context.Context, backend Backend, number ethrpc.BlockNumber) (utils.Option[abevm.EvmHeight], error) {
	kind, err := classifyBlockNumber(number)
	if err != nil {
		return utils.None[abevm.EvmHeight](), err
	}
	switch kind {
	case headBlock:
		return pinnedHead(ctx), nil
	case earliestBlock:
		return utils.Some(earliestRetainedHeight(backend)), nil
	default:
		return utils.Some(abevm.EvmHeight(number)), nil //nolint:gosec // The number was classified above.
	}
}

func resolveHeaderByHash(ctx context.Context, backend Backend, hash common.Hash) (*abevm.EvmBlockHeader, error) {
	found, err := backend.HeaderByHash(ctx, hash)
	if err != nil {
		return nil, translateBlockError(err, utils.None[abevm.EvmHeight]())
	}
	header, ok := found.Get()
	if !ok {
		return nil, nil
	}
	return &header, nil
}

func fetchHeader(ctx context.Context, backend Backend, height utils.Option[abevm.EvmHeight]) (*abevm.EvmBlockHeader, error) {
	header, err := loadBackendHeader(ctx, backend, height)
	if errors.Is(err, errBlockAboveHead) || errors.Is(err, errZeroOrNegativeHeight) {
		return nil, nil
	}
	return header, err
}

// fetchBlock returns the block at height, or the latest committed block when height is omitted.
// It returns nil for an unknown height, and a resource unavailable error for a pruned height.
func fetchBlock(ctx context.Context, backend Backend, height utils.Option[abevm.EvmHeight]) (*abevm.EvmBlock, error) {
	block, err := loadBackendBlock(ctx, backend, height)
	if errors.Is(err, errBlockAboveHead) || errors.Is(err, errZeroOrNegativeHeight) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return block, nil
}

// executionBlockAt returns the execution header of the block at height.
func executionBlockAt(ctx context.Context, backend Backend, height abevm.EvmHeight) (abevm.EvmBlockHeader, error) {
	if height == 0 {
		return abevm.EvmBlockHeader{}, nil
	}
	header, err := fetchHeader(ctx, backend, utils.Some(height))
	if err != nil {
		return abevm.EvmBlockHeader{}, err
	}
	if header == nil {
		return abevm.EvmBlockHeader{}, rpcerr.ResourceNotFound(fmt.Errorf("%w: %d", errBlockNotFound, height))
	}
	return executionBlockHeader(ctx, backend, *header)
}

// executionBlockHeader fills execution fields for blocks written before headers were persisted.
func executionBlockHeader(ctx context.Context, backend Backend, header abevm.EvmBlockHeader) (abevm.EvmBlockHeader, error) {
	if header.Height > math.MaxInt64 {
		return abevm.EvmBlockHeader{}, fmt.Errorf("block height %d exceeds int64 range", header.Height)
	}
	if header.GasLimit != 0 {
		return header, nil
	}
	header.GasLimit = backend.EvmGasLimit()
	baseFee, err := blockBaseFee(ctx, backend, header.Height)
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

// executionHeader converts the block's execution header to the tracer's header type.
func executionHeader(ctx context.Context, backend Backend, ref abevm.EvmBlockHeader) (*ethtypes.Header, error) {
	header, err := executionBlockHeader(ctx, backend, ref)
	if err != nil {
		return nil, err
	}
	return &ethtypes.Header{
		ParentHash: header.ParentHash,
		UncleHash:  ethtypes.EmptyUncleHash,
		Number:     new(big.Int).SetUint64(uint64(header.Height)),
		GasLimit:   header.GasLimit,
		GasUsed:    header.GasUsed,
		Bloom:      header.LogsBloom,
		TxHash:     header.TxRoot,
		Time:       header.Timestamp.Unix(),
		Difficulty: new(big.Int),
		BaseFee:    header.BaseFee.ToBig(),
		MixDigest:  header.PrevRandao(),
	}, nil
}

// encodeBlock renders block as an eth_getBlockBy* response.
func (api *blockAPI) encodeBlock(ctx context.Context, block *abevm.EvmBlock, fullTx bool) (map[string]any, error) {
	header, err := blockResponseHeader(ctx, api.backend, block.EvmBlockHeader)
	if err != nil {
		return nil, err
	}
	blockUnix, baseFee := header.Timestamp.Unix(), header.BaseFee.ToBig()

	blockHash := block.Hash()
	txs := block.Txs
	transactions := make([]any, len(txs))
	if fullTx {
		chainConfig := api.backend.EvmChainConfig()
		// One receipt read per transaction here, not just for the last one:
		// deferred pending a bulk receipt-load API on the receipt store.
		for i := range txs {
			result, err := api.rpcTransaction(ctx, block, blockHash, i, blockUnix, baseFee, chainConfig)
			if err != nil {
				return nil, err
			}
			transactions[i] = result
		}
	} else {
		for i, raw := range txs {
			ethtx, err := decodeBlockTx(raw, block.Height, i)
			if err != nil {
				return nil, err
			}
			transactions[i] = ethtx.Hash()
		}
	}
	var size uint64
	for _, raw := range txs {
		size += uint64(len(raw)) //nolint:gosec // G115: transaction lengths are non-negative.
	}
	return blockFields(header, blockHash, size, transactions, fullTx), nil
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
func (api *blockAPI) rpcTransaction(ctx context.Context, block *abevm.EvmBlock, blockHash common.Hash, index int, blockUnix uint64, baseFee *big.Int, chainConfig *params.ChainConfig) (*export.RPCTransaction, error) {
	number := block.Height
	ethtx, err := decodeBlockTx(block.Txs[index], number, index)
	if err != nil {
		return nil, err
	}
	stored, err := receiptFor(ctx, api.backend, ethtx.Hash())
	if err != nil {
		return nil, fmt.Errorf("read transaction receipt at block %d index %d: %w", number, index, err)
	}
	result := export.NewRPCTransaction(ethtx, blockHash, uint64(number), blockUnix, uint64(index), baseFee, chainConfig) //nolint:gosec // G115: number is a validated block height.
	if stored != nil {
		replaceFrom(result, stored)
	}
	return result, nil
}

// encodeHeader renders the Ethereum JSON header.
func encodeHeader(ctx context.Context, backend Backend, ref abevm.EvmBlockHeader) (map[string]any, error) {
	header, err := blockResponseHeader(ctx, backend, ref)
	if err != nil {
		return nil, err
	}
	return headerFields(header, ref.Hash()), nil
}

// blockResponseHeader fills gas and bloom for blocks written without EVM metadata.
func blockResponseHeader(ctx context.Context, backend Backend, ref abevm.EvmBlockHeader) (abevm.EvmBlockHeader, error) {
	header, err := executionBlockHeader(ctx, backend, ref)
	if err != nil {
		return abevm.EvmBlockHeader{}, err
	}
	if ref.GasLimit == 0 {
		header.GasUsed, header.LogsBloom, err = blockTotals(ctx, backend, ref.Height)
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
func receiptFor(ctx context.Context, backend Backend, hash common.Hash) (*evmtypes.Receipt, error) {
	stored, err := backend.GetReceipt(ctx, hash)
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
func blockTotals(ctx context.Context, backend Backend, height abevm.EvmHeight) (uint64, ethtypes.Bloom, error) {
	// The totals cover this lane's block; superblocks merging lanes would need
	// combined totals instead.
	if height > math.MaxInt64 {
		return 0, ethtypes.Bloom{}, fmt.Errorf("block height %d exceeds int64 range", height)
	}
	if head, ok := backend.LatestReceiptVersion().Get(); !ok || height > head || height < backend.EarliestReceiptVersion() {
		return 0, ethtypes.Bloom{}, nil
	}
	stats, err := backend.GetBlockStats(ctx, height)
	statsRecorded := err == nil
	switch {
	case statsRecorded, errors.Is(err, receiptdb.ErrBlockStatsNotSupported):
	case errors.Is(err, receiptdb.ErrNotFound):
		// Pruned between the version check and the read.
		return 0, ethtypes.Bloom{}, nil
	default:
		return 0, ethtypes.Bloom{}, fmt.Errorf("read block stats for block %d: %w", height, err)
	}
	records, err := storedBlockReceiptRecords(backend, height)
	if err != nil {
		return 0, ethtypes.Bloom{}, err
	}
	gasUsed := stats.TotalGasUsed
	if !statsRecorded {
		gasUsed = receiptmetrics.ComputeBlockStats(records, nil).TotalGasUsed
	}
	return gasUsed, logsBloom(records), nil
}

// logsBloom returns the union of records' logs blooms.
func logsBloom(records []receipttypes.ReceiptRecord) ethtypes.Bloom {
	var bloom ethtypes.Bloom
	for _, record := range records {
		if record.Receipt != nil {
			bitutil.ORBytes(bloom[:], bloom[:], record.Receipt.LogsBloom)
		}
	}
	return bloom
}

// loadBackendBlock returns a block or an error identifying an invalid, future, or pruned height.
func loadBackendBlock(ctx context.Context, backend Backend, height utils.Option[abevm.EvmHeight]) (*abevm.EvmBlock, error) {
	return loadBackendAt(ctx, backend, height, backend.BlockByNumber)
}

func loadBackendHeader(ctx context.Context, backend Backend, height utils.Option[abevm.EvmHeight]) (*abevm.EvmBlockHeader, error) {
	header, err := loadBackendAt(ctx, backend, height, backend.HeaderByNumber)
	if err != nil {
		return nil, err
	}
	return &header, nil
}

func loadBackendAt[T any](ctx context.Context, backend Backend, height utils.Option[abevm.EvmHeight], read func(context.Context, utils.Option[abevm.EvmHeight]) (utils.Option[T], error)) (T, error) {
	var zero T
	if h, ok := height.Get(); ok && h == 0 {
		return zero, rpcerr.InvalidParams(fmt.Errorf("%w (requested height: %d)", errZeroOrNegativeHeight, h))
	}
	found, err := read(ctx, height)
	if err != nil {
		if errors.Is(err, abevm.ErrPruned) && !height.IsPresent() {
			height = utils.Some(committedHead(ctx, backend))
		}
		return zero, translateBlockError(err, height)
	}
	value, ok := found.Get()
	if !ok {
		return zero, errBlockAboveHead
	}
	return value, nil
}
