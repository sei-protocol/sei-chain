package rpc

import (
	"context"
	"errors"
	"fmt"
	"math"
	"math/big"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/bitutil"
	"github.com/ethereum/go-ethereum/common/hexutil"
	ethtypes "github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/export"
	"github.com/ethereum/go-ethereum/params"
	ethrpc "github.com/ethereum/go-ethereum/rpc"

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
}

func (e *prunedBlockError) Error() string {
	return fmt.Sprintf("height is not available (requested height: %d)", e.height)
}

func (e *prunedBlockError) Unwrap() error { return e.error }

// translateBlockError returns the RPC error for a backend block lookup failure.
func translateBlockError(err error, height utils.Option[abevm.EvmHeight]) error {
	if !errors.Is(err, abevm.ErrPruned) {
		return err
	}
	if h, ok := height.Get(); ok {
		return &prunedBlockError{error: err, height: h}
	}
	return err
}

type blockAPI struct {
	backend Backend
	store   receiptdb.GigaReceiptStore
}

// GetBlockByNumber returns the block for number, nil for a future height, or an
// error for a pruned height.
func (api *blockAPI) GetBlockByNumber(ctx context.Context, number ethrpc.BlockNumber, fullTx bool) (map[string]any, error) {
	block, err := api.resolveBlockByNumber(ctx, number, true)
	if err != nil || block == nil {
		return nil, err
	}
	return api.encodeBlock(ctx, block, fullTx)
}

// GetBlockByHash returns the block with the given hash, or nil if hash is
// unknown.
func (api *blockAPI) GetBlockByHash(ctx context.Context, hash common.Hash, fullTx bool) (map[string]any, error) {
	block, err := api.resolveBlockByHash(ctx, hash, true)
	if err != nil || block == nil {
		return nil, err
	}
	return api.encodeBlock(ctx, block, fullTx)
}

// GetBlockTransactionCountByNumber returns the number of transactions in the
// block for number, nil for a future height, or an error for a pruned height.
func (api *blockAPI) GetBlockTransactionCountByNumber(ctx context.Context, number ethrpc.BlockNumber) (*hexutil.Uint, error) {
	block, err := api.resolveBlockByNumber(ctx, number, false)
	if err != nil || block == nil {
		return nil, err
	}
	hashes, err := api.store.GetBlockTxHashes(block.Height)
	if err != nil {
		return nil, err
	}
	ordered, ok := hashes.Get()
	if !ok {
		return nil, fmt.Errorf("transaction hashes for block %d are unavailable", block.Height)
	}
	count := hexutil.Uint(len(ordered))
	return &count, nil
}

// GetBlockTransactionCountByHash returns the number of transactions in the
// block with the given hash, or nil if hash is unknown.
func (api *blockAPI) GetBlockTransactionCountByHash(ctx context.Context, hash common.Hash) (*hexutil.Uint, error) {
	block, err := api.resolveBlockByHash(ctx, hash, false)
	if err != nil || block == nil {
		return nil, err
	}
	hashes, err := api.store.GetBlockTxHashes(block.Height)
	if err != nil {
		return nil, err
	}
	ordered, ok := hashes.Get()
	if !ok {
		return nil, fmt.Errorf("transaction hashes for block %d are unavailable", block.Height)
	}
	count := hexutil.Uint(len(ordered))
	return &count, nil
}

// GetTransactionByBlockNumberAndIndex returns the transaction at index in the
// block for number, as eth_getBlockByNumber with full transactions lists it. It
// returns nil for a future height or an index past the end of the block, and an
// error for a pruned height.
func (api *blockAPI) GetTransactionByBlockNumberAndIndex(ctx context.Context, number ethrpc.BlockNumber, index hexutil.Uint) (*export.RPCTransaction, error) {
	block, err := api.resolveBlockByNumber(ctx, number, true)
	if err != nil || block == nil {
		return nil, err
	}
	return api.transactionAtIndex(ctx, block, index)
}

// GetTransactionByBlockHashAndIndex returns the transaction at index in the
// block with the given hash, as eth_getBlockByHash with full transactions lists
// it. It returns nil if hash is unknown or index is past the end of the block.
func (api *blockAPI) GetTransactionByBlockHashAndIndex(ctx context.Context, hash common.Hash, index hexutil.Uint) (*export.RPCTransaction, error) {
	block, err := api.resolveBlockByHash(ctx, hash, true)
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
	blockUnix := block.Timestamp.Unix()
	baseFee := block.BaseFee.ToBig()
	chainConfig := api.backend.EvmChainConfig()
	return api.rpcTransaction(ctx, block, i, blockUnix, baseFee, chainConfig)
}

// transactionCount returns the number of transactions in block, counting every
// transaction its body carries, as the transactions list of eth_getBlockBy*
// does.
func transactionCount(block *abevm.EvmBlock) *hexutil.Uint {
	count := hexutil.Uint(len(block.Txs)) //nolint:gosec // G115: a slice length is non-negative.
	return &count
}

// resolveBlockByHash returns the block with the given hash, or a nil block if
// hash is unknown.
func (api *blockAPI) resolveBlockByHash(ctx context.Context, hash common.Hash, transactions bool) (*abevm.EvmBlock, error) {
	found, err := api.store.GetBlockMetadataByHash(ctx, hash)
	if err != nil {
		return nil, translateBlockError(err, utils.None[abevm.EvmHeight]())
	}
	metadata, ok := found.Get()
	if !ok || metadata.Height > committedHead(ctx, api.backend) {
		return nil, nil
	}
	if transactions {
		return loadBlockTransactions(ctx, api.backend, api.store, metadata)
	}
	return &abevm.EvmBlock{EvmBlockHeader: metadata.EvmBlockHeader, Hash: metadata.Hash}, nil
}

// resolveBlockByNumber returns the block number names, with earliest and 0x0 naming the earliest
// block the receipt store retains. It returns a nil block for a future height, and abevm.ErrPruned
// for a pruned height.
func (api *blockAPI) resolveBlockByNumber(ctx context.Context, number ethrpc.BlockNumber, transactions bool) (*abevm.EvmBlock, error) {
	kind, err := classifyBlockNumber(number)
	if err != nil {
		return nil, err
	}
	switch kind {
	case headBlock:
		if head, ok := pinnedHead(ctx).Get(); ok {
			return api.fetchBlock(ctx, utils.Some(head), transactions)
		}
		return api.fetchBlock(ctx, utils.None[abevm.EvmHeight](), transactions)
	case earliestBlock:
		return api.fetchBlock(ctx, utils.Some(earliestRetainedHeight(api.backend, api.store)), transactions)
	}
	return api.fetchBlock(ctx, utils.Some(abevm.EvmHeight(number)), transactions) //nolint:gosec // classifyBlockNumber resolved a positive concrete height.
}

// fetchBlock returns the block at height, or the latest committed block when height is omitted.
// It returns nil for an unknown height.
func (api *blockAPI) fetchBlock(ctx context.Context, height utils.Option[abevm.EvmHeight], transactions bool) (*abevm.EvmBlock, error) {
	block, err := loadStoredBlock(ctx, api.backend, api.store, height, transactions)
	if errors.Is(err, errBlockAboveHead) || errors.Is(err, errZeroOrNegativeHeight) || errors.Is(err, errBlockNotFound) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return block, nil
}

// executionBlockAt returns the execution context of the block at height. Block 0, which no store
// holds, carries only its number and a zero base fee.
func (api *blockAPI) executionBlockAt(ctx context.Context, height abevm.EvmHeight) (abevm.EvmBlockHeader, error) {
	if height == 0 {
		return abevm.EvmBlockHeader{}, nil
	}
	block, err := loadStoredBlock(ctx, api.backend, api.store, utils.Some(height), false)
	if err != nil {
		return abevm.EvmBlockHeader{}, err
	}
	return block.EvmBlockHeader, nil
}

// encodeBlock renders block as an eth_getBlockBy* response.
func (api *blockAPI) encodeBlock(ctx context.Context, block *abevm.EvmBlock, fullTx bool) (map[string]any, error) {
	_, ok := utils.SafeCast[int64](block.Height)
	if !ok {
		return nil, fmt.Errorf("block height %d exceeds int64 range", block.Height)
	}
	header := block.EvmBlockHeader
	blockUnix, baseFee := header.Timestamp.Unix(), header.BaseFee.ToBig()

	txs := block.Txs
	transactions := make([]any, len(txs))
	if fullTx {
		chainConfig := api.backend.EvmChainConfig()
		// One receipt read per transaction here, not just for the last one:
		// deferred pending a bulk receipt-load API on the receipt store.
		for i := range txs {
			result, err := api.rpcTransaction(ctx, block, i, blockUnix, baseFee, chainConfig)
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
	result := headerFields(header, block.Hash)
	var size uint64
	for _, raw := range txs {
		size += uint64(len(raw)) //nolint:gosec // G115: transaction lengths are non-negative.
	}
	result["size"] = hexutil.Uint64(size)
	result["uncles"] = []common.Hash{} // inapplicable to Sei
	result["transactions"] = transactions
	if fullTx {
		result["totalDifficulty"] = (*hexutil.Big)(big.NewInt(0)) // inapplicable to Sei
	}
	return result, nil
}

// rpcTransaction renders the transaction at index in block as a full
// eth_getBlockBy* transaction entry, taking its sender from the stored receipt
// when the signature does not resolve one.
func (api *blockAPI) rpcTransaction(ctx context.Context, block *abevm.EvmBlock, index int, blockUnix uint64, baseFee *big.Int, chainConfig *params.ChainConfig) (*export.RPCTransaction, error) {
	number, ok := utils.SafeCast[int64](block.Height)
	if !ok {
		return nil, fmt.Errorf("block height %d exceeds int64 range", block.Height)
	}
	ethtx, err := decodeBlockTx(block.Txs[index], block.Height, index)
	if err != nil {
		return nil, err
	}
	stored, err := receiptFor(ctx, api.store, ethtx.Hash())
	if err != nil {
		return nil, fmt.Errorf("read transaction receipt at block %d index %d: %w", number, index, err)
	}
	blockHash := block.Hash
	result := export.NewRPCTransaction(ethtx, blockHash, uint64(number), blockUnix, uint64(index), baseFee, chainConfig) //nolint:gosec // G115: number is a validated block height.
	if stored != nil {
		replaceFrom(result, stored)
	}
	return result, nil
}

// encodeHeader renders the block's RPC header, including millisecond and nanosecond timestamps.
func encodeHeader(block *abevm.EvmBlock) map[string]any {
	return headerFields(block.EvmBlockHeader, block.Hash)
}

// headerFields returns the block's Ethereum JSON header fields and full-precision timestamp extensions.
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
		"difficulty":       (*hexutil.Big)(new(big.Int)), // inapplicable to Sei
		"extraData":        hexutil.Bytes{},              // inapplicable to Sei
		"gasLimit":         hexutil.Uint64(header.GasLimit),
		"gasUsed":          hexutil.Uint64(header.GasUsed),
		"timestamp":        hexutil.Uint64(header.Timestamp.Unix()),
		"milliTimestamp":   hexutil.Uint64(header.Timestamp.UnixMilli()),
		"nanoTimestamp":    hexutil.Uint64(header.Timestamp),
		"transactionsRoot": common.Hash{},
		"receiptsRoot":     common.Hash{},
		"baseFeePerGas":    (*hexutil.Big)(header.BaseFee.ToBig()),
	}
}

// receiptFor returns hash's stored receipt, or nil with a nil error when no
// receipt is stored for it.
func receiptFor(ctx context.Context, store receiptdb.GigaReceiptStore, hash common.Hash) (*evmtypes.Receipt, error) {
	stored, err := store.GetReceipt(ctx, hash)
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
func blockTotals(ctx context.Context, store receiptdb.GigaReceiptStore, block *abevm.EvmBlock) (uint64, ethtypes.Bloom, error) {
	// The totals cover this lane's block; superblocks merging lanes would need
	// combined totals instead.
	height, ok := utils.SafeCast[int64](block.Height)
	if !ok {
		return 0, ethtypes.Bloom{}, fmt.Errorf("block height %d exceeds int64 range", block.Height)
	}
	if store == nil || block.Height > store.LatestVersion() || block.Height < store.EarliestVersion() {
		return 0, ethtypes.Bloom{}, nil
	}
	stats, err := store.GetBlockStats(ctx, abevm.EvmHeight(height)) //nolint:gosec // G115: height is positive here.
	statsRecorded := err == nil
	switch {
	case statsRecorded, errors.Is(err, receiptdb.ErrBlockStatsNotSupported):
	case errors.Is(err, receiptdb.ErrNotFound):
		// Pruned between the version check and the read.
		return 0, ethtypes.Bloom{}, nil
	default:
		return 0, ethtypes.Bloom{}, fmt.Errorf("read block stats for block %d: %w", height, err)
	}
	records, err := storedBlockReceiptRecords(store, block.Height)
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

// loadStoredBlock returns a block or an error identifying an invalid, future, or pruned height.
func loadStoredBlock(ctx context.Context, backend Backend, store receiptdb.GigaReceiptStore, height utils.Option[abevm.EvmHeight], transactions bool) (*abevm.EvmBlock, error) {
	h, explicit := height.Get()
	if explicit && h == 0 {
		return nil, &invalidParamsError{error: errZeroOrNegativeHeight}
	}
	if !explicit {
		h = committedHead(ctx, backend)
	}
	if h == 0 {
		return nil, errBlockAboveHead
	}
	if h > math.MaxInt64 {
		return nil, &invalidParamsError{error: fmt.Errorf("block height %d exceeds int64 range", h)}
	}
	if h > committedHead(ctx, backend) {
		return nil, errBlockAboveHead
	}
	if h < earliestRetainedHeight(backend, store) {
		return nil, translateBlockError(abevm.ErrPruned, utils.Some(h))
	}
	found, err := store.GetBlockMetadata(ctx, h)
	if err != nil {
		return nil, translateBlockError(err, utils.Some(h))
	}
	metadata, ok := found.Get()
	if !ok {
		return nil, errBlockAboveHead
	}
	if transactions {
		return loadBlockTransactions(ctx, backend, store, metadata)
	}
	return &abevm.EvmBlock{EvmBlockHeader: metadata.EvmBlockHeader, Hash: metadata.Hash}, nil
}

func loadBlockTransactions(ctx context.Context, backend Backend, store receiptdb.GigaReceiptStore, metadata receiptdb.BlockMetadata) (*abevm.EvmBlock, error) {
	hashes, err := store.GetBlockTxHashes(metadata.Height)
	if err != nil {
		return nil, err
	}
	ordered, ok := hashes.Get()
	if !ok {
		return nil, fmt.Errorf("transaction hashes for block %d are unavailable", metadata.Height)
	}
	var txs []abevm.RawTx
	if len(ordered) > 0 {
		txs, err = backend.EvmTransactions(ctx, metadata.RoadHeight, ordered)
		if err != nil {
			return nil, err
		}
		if len(txs) != len(ordered) {
			return nil, fmt.Errorf("block %d returned %d transactions, want %d", metadata.Height, len(txs), len(ordered))
		}
		for i, raw := range txs {
			if raw.Hash() != ordered[i] {
				return nil, fmt.Errorf("block %d transaction %d does not match stored hash %s", metadata.Height, i, ordered[i])
			}
		}
	}
	return &abevm.EvmBlock{EvmBlockHeader: metadata.EvmBlockHeader, Hash: metadata.Hash, Txs: txs}, nil
}
