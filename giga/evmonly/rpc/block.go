package rpc

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"math/big"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/bitutil"
	"github.com/ethereum/go-ethereum/common/hexutil"
	ethtypes "github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/export"
	"github.com/ethereum/go-ethereum/params"
	ethrpc "github.com/ethereum/go-ethereum/rpc"
	"github.com/ethereum/go-ethereum/trie"

	"github.com/sei-protocol/sei-chain/giga/evmonly"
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

// translateBlockError returns the RPC error for a backend block lookup failure.
func translateBlockError(err error, height utils.Option[int64]) error {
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
	block, err := api.resolveBlockByNumber(ctx, number)
	if err != nil || block == nil {
		return nil, err
	}
	return api.encodeBlock(ctx, block, fullTx)
}

// GetBlockByHash returns the block with the given hash, or nil if hash is
// unknown.
func (api *blockAPI) GetBlockByHash(ctx context.Context, hash common.Hash, fullTx bool) (map[string]any, error) {
	block, err := resolveBlockByHash(ctx, api.backend, hash)
	if err != nil || block == nil {
		return nil, err
	}
	return api.encodeBlock(ctx, block, fullTx)
}

// GetBlockTransactionCountByNumber returns the number of transactions in the
// block for number, nil for a future height, or an error for a pruned height.
func (api *blockAPI) GetBlockTransactionCountByNumber(ctx context.Context, number ethrpc.BlockNumber) (*hexutil.Uint, error) {
	block, err := api.resolveBlockByNumber(ctx, number)
	if err != nil || block == nil {
		return nil, err
	}
	return transactionCount(block), nil
}

// GetBlockTransactionCountByHash returns the number of transactions in the
// block with the given hash, or nil if hash is unknown.
func (api *blockAPI) GetBlockTransactionCountByHash(ctx context.Context, hash common.Hash) (*hexutil.Uint, error) {
	block, err := resolveBlockByHash(ctx, api.backend, hash)
	if err != nil || block == nil {
		return nil, err
	}
	return transactionCount(block), nil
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
	blockUnix, ok := utils.SafeCast[uint64](block.Time.Unix())
	if !ok {
		return nil, fmt.Errorf("block %d time is negative: %s", block.Height, block.Time)
	}
	height, ok := utils.SafeCast[int64](block.Height)
	if !ok {
		return nil, fmt.Errorf("block height %d exceeds int64 range", block.Height)
	}
	baseFee, err := blockBaseFee(ctx, api.backend, height)
	if err != nil {
		return nil, err
	}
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
func resolveBlockByHash(ctx context.Context, backend Backend, hash common.Hash) (*abevm.EvmBlock, error) {
	found, err := backend.BlockByHash(ctx, hash)
	if err != nil {
		return nil, translateBlockError(err, utils.None[int64]())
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
	kind, err := classifyBlockNumber(number)
	if err != nil {
		return nil, err
	}
	switch kind {
	case headBlock:
		if head, ok := pinnedHead(ctx).Get(); ok {
			return fetchBlock(ctx, api.backend, utils.Some(head))
		}
		return fetchBlock(ctx, api.backend, utils.None[int64]())
	case earliestBlock:
		return fetchBlock(ctx, api.backend, utils.Some(earliestRetainedHeight(api.backend)))
	}
	return fetchBlock(ctx, api.backend, utils.Some(number.Int64()))
}

// fetchBlock returns the block at height, or the latest committed block when height is omitted.
// It returns nil for an unknown height, and a resource unavailable error for a pruned height.
func fetchBlock(ctx context.Context, backend Backend, height utils.Option[int64]) (*abevm.EvmBlock, error) {
	block, err := loadBackendBlock(ctx, backend, height)
	if errors.Is(err, errBlockAboveHead) || errors.Is(err, errZeroOrNegativeHeight) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return block, nil
}

// executionBlockAt returns the execution context of the block at height. Block 0, which no store
// holds, carries only its number and a zero base fee.
func executionBlockAt(ctx context.Context, backend Backend, height int64) (abevm.BlockRef, error) {
	if height == 0 {
		return abevm.BlockRef{BaseFee: new(big.Int)}, nil
	}
	block, err := fetchBlock(ctx, backend, utils.Some(height))
	if err != nil {
		return abevm.BlockRef{}, err
	}
	if block == nil {
		return abevm.BlockRef{}, rpcerr.ResourceNotFound(fmt.Errorf("%w: %d", errBlockNotFound, height))
	}
	return executionBlockRef(ctx, backend, block)
}

// executionBlockRef returns the execution context block executed at.
func executionBlockRef(ctx context.Context, backend Backend, block *abevm.EvmBlock) (abevm.BlockRef, error) {
	height, ok := utils.SafeCast[int64](block.Height)
	if !ok {
		return abevm.BlockRef{}, fmt.Errorf("block height %d exceeds int64 range", block.Height)
	}
	unixNano, ok := utils.SafeCast[uint64](block.Time.UnixNano())
	if !ok {
		return abevm.BlockRef{}, fmt.Errorf("block %d time is negative: %s", block.Height, block.Time)
	}
	baseFee, err := blockBaseFee(ctx, backend, height)
	if err != nil {
		return abevm.BlockRef{}, err
	}
	return abevm.BlockRef{
		Height:     block.Height,
		UnixNano:   unixNano,
		ParentHash: block.ParentHash,
		BaseFee:    baseFee,
		PrevRandao: evmonly.PrevRandao(block.Time),
	}, nil
}

// executionHeader returns block's header with the fields its execution context reads.
func executionHeader(ctx context.Context, backend Backend, block *abevm.EvmBlock) (*ethtypes.Header, error) {
	ref, err := executionBlockRef(ctx, backend, block)
	if err != nil {
		return nil, err
	}
	return &ethtypes.Header{
		ParentHash: ref.ParentHash,
		Number:     new(big.Int).SetUint64(uint64(ref.Height)),
		GasLimit:   backend.EvmGasLimit(),
		Time:       ref.UnixNano / uint64(time.Second),
		Difficulty: new(big.Int),
		BaseFee:    ref.BaseFee,
		MixDigest:  ref.PrevRandao,
	}, nil
}

// encodeBlock renders block as an eth_getBlockBy* response.
func (api *blockAPI) encodeBlock(ctx context.Context, block *abevm.EvmBlock, fullTx bool) (map[string]any, error) {
	number, ok := utils.SafeCast[int64](block.Height)
	if !ok {
		return nil, fmt.Errorf("block height %d exceeds int64 range", block.Height)
	}
	header, err := executionHeader(ctx, api.backend, block)
	if err != nil {
		return nil, err
	}
	blockUnix, baseFee := header.Time, header.BaseFee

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
			ethtx, err := decodeBlockTx(raw, number, i)
			if err != nil {
				return nil, err
			}
			transactions[i] = ethtx.Hash()
		}
	}
	gasUsed, logsBloom, err := blockTotals(ctx, api.backend, block)
	if err != nil {
		return nil, err
	}

	result := headerFields(block, header, gasUsed, logsBloom)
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
	ethtx, err := decodeBlockTx(block.Txs[index], number, index)
	if err != nil {
		return nil, err
	}
	stored, err := receiptFor(ctx, api.backend, ethtx.Hash())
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

// encodeHeader renders block's header in the shape go-ethereum's types.Header
// decodes.
func encodeHeader(ctx context.Context, backend Backend, block *abevm.EvmBlock, gasUsed uint64, logsBloom ethtypes.Bloom) (map[string]any, error) {
	header, err := executionHeader(ctx, backend, block)
	if err != nil {
		return nil, err
	}
	return headerFields(block, header, gasUsed, logsBloom), nil
}

// headerFields returns the Ethereum JSON header fields of block.
func headerFields(block *abevm.EvmBlock, header *ethtypes.Header, gasUsed uint64, logsBloom ethtypes.Bloom) map[string]any {
	return map[string]any{
		"number":           (*hexutil.Big)(new(big.Int).SetUint64(uint64(block.Height))),
		"hash":             block.Hash,
		"parentHash":       block.ParentHash,
		"nonce":            ethtypes.BlockNonce{}, // inapplicable to Sei
		"mixHash":          header.MixDigest,
		"sha3Uncles":       ethtypes.EmptyUncleHash, // inapplicable to Sei
		"logsBloom":        logsBloom,
		"stateRoot":        common.Hash{},
		"miner":            common.Address{},
		"difficulty":       (*hexutil.Big)(big.NewInt(0)), // inapplicable to Sei
		"extraData":        hexutil.Bytes{},               // inapplicable to Sei
		"gasLimit":         hexutil.Uint64(header.GasLimit),
		"gasUsed":          hexutil.Uint64(gasUsed),
		"timestamp":        hexutil.Uint64(header.Time),
		"milliTimestamp":   hexutil.Uint64(block.Time.UnixMilli()), //nolint:gosec // G115: block timestamps are positive.
		"transactionsRoot": transactionsRoot(block),
		"receiptsRoot":     common.Hash{},
		"baseFeePerGas":    (*hexutil.Big)(header.BaseFee),
	}
}

// transactionsRoot returns the Merkle Patricia trie root of block's transactions in order, as an
// Ethereum header's transactionsRoot commits to them. It is types.EmptyTxsHash for an empty block.
func transactionsRoot(block *abevm.EvmBlock) common.Hash {
	return ethtypes.DeriveSha(rawTxList(block.Txs), trie.NewStackTrie(nil))
}

// rawTxList is a block's encoded transactions as a list types.DeriveSha accepts.
type rawTxList []abevm.RawTx

func (txs rawTxList) Len() int { return len(txs) }

// EncodeIndex writes transaction i's encoding to w.
func (txs rawTxList) EncodeIndex(i int, w *bytes.Buffer) {
	// A block's transactions are their canonical binary encodings, which is what types.Transactions
	// writes here: a block's transaction is matched to its receipt by the hash of these bytes.
	w.Write(txs[i])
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
func blockTotals(ctx context.Context, backend Backend, block *abevm.EvmBlock) (uint64, ethtypes.Bloom, error) {
	// The totals cover this lane's block; superblocks merging lanes would need
	// combined totals instead.
	height, ok := utils.SafeCast[int64](block.Height)
	if !ok {
		return 0, ethtypes.Bloom{}, fmt.Errorf("block height %d exceeds int64 range", block.Height)
	}
	if height > backend.LatestReceiptVersion() || height < backend.EarliestReceiptVersion() {
		return 0, ethtypes.Bloom{}, nil
	}
	stats, err := backend.GetBlockStats(ctx, uint64(height)) //nolint:gosec // G115: height is positive here.
	statsRecorded := err == nil
	switch {
	case statsRecorded, errors.Is(err, receiptdb.ErrBlockStatsNotSupported):
	case errors.Is(err, receiptdb.ErrNotFound):
		// Pruned between the version check and the read.
		return 0, ethtypes.Bloom{}, nil
	default:
		return 0, ethtypes.Bloom{}, fmt.Errorf("read block stats for block %d: %w", height, err)
	}
	records, err := storedBlockReceiptRecords(backend, uint64(block.Height))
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
func loadBackendBlock(ctx context.Context, backend Backend, height utils.Option[int64]) (*abevm.EvmBlock, error) {
	if h, ok := height.Get(); ok && h <= 0 {
		return nil, rpcerr.InvalidParams(fmt.Errorf("%w (requested height: %d)", errZeroOrNegativeHeight, h))
	}
	found, err := backend.BlockByNumber(ctx, height)
	if err != nil {
		if errors.Is(err, abevm.ErrPruned) && !height.IsPresent() {
			height = utils.Some(backend.EvmBlockNumber().Load())
		}
		return nil, translateBlockError(err, height)
	}
	block, ok := found.Get()
	if !ok {
		return nil, errBlockAboveHead
	}
	return block, nil
}
