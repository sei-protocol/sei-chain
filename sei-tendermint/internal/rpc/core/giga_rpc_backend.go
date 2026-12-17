package core

import (
	"bytes"
	"context"
	"errors"
	"fmt"

	"github.com/ethereum/go-ethereum/common"
	ethtypes "github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/eth/filters"
	"github.com/ethereum/go-ethereum/trie"
	"github.com/holiman/uint256"

	"github.com/sei-protocol/sei-chain/sei-db/archive"
	receiptdb "github.com/sei-protocol/sei-chain/sei-db/receipt_db"
	"github.com/sei-protocol/sei-chain/sei-db/receipt_db/logfilter"
	receipttypes "github.com/sei-protocol/sei-chain/sei-db/receipt_db/types"
	abapp "github.com/sei-protocol/sei-chain/sei-tendermint/autobahn/app"
	abevm "github.com/sei-protocol/sei-chain/sei-tendermint/autobahn/evm"
	"github.com/sei-protocol/sei-chain/sei-tendermint/internal/p2p"
	"github.com/sei-protocol/sei-chain/sei-tendermint/libs/utils"
	"github.com/sei-protocol/sei-chain/sei-tendermint/types"
	evmtypes "github.com/sei-protocol/sei-chain/x/evm/types"
)

// GigaRPCBackend implements the EVM JSON-RPC backend.
type GigaRPCBackend struct {
	*abevm.Proxy
	Router *p2p.GigaRouterCommon
	GenDoc *types.GenesisDoc
	// Archive serves the blocks this node no longer holds. It is nil when the node has no archive.
	Archive archive.ArchivalReader
	// Receipts serves receipt, block header, and log reads.
	Receipts receiptdb.GigaReceiptStore
}

// InsertTx admits input into this validator's mempool, or on a full node forwards
// it to the lane that the node picks for its sender, and returns the transaction hash.
func (b GigaRPCBackend) InsertTx(ctx context.Context, input abevm.RawTx) (common.Hash, error) {
	return b.Router.InsertTx(ctx, input)
}

// EvmTransactionCount returns the committed EVM nonce for address.
func (b GigaRPCBackend) EvmTransactionCount(address common.Address) uint64 {
	return b.EvmNonce(address)
}

// EvmPendingNonce returns the next nonce of address from this validator's mempool,
// or on a full node from the lane that the node picks for address.
func (b GigaRPCBackend) EvmPendingNonce(ctx context.Context, address common.Address) (uint64, error) {
	return b.Router.EvmPendingNonce(ctx, address)
}

// HighestFinalizedBlock returns the highest block this node holds a CommitQC for.
func (b GigaRPCBackend) HighestFinalizedBlock() abevm.EvmHeight {
	return b.Router.HighestFinalizedBlock()
}

// PeerCount returns the number of remote nodes this node holds a Giga connection with.
func (b GigaRPCBackend) PeerCount() int { return b.Router.PeerCount() }

// GenesisInitialHeight returns the height of the chain's first block.
func (b GigaRPCBackend) GenesisInitialHeight() abevm.EvmHeight {
	return abevm.EvmHeight(b.GenDoc.InitialHeight) //nolint:gosec // Genesis validation rejects negative initial heights.
}

func (b GigaRPCBackend) BlockByNumber(ctx context.Context, height utils.Option[abevm.EvmHeight]) (utils.Option[*abevm.EvmBlock], error) {
	return readRPCBlockByNumber(ctx, b, height, b.blockByHeight)
}

// BlockByHash returns the finalized EVM block and its complete executed body.
func (b GigaRPCBackend) BlockByHash(ctx context.Context, hash common.Hash) (utils.Option[*abevm.EvmBlock], error) {
	return readBlockByHash(ctx, b, hash, b.reconstructBlock, returnBlock)
}

func (b GigaRPCBackend) HeaderByNumber(ctx context.Context, height utils.Option[abevm.EvmHeight]) (utils.Option[abevm.EvmBlockHeader], error) {
	return readRPCBlockByNumber(ctx, b, height, b.headerByHeight)
}

// HeaderByHash returns the finalized EVM header identified by its canonical hash.
func (b GigaRPCBackend) HeaderByHash(ctx context.Context, hash common.Hash) (utils.Option[abevm.EvmBlockHeader], error) {
	header, err := b.indexedHeaderByHash(ctx, hash)
	if err != nil || header.IsPresent() || b.Archive == nil {
		return header, err
	}
	block, err := b.Archive.BlockByHash(ctx, hash)
	return b.archivedHeader(ctx, block, err)
}

func (b GigaRPCBackend) BlockTxCountByNumber(ctx context.Context, height utils.Option[abevm.EvmHeight]) (utils.Option[uint], error) {
	return readRPCBlockByNumber(ctx, b, height, b.blockTxCountByHeight)
}

// BlockTxCountByHash returns the transaction count of the finalized block identified by hash.
func (b GigaRPCBackend) BlockTxCountByHash(ctx context.Context, hash common.Hash) (utils.Option[uint], error) {
	header, err := b.indexedHeaderByHash(ctx, hash)
	if err != nil {
		return utils.None[uint](), err
	}
	if h, ok := header.Get(); ok {
		count, err := b.indexedBlockTxCount(ctx, h.Height)
		if err != nil || count.IsPresent() {
			return count, err
		}
	}
	return countBlockTransactions(b.BlockByHash(ctx, hash))
}

func (b GigaRPCBackend) BlockHeaderWithTxHashesByNumber(ctx context.Context, height utils.Option[abevm.EvmHeight]) (utils.Option[receiptdb.EvmBlockHeaderWithTxHashes], error) {
	return readRPCBlockByNumber(ctx, b, height, b.blockHeaderWithTxHashesByHeight)
}

// BlockHeaderWithTxHashesByHash returns the header and transaction hashes of the finalized block identified by hash.
func (b GigaRPCBackend) BlockHeaderWithTxHashesByHash(ctx context.Context, hash common.Hash) (utils.Option[receiptdb.EvmBlockHeaderWithTxHashes], error) {
	return readBlockByHash(ctx, b, hash, b.completeBlockSummary, receiptdb.BlockHeaderWithTxHashes)
}

func (b GigaRPCBackend) indexedHeaderByHash(ctx context.Context, hash common.Hash) (utils.Option[abevm.EvmBlockHeader], error) {
	if b.Receipts == nil {
		return utils.None[abevm.EvmBlockHeader](), nil
	}
	return b.Receipts.GetBlockHeaderByHash(ctx, hash)
}

func readRPCBlockByNumber[T any](ctx context.Context, b GigaRPCBackend, requested utils.Option[abevm.EvmHeight], read func(context.Context, abevm.EvmHeight) (utils.Option[T], error)) (utils.Option[T], error) {
	height, ok := requested.Get()
	if !ok {
		height = b.EvmBlockNumber().Load()
		if height == 0 {
			return utils.None[T](), nil
		}
	}
	return read(ctx, height)
}

// GetReceipt returns the receipt for a committed transaction, by hash.
func (b GigaRPCBackend) GetReceipt(ctx context.Context, txHash common.Hash) (*evmtypes.Receipt, error) {
	if b.Receipts == nil {
		return nil, receiptdb.ErrNotConfigured
	}
	return b.Receipts.GetReceipt(ctx, txHash)
}

// GetBlockReceipts returns a block's receipts in execution order. A stored empty block returns
// Some(empty); an unrecorded or pruned block returns None.
func (b GigaRPCBackend) GetBlockReceipts(blockNumber abevm.EvmHeight) (utils.Option[[]receipttypes.ReceiptRecord], error) {
	if b.Receipts == nil {
		return utils.None[[]receipttypes.ReceiptRecord](), receiptdb.ErrNotConfigured
	}
	return b.Receipts.GetBlockReceipts(blockNumber)
}

// GetBlockStats returns the aggregate stats recorded when the block's receipts were written.
func (b GigaRPCBackend) GetBlockStats(ctx context.Context, blockNumber abevm.EvmHeight) (receipttypes.BlockStats, error) {
	if b.Receipts == nil {
		return receipttypes.BlockStats{}, receiptdb.ErrNotConfigured
	}
	return b.Receipts.GetBlockStats(ctx, blockNumber)
}

// LatestReceiptVersion is the highest block whose receipts are queryable. It returns None when Receipts is
// not set, so the backend reports that nothing is indexed.
func (b GigaRPCBackend) LatestReceiptVersion() utils.Option[abevm.EvmHeight] {
	if b.Receipts == nil {
		return utils.None[abevm.EvmHeight]()
	}
	return utils.Some(b.Receipts.LatestVersion())
}

// EarliestReceiptVersion is the lowest block whose receipts are queryable. It is 0 when Receipts is
// not set.
func (b GigaRPCBackend) EarliestReceiptVersion() abevm.EvmHeight {
	if b.Receipts == nil {
		return 0
	}
	return b.Receipts.EarliestVersion()
}

// ReceiptHead observes the highest block whose receipts are queryable.
func (b GigaRPCBackend) ReceiptHead() utils.AtomicRecv[abevm.EvmHeight] {
	if b.Receipts == nil {
		send := utils.NewAtomicSend[abevm.EvmHeight](0)
		return send.Subscribe()
	}
	return b.Receipts.Head()
}

// FilterLogs returns the logs in [fromBlock, toBlock] that crit matches, charging budget per
// matched log; nil disables query caps.
func (b GigaRPCBackend) FilterLogs(
	ctx context.Context,
	fromBlock abevm.EvmHeight,
	toBlock abevm.EvmHeight,
	crit filters.FilterCriteria,
	budget *logfilter.LogBudget,
) ([]*ethtypes.Log, error) {
	if b.Receipts == nil {
		return nil, receiptdb.ErrNotConfigured
	}
	return b.Receipts.FilterLogs(ctx, fromBlock, toBlock, crit, budget)
}

// blockHeightAvailable reports whether height is within the indexed EVM head.
func (b GigaRPCBackend) blockHeightAvailable(height abevm.EvmHeight) (bool, error) {
	if height == 0 {
		return false, abevm.ErrPruned
	}
	return height <= b.EvmBlockNumber().Load(), nil
}

// headerByHeight returns the finalized EVM header at height.
func (b GigaRPCBackend) headerByHeight(ctx context.Context, height abevm.EvmHeight) (utils.Option[abevm.EvmBlockHeader], error) {
	ok, err := b.blockHeightAvailable(height)
	if err != nil || !ok {
		return utils.None[abevm.EvmBlockHeader](), err
	}
	header, err := b.indexedHeaderByHeight(ctx, height)
	if err != nil || header.IsPresent() {
		return header, err
	}
	if b.Archive != nil {
		block, readErr := b.Archive.BlockByNumber(ctx, height)
		header, err = b.archivedHeader(ctx, block, readErr)
		if err != nil || header.IsPresent() {
			return header, err
		}
	}
	return utils.None[abevm.EvmBlockHeader](), &abapp.PrunedError{Height: height}
}

// EvmWaitForHeader waits for the receipt index and returns the header at height.
func (b GigaRPCBackend) EvmWaitForHeader(ctx context.Context, height abevm.EvmHeight) (abevm.EvmBlockHeader, error) {
	if height == 0 {
		return abevm.EvmBlockHeader{}, abevm.ErrPruned
	}
	if _, err := b.EvmBlockNumber().Wait(ctx, func(head abevm.EvmHeight) bool {
		return head >= height
	}); err != nil {
		return abevm.EvmBlockHeader{}, err
	}
	found, err := b.headerByHeight(ctx, height)
	if err != nil {
		return abevm.EvmBlockHeader{}, err
	}
	header, ok := found.Get()
	if !ok {
		return abevm.EvmBlockHeader{}, fmt.Errorf("block %d unavailable after waiting for receipt indexing", height)
	}
	return header, nil
}

// blockByHeight returns the finalized EVM block and its complete executed body.
func (b GigaRPCBackend) blockByHeight(ctx context.Context, height abevm.EvmHeight) (utils.Option[*abevm.EvmBlock], error) {
	return readBlockByHeight(ctx, b, height, b.reconstructBlock, returnBlock)
}

func (b GigaRPCBackend) blockTxCountByHeight(ctx context.Context, height abevm.EvmHeight) (utils.Option[uint], error) {
	ok, err := b.blockHeightAvailable(height)
	if err != nil || !ok {
		return utils.None[uint](), err
	}
	header, err := b.indexedHeaderByHeight(ctx, height)
	if err != nil {
		return utils.None[uint](), err
	}
	if header.IsPresent() {
		count, err := b.indexedBlockTxCount(ctx, height)
		if err != nil || count.IsPresent() {
			return count, err
		}
	}
	return countBlockTransactions(b.blockByHeight(ctx, height))
}

func (b GigaRPCBackend) blockHeaderWithTxHashesByHeight(ctx context.Context, height abevm.EvmHeight) (utils.Option[receiptdb.EvmBlockHeaderWithTxHashes], error) {
	return readBlockByHeight(ctx, b, height, b.completeBlockSummary, receiptdb.BlockHeaderWithTxHashes)
}

func readBlockByHash[T any](ctx context.Context, b GigaRPCBackend, hash common.Hash, fromIndex func(context.Context, receiptdb.EvmBlockHeaderWithTxHashes) (T, error), fromArchive func(*abevm.EvmBlock) (T, error)) (utils.Option[T], error) {
	var summary utils.Option[receiptdb.EvmBlockHeaderWithTxHashes]
	var err error
	if b.Receipts != nil {
		summary, err = b.Receipts.GetBlockHeaderWithTxHashesByHash(ctx, hash)
	}
	return readBlockResult(ctx, b, summary, err, fromIndex, func() (*archive.Block, error) {
		return b.Archive.BlockByHash(ctx, hash)
	}, fromArchive)
}

func readBlockByHeight[T any](ctx context.Context, b GigaRPCBackend, height abevm.EvmHeight, fromIndex func(context.Context, receiptdb.EvmBlockHeaderWithTxHashes) (T, error), fromArchive func(*abevm.EvmBlock) (T, error)) (utils.Option[T], error) {
	ok, err := b.blockHeightAvailable(height)
	if err != nil || !ok {
		return utils.None[T](), err
	}
	var summary utils.Option[receiptdb.EvmBlockHeaderWithTxHashes]
	if b.Receipts != nil {
		summary, err = b.Receipts.GetBlockHeaderWithTxHashes(ctx, height)
	}
	found, err := readBlockResult(ctx, b, summary, err, fromIndex, func() (*archive.Block, error) {
		return b.Archive.BlockByNumber(ctx, height)
	}, fromArchive)
	if err == nil && !found.IsPresent() {
		return found, &abapp.PrunedError{Height: height}
	}
	return found, err
}

func readBlockResult[T any](ctx context.Context, b GigaRPCBackend, summary utils.Option[receiptdb.EvmBlockHeaderWithTxHashes], localErr error, fromIndex func(context.Context, receiptdb.EvmBlockHeaderWithTxHashes) (T, error), readArchive func() (*archive.Block, error), fromArchive func(*abevm.EvmBlock) (T, error)) (utils.Option[T], error) {
	none := utils.None[T]()
	if indexed, ok := summary.Get(); localErr == nil && ok {
		result, err := fromIndex(ctx, indexed)
		if err == nil {
			return utils.Some(result), nil
		}
		localErr = err
	}
	if b.Archive == nil || (localErr != nil && !errors.Is(localErr, abevm.ErrPruned)) {
		return none, localErr
	}
	archived, err := readArchive()
	found, err := b.archivedBlock(ctx, archived, err)
	if err != nil {
		return none, err
	}
	block, ok := found.Get()
	if !ok {
		return none, localErr
	}
	result, err := fromArchive(block)
	if err != nil {
		return none, err
	}
	return utils.Some(result), nil
}

func returnBlock(block *abevm.EvmBlock) (*abevm.EvmBlock, error) { return block, nil }

func countBlockTransactions(found utils.Option[*abevm.EvmBlock], err error) (utils.Option[uint], error) {
	return found.Map(func(block *abevm.EvmBlock) uint {
		return uint(len(block.Txs)) //nolint:gosec // Slice lengths are non-negative.
	}), err
}

func (b GigaRPCBackend) indexedBlockTxCount(ctx context.Context, height abevm.EvmHeight) (utils.Option[uint], error) {
	stats, err := b.rpcBlockStats(ctx, height)
	return stats.Map(func(stats receipttypes.BlockStats) uint { return uint(stats.TxCount) }), err
}

func (b GigaRPCBackend) completeBlockSummary(ctx context.Context, summary receiptdb.EvmBlockHeaderWithTxHashes) (receiptdb.EvmBlockHeaderWithTxHashes, error) {
	if len(summary.TxHashes) == 0 || summary.TxBytes != 0 {
		return summary, nil
	}
	block, err := b.reconstructBlock(ctx, summary)
	if err != nil {
		return receiptdb.EvmBlockHeaderWithTxHashes{}, err
	}
	return receiptdb.BlockHeaderWithTxHashes(block)
}

func (b GigaRPCBackend) rpcBlockStats(ctx context.Context, height abevm.EvmHeight) (utils.Option[receipttypes.BlockStats], error) {
	none := utils.None[receipttypes.BlockStats]()
	if b.Receipts == nil || height < b.Receipts.EarliestVersion() {
		return none, nil
	}
	stats, err := b.Receipts.GetBlockStats(ctx, height)
	switch {
	case errors.Is(err, receiptdb.ErrNotFound), errors.Is(err, receiptdb.ErrBlockStatsNotSupported):
		return none, nil
	case err != nil:
		return none, err
	}
	// The receipt store may return archive stats if local pruning advanced during the read.
	if height < b.Receipts.EarliestVersion() {
		return none, nil
	}
	return utils.Some(stats), nil
}

func (b GigaRPCBackend) indexedHeaderByHeight(ctx context.Context, height abevm.EvmHeight) (utils.Option[abevm.EvmBlockHeader], error) {
	if b.Receipts == nil {
		return utils.None[abevm.EvmBlockHeader](), nil
	}
	return b.Receipts.GetBlockHeader(ctx, height)
}

func (b GigaRPCBackend) reconstructBlock(ctx context.Context, summary receiptdb.EvmBlockHeaderWithTxHashes) (*abevm.EvmBlock, error) {
	txs, err := b.Router.EvmTransactions(ctx, summary.Height, summary.TxHashes)
	if err != nil {
		return nil, err
	}
	return &abevm.EvmBlock{EvmBlockHeader: summary.EvmBlockHeader, Txs: txs}, nil
}

func (b GigaRPCBackend) archivedHeader(ctx context.Context, block *archive.Block, err error) (utils.Option[abevm.EvmBlockHeader], error) {
	none := utils.None[abevm.EvmBlockHeader]()
	switch {
	case errors.Is(err, archive.ErrNotFound):
		return none, nil
	case err != nil && ctx.Err() != nil:
		return none, ctx.Err()
	case err != nil:
		return none, fmt.Errorf("read the block from the archive: %w", err)
	case block.Number > b.EvmBlockNumber().Load():
		return none, nil
	}
	fee, overflow := uint256.FromBig(block.BaseFee)
	if fee == nil || overflow || block.BaseFee.Sign() < 0 {
		return none, fmt.Errorf("invalid base fee for archived EVM block %d", block.Number)
	}
	header := abevm.EvmBlockHeader{
		Height: block.Number, Timestamp: block.UnixNano, ParentHash: block.ParentHash,
		BaseFee: *fee, GasLimit: block.GasLimit, GasUsed: block.GasUsed,
		TxRoot: ethtypes.DeriveSha(archivedTransactions(block.Txs), trie.NewStackTrie(nil)),
	}
	if header.Hash() == block.Hash {
		return utils.Some(header), nil
	}
	if len(block.Txs) == 0 {
		return none, nil
	}
	height := uint64(block.Number)
	err = b.Archive.FilterLogs(ctx, height, height, filters.FilterCriteria{}, func(log *ethtypes.Log) error {
		header.LogsBloom.Add(log.Address[:])
		for _, topic := range log.Topics {
			header.LogsBloom.Add(topic[:])
		}
		return nil
	})
	if err != nil {
		return none, fmt.Errorf("read logs for archived EVM block %d: %w", block.Number, err)
	}
	if header.Hash() != block.Hash {
		return none, nil
	}
	return utils.Some(header), nil
}

// archivedTransactions is the ordered list of canonical transaction encodings from the archive.
type archivedTransactions [][]byte

func (txs archivedTransactions) Len() int { return len(txs) }

func (txs archivedTransactions) EncodeIndex(i int, out *bytes.Buffer) {
	out.Write(txs[i])
}

func (b GigaRPCBackend) archivedBlock(ctx context.Context, block *archive.Block, err error) (utils.Option[*abevm.EvmBlock], error) {
	header, err := b.archivedHeader(ctx, block, err)
	h, ok := header.Get()
	if err != nil || !ok {
		return utils.None[*abevm.EvmBlock](), err
	}
	txs := make([]abevm.RawTx, len(block.Txs))
	for i, tx := range block.Txs {
		txs[i] = tx
	}
	return utils.Some(&abevm.EvmBlock{EvmBlockHeader: h, Txs: txs}), nil
}
