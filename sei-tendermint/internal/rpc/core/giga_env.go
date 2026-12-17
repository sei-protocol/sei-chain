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
	abevm "github.com/sei-protocol/sei-chain/sei-tendermint/autobahn/evm"
	"github.com/sei-protocol/sei-chain/sei-tendermint/internal/p2p"
	"github.com/sei-protocol/sei-chain/sei-tendermint/libs/utils"
	"github.com/sei-protocol/sei-chain/sei-tendermint/types"
	evmtypes "github.com/sei-protocol/sei-chain/x/evm/types"
)

// GigaEnvironment provides RPC services for Autobahn and the EVM-only application.
type GigaEnvironment struct {
	*abevm.Proxy
	Router *p2p.GigaRouterCommon
	GenDoc *types.GenesisDoc
	// Archive serves the blocks this node no longer holds. It is nil when the node has no archive.
	Archive archive.ArchivalReader
	// Receipts serves this node's receipt and log reads.
	Receipts receiptdb.GigaReceiptStore
}

// GetReceipt returns the receipt for a committed transaction, by hash.
func (env *GigaEnvironment) GetReceipt(ctx context.Context, txHash common.Hash) (*evmtypes.Receipt, error) {
	if env.Receipts == nil {
		return nil, receiptdb.ErrNotConfigured
	}
	return env.Receipts.GetReceipt(ctx, txHash)
}

// GetBlockReceipts returns a block's receipts in execution order. A stored empty block returns
// Some(empty); an unrecorded or pruned block returns None.
func (env *GigaEnvironment) GetBlockReceipts(blockNumber abevm.EvmHeight) (utils.Option[[]receipttypes.ReceiptRecord], error) {
	if env.Receipts == nil {
		return utils.None[[]receipttypes.ReceiptRecord](), receiptdb.ErrNotConfigured
	}
	return env.Receipts.GetBlockReceipts(blockNumber)
}

// GetBlockStats returns the aggregate stats recorded when the block's receipts were written.
func (env *GigaEnvironment) GetBlockStats(ctx context.Context, blockNumber abevm.EvmHeight) (receipttypes.BlockStats, error) {
	if env.Receipts == nil {
		return receipttypes.BlockStats{}, receiptdb.ErrNotConfigured
	}
	return env.Receipts.GetBlockStats(ctx, blockNumber)
}

// LatestReceiptVersion is the highest block whose receipts are queryable. It returns None when Receipts is
// not set, so a store-less environment resolves as having nothing indexed.
func (env *GigaEnvironment) LatestReceiptVersion() utils.Option[abevm.EvmHeight] {
	if env.Receipts == nil {
		return utils.None[abevm.EvmHeight]()
	}
	return utils.Some(env.Receipts.LatestVersion())
}

// EarliestReceiptVersion is the lowest block whose receipts are queryable. It is 0 when Receipts is
// not set.
func (env *GigaEnvironment) EarliestReceiptVersion() abevm.EvmHeight {
	if env.Receipts == nil {
		return 0
	}
	return env.Receipts.EarliestVersion()
}

// ReceiptHead observes the highest block whose receipts are queryable.
func (env *GigaEnvironment) ReceiptHead() utils.AtomicRecv[abevm.EvmHeight] {
	if env.Receipts == nil {
		send := utils.NewAtomicSend[abevm.EvmHeight](0)
		return send.Subscribe()
	}
	return env.Receipts.Head()
}

// FilterLogs returns the logs in [fromBlock, toBlock] that crit matches, charging budget per
// matched log; nil disables query caps.
func (env *GigaEnvironment) FilterLogs(
	ctx context.Context,
	fromBlock abevm.EvmHeight,
	toBlock abevm.EvmHeight,
	crit filters.FilterCriteria,
	budget *logfilter.LogBudget,
) ([]*ethtypes.Log, error) {
	if env.Receipts == nil {
		return nil, receiptdb.ErrNotConfigured
	}
	return env.Receipts.FilterLogs(ctx, fromBlock, toBlock, crit, budget)
}

// HeaderByNumber returns the finalized EVM header at height, or the latest indexed header when omitted.
func (env *GigaEnvironment) HeaderByNumber(ctx context.Context, height utils.Option[abevm.EvmHeight]) (utils.Option[abevm.EvmBlockHeader], error) {
	head := env.EvmBlockNumber().Load()
	resolved := height.Or(head)
	if resolved > head || (resolved == 0 && !height.IsPresent()) {
		return utils.None[abevm.EvmBlockHeader](), nil
	}
	if resolved == 0 {
		return utils.None[abevm.EvmBlockHeader](), abevm.ErrPruned
	}
	header, err := env.blockMetadata(ctx, resolved)
	if err != nil || header.IsPresent() {
		return header, err
	}
	if env.Archive != nil {
		block, readErr := env.Archive.BlockByNumber(ctx, resolved)
		header, err = env.archivedHeader(ctx, block, readErr)
		if err != nil || header.IsPresent() {
			return header, err
		}
	}
	return utils.None[abevm.EvmBlockHeader](), &abevm.PrunedError{Height: resolved}
}

// HeaderByHash returns the finalized EVM header identified by its canonical hash.
func (env *GigaEnvironment) HeaderByHash(ctx context.Context, hash common.Hash) (utils.Option[abevm.EvmBlockHeader], error) {
	header, err := env.blockMetadataByHash(ctx, hash)
	if err != nil || header.IsPresent() || env.Archive == nil {
		return header, err
	}
	block, err := env.Archive.BlockByHash(ctx, hash)
	return env.archivedHeader(ctx, block, err)
}

// EvmWaitForHeader waits for the receipt index and returns the header at height.
func (env *GigaEnvironment) EvmWaitForHeader(ctx context.Context, height abevm.EvmHeight) (abevm.EvmBlockHeader, error) {
	if err := env.Router.WaitForEvmHeight(ctx, height); err != nil {
		return abevm.EvmBlockHeader{}, err
	}
	found, err := env.HeaderByNumber(ctx, utils.Some(height))
	if err != nil {
		return abevm.EvmBlockHeader{}, err
	}
	header, ok := found.Get()
	if !ok {
		return abevm.EvmBlockHeader{}, fmt.Errorf("block %d unavailable after waiting for receipt indexing", height)
	}
	return header, nil
}

// BlockByNumber returns the finalized EVM block and its complete executed body.
func (env *GigaEnvironment) BlockByNumber(ctx context.Context, height utils.Option[abevm.EvmHeight]) (utils.Option[*abevm.EvmBlock], error) {
	head := env.EvmBlockNumber().Load()
	resolved := height.Or(head)
	if resolved > head || (resolved == 0 && !height.IsPresent()) {
		return utils.None[*abevm.EvmBlock](), nil
	}
	if resolved == 0 {
		return utils.None[*abevm.EvmBlock](), abevm.ErrPruned
	}
	header, err := env.blockMetadata(ctx, resolved)
	if err != nil {
		return utils.None[*abevm.EvmBlock](), err
	}
	if h, ok := header.Get(); ok {
		block, err := env.indexedEvmBlock(ctx, h)
		if err == nil || !errors.Is(err, abevm.ErrPruned) {
			return block, err
		}
	}
	if env.Archive != nil {
		block, readErr := env.Archive.BlockByNumber(ctx, resolved)
		found, err := env.archivedBlock(ctx, block, readErr)
		if err != nil || found.IsPresent() {
			return found, err
		}
	}
	return utils.None[*abevm.EvmBlock](), &abevm.PrunedError{Height: resolved}
}

// BlockByHash returns the finalized EVM block and its complete executed body.
func (env *GigaEnvironment) BlockByHash(ctx context.Context, hash common.Hash) (utils.Option[*abevm.EvmBlock], error) {
	header, err := env.blockMetadataByHash(ctx, hash)
	if err != nil {
		return utils.None[*abevm.EvmBlock](), err
	}
	var localErr error
	if h, ok := header.Get(); ok {
		block, err := env.indexedEvmBlock(ctx, h)
		if err == nil || env.Archive == nil || !errors.Is(err, abevm.ErrPruned) {
			return block, err
		}
		localErr = err
	}
	if env.Archive == nil {
		return utils.None[*abevm.EvmBlock](), nil
	}
	block, readErr := env.Archive.BlockByHash(ctx, hash)
	found, err := env.archivedBlock(ctx, block, readErr)
	if err != nil || found.IsPresent() {
		return found, err
	}
	return found, localErr
}

// IndexedBlockHeaderByNumber returns a header retained by the receipt store.
func (env *GigaEnvironment) IndexedBlockHeaderByNumber(ctx context.Context, height utils.Option[abevm.EvmHeight]) (utils.Option[abevm.EvmBlockHeader], error) {
	return env.blockMetadata(ctx, height.Or(env.EvmBlockNumber().Load()))
}

// IndexedBlockHeaderByHash returns a header retained by the receipt store.
func (env *GigaEnvironment) IndexedBlockHeaderByHash(ctx context.Context, hash common.Hash) (utils.Option[abevm.EvmBlockHeader], error) {
	return env.blockMetadataByHash(ctx, hash)
}

// BlockTxCount returns the recorded transaction count for header.
func (env *GigaEnvironment) BlockTxCount(ctx context.Context, header abevm.EvmBlockHeader) (utils.Option[uint32], error) {
	stats, err := env.rpcBlockStats(ctx, header)
	return stats.Map(func(stats receipttypes.BlockStats) uint32 { return stats.TxCount }), err
}

// BlockHeaderWithTxHashes returns a header, its ordered transaction hashes and their total size.
func (env *GigaEnvironment) BlockHeaderWithTxHashes(ctx context.Context, header abevm.EvmBlockHeader) (utils.Option[receiptdb.EvmBlockHeaderWithTxHashes], error) {
	none := utils.None[receiptdb.EvmBlockHeaderWithTxHashes]()
	found, err := env.rpcBlockStats(ctx, header)
	stats, ok := found.Get()
	if err != nil || !ok || (stats.TxCount > 0 && stats.TxBytes == 0) {
		return none, err
	}

	var hashes []common.Hash
	if stats.TxCount > 0 {
		txHashes, err := env.Receipts.GetBlockTxHashes(header.Height)
		var present bool
		hashes, present = txHashes.Get()
		if err != nil || !present {
			return none, err
		}
		if uint64(len(hashes)) != uint64(stats.TxCount) { //nolint:gosec // Slice length is non-negative.
			return none, fmt.Errorf("EVM block %d lists %d transactions but holds %d hashes", header.Height, stats.TxCount, len(hashes))
		}
	}
	return utils.Some(receiptdb.EvmBlockHeaderWithTxHashes{
		EvmBlockHeader: header, TxHashes: hashes, TxBytes: stats.TxBytes,
	}), nil
}

func (env *GigaEnvironment) rpcBlockStats(ctx context.Context, header abevm.EvmBlockHeader) (utils.Option[receipttypes.BlockStats], error) {
	none := utils.None[receipttypes.BlockStats]()
	if env.Receipts == nil || header.Height < env.Receipts.EarliestVersion() {
		return none, nil
	}
	stats, err := env.Receipts.GetBlockStats(ctx, header.Height)
	switch {
	case errors.Is(err, receiptdb.ErrNotFound), errors.Is(err, receiptdb.ErrBlockStatsNotSupported):
		return none, nil
	case err != nil:
		return none, err
	}
	// The receipt store may return archive stats if local pruning advanced during the read.
	if header.Height < env.Receipts.EarliestVersion() {
		return none, nil
	}
	return utils.Some(stats), nil
}

func (env *GigaEnvironment) blockMetadata(ctx context.Context, height abevm.EvmHeight) (utils.Option[abevm.EvmBlockHeader], error) {
	if env.Receipts == nil {
		return utils.None[abevm.EvmBlockHeader](), nil
	}
	return env.Receipts.GetBlockMetadata(ctx, height)
}

func (env *GigaEnvironment) blockMetadataByHash(ctx context.Context, hash common.Hash) (utils.Option[abevm.EvmBlockHeader], error) {
	if env.Receipts == nil {
		return utils.None[abevm.EvmBlockHeader](), nil
	}
	return env.Receipts.GetBlockMetadataByHash(ctx, hash)
}

func (env *GigaEnvironment) indexedEvmBlock(ctx context.Context, header abevm.EvmBlockHeader) (utils.Option[*abevm.EvmBlock], error) {
	hashes, err := env.Proxy.EvmBlockTxHashes(header.Height)
	if err != nil {
		return utils.None[*abevm.EvmBlock](), err
	}
	ordered, ok := hashes.Get()
	if !ok {
		return utils.None[*abevm.EvmBlock](), &abevm.PrunedError{Height: header.Height}
	}
	txs, err := env.Router.EvmTransactions(ctx, header.Height, ordered)
	if err != nil {
		return utils.None[*abevm.EvmBlock](), err
	}
	return utils.Some(&abevm.EvmBlock{EvmBlockHeader: header, Txs: txs}), nil
}

func (env *GigaEnvironment) archivedHeader(ctx context.Context, block *archive.Block, err error) (utils.Option[abevm.EvmBlockHeader], error) {
	none := utils.None[abevm.EvmBlockHeader]()
	switch {
	case errors.Is(err, archive.ErrNotFound):
		return none, nil
	case err != nil && ctx.Err() != nil:
		return none, ctx.Err()
	case err != nil:
		return none, fmt.Errorf("read the block from the archive: %w", err)
	case block.Number > env.EvmBlockNumber().Load():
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
	err = env.Archive.FilterLogs(ctx, height, height, filters.FilterCriteria{}, func(log *ethtypes.Log) error {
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

func (env *GigaEnvironment) archivedBlock(ctx context.Context, block *archive.Block, err error) (utils.Option[*abevm.EvmBlock], error) {
	header, err := env.archivedHeader(ctx, block, err)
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

// InsertTx admits input into this validator's mempool, or on a full node forwards
// it to the lane that the node picks for its sender, and returns the transaction hash.
func (env *GigaEnvironment) InsertTx(ctx context.Context, input abevm.RawTx) (common.Hash, error) {
	return env.Router.InsertTx(ctx, input)
}

// EvmTransactionCount returns the committed EVM nonce for address.
func (env *GigaEnvironment) EvmTransactionCount(address common.Address) uint64 {
	return env.EvmNonce(address)
}

// EvmPendingNonce returns the next nonce of address from this validator's mempool,
// or on a full node from the lane that the node picks for address.
func (env *GigaEnvironment) EvmPendingNonce(ctx context.Context, address common.Address) (uint64, error) {
	return env.Router.EvmPendingNonce(ctx, address)
}

// HighestFinalizedBlock returns the highest block this node holds a CommitQC for.
func (env *GigaEnvironment) HighestFinalizedBlock() abevm.EvmHeight {
	return env.Router.HighestFinalizedBlock()
}

// PeerCount returns the number of remote nodes this node holds a Giga connection with.
func (env *GigaEnvironment) PeerCount() int { return env.Router.PeerCount() }

// GenesisInitialHeight returns the height of the chain's first block.
func (env *GigaEnvironment) GenesisInitialHeight() abevm.EvmHeight {
	return abevm.EvmHeight(env.GenDoc.InitialHeight) //nolint:gosec // Genesis validation rejects negative initial heights.
}
