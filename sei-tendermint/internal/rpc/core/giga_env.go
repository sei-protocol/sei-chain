package core

import (
	"context"
	"errors"
	"fmt"

	"github.com/ethereum/go-ethereum/common"
	ethtypes "github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/eth/filters"

	sdk "github.com/sei-protocol/sei-chain/sei-cosmos/types"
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
	return env.Receipts.GetReceipt(receiptContext(ctx), txHash)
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
	return env.Receipts.GetBlockStats(receiptContext(ctx), blockNumber)
}

// LatestReceiptVersion is the highest block whose receipts are queryable. It is -1 when Receipts is
// not set, so a store-less environment resolves as having nothing indexed.
func (env *GigaEnvironment) LatestReceiptVersion() int64 {
	if env.Receipts == nil {
		return -1
	}
	return env.Receipts.LatestVersion()
}

// EarliestReceiptVersion is the lowest block whose receipts are queryable. It is 0 when Receipts is
// not set.
func (env *GigaEnvironment) EarliestReceiptVersion() int64 {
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
	fromBlock uint64,
	toBlock uint64,
	crit filters.FilterCriteria,
	budget *logfilter.LogBudget,
) ([]*ethtypes.Log, error) {
	if env.Receipts == nil {
		return nil, receiptdb.ErrNotConfigured
	}
	return env.Receipts.FilterLogs(receiptContext(ctx), fromBlock, toBlock, crit, budget)
}

// receiptContext returns ctx as the receipt store reads it.
func receiptContext(ctx context.Context) sdk.Context {
	return sdk.Context{}.WithContext(ctx)
}

// BlockByNumber returns a finalized EVM block at height, or the latest indexed block when omitted.
// It consults the archive for pruned blocks.
func (env *GigaEnvironment) BlockByNumber(ctx context.Context, height utils.Option[abevm.EvmHeight], transactions bool) (utils.Option[*abevm.EvmBlock], error) {
	head := env.EvmBlockNumber().Load()
	resolved := height.Or(head)
	if resolved > head || (resolved == 0 && !height.IsPresent()) {
		return utils.None[*abevm.EvmBlock](), nil
	}
	header, err := env.blockMetadata(ctx, resolved)
	if err != nil {
		return utils.None[*abevm.EvmBlock](), err
	}
	var found utils.Option[*abevm.EvmBlock]
	if metadata, ok := header.Get(); ok {
		found, err = env.indexedEvmBlock(ctx, metadata, transactions)
	} else {
		found, err = env.Router.BlockByNumber(ctx, utils.Some(resolved), transactions)
	}
	if env.Archive == nil || resolved == 0 || !errors.Is(err, abevm.ErrPruned) {
		return found, err
	}
	archived, archiveErr := env.Archive.BlockByNumber(ctx, resolved)
	return env.orArchived(ctx, found, err, archived, archiveErr, header, transactions)
}

func (env *GigaEnvironment) blockMetadata(ctx context.Context, height abevm.EvmHeight) (utils.Option[abevm.EvmBlockHeader], error) {
	if env.Receipts == nil {
		return utils.None[abevm.EvmBlockHeader](), nil
	}
	return env.Receipts.GetBlockMetadata(ctx, height)
}

// EvmWaitForBlock waits for a queryable block at height.
func (env *GigaEnvironment) EvmWaitForBlock(ctx context.Context, height abevm.EvmHeight) (*abevm.EvmBlock, error) {
	if err := env.Router.WaitForEvmHeight(ctx, height); err != nil {
		return nil, err
	}
	found, err := env.BlockByNumber(ctx, utils.Some(height), false)
	if err != nil {
		return nil, err
	}
	block, ok := found.Get()
	if !ok {
		return nil, fmt.Errorf("block %d unavailable after waiting for receipt indexing", height)
	}
	return block, nil
}

// BlockByHash returns the finalized EVM block with hash, or None when unknown.
// It consults the archive for blocks no longer held by this node.
func (env *GigaEnvironment) BlockByHash(ctx context.Context, hash common.Hash, transactions bool) (utils.Option[*abevm.EvmBlock], error) {
	var header utils.Option[abevm.EvmBlockHeader]
	if env.Receipts != nil {
		var err error
		header, err = env.Receipts.GetBlockMetadataByHash(ctx, hash)
		if err != nil {
			return utils.None[*abevm.EvmBlock](), err
		}
	}
	var found utils.Option[*abevm.EvmBlock]
	var err error
	if metadata, ok := header.Get(); ok {
		found, err = env.indexedEvmBlock(ctx, metadata, transactions)
	} else {
		found, err = env.legacyBlockByHash(ctx, hash, transactions)
	}
	if env.Archive == nil || found.IsPresent() || (err != nil && !errors.Is(err, abevm.ErrPruned)) {
		return found, err
	}
	archived, archiveErr := env.Archive.BlockByHash(ctx, hash)
	return env.orArchived(ctx, found, err, archived, archiveErr, header, transactions)
}

func (env *GigaEnvironment) legacyBlockByHash(ctx context.Context, hash common.Hash, transactions bool) (utils.Option[*abevm.EvmBlock], error) {
	found, err := env.Router.BlockByHash(ctx, hash, false)
	block, ok := found.Get()
	if err != nil || !ok {
		return found, err
	}
	header, err := env.blockMetadata(ctx, block.Height)
	if err != nil || header.IsPresent() {
		return utils.None[*abevm.EvmBlock](), err
	}
	if transactions {
		block.Txs, err = env.Router.EvmTransactions(ctx, block.Height, block.TxHashes)
		if err != nil {
			return utils.None[*abevm.EvmBlock](), err
		}
	}
	return found, nil
}

// orArchived returns the block the archive read returned with archiveErr, or found and err, this node's own
// answer, when the archive holds no such block at or below this node's committed head.
func (env *GigaEnvironment) orArchived(
	ctx context.Context,
	found utils.Option[*abevm.EvmBlock],
	err error,
	archived *archive.Block,
	archiveErr error,
	header utils.Option[abevm.EvmBlockHeader],
	transactions bool,
) (utils.Option[*abevm.EvmBlock], error) {
	switch {
	case errors.Is(archiveErr, archive.ErrNotFound):
		return found, err
	case archiveErr != nil && ctx.Err() != nil:
		// A read cut short by the request can fail with a connection error rather than the request's own.
		return utils.None[*abevm.EvmBlock](), ctx.Err()
	case archiveErr != nil:
		return utils.None[*abevm.EvmBlock](), fmt.Errorf("read the block from the archive: %w", archiveErr)
	case archived.Number > env.EvmBlockNumber().Load():
		// A restarted node executes again blocks the archive already holds.
		return found, err
	}
	block := archivedEvmBlock(archived, transactions)
	if metadata, ok := header.Get(); ok {
		if metadata.Height != block.Height || metadata.Hash() != block.Hash {
			return utils.None[*abevm.EvmBlock](), fmt.Errorf("archive block %d hash disagrees with EVM metadata", block.Height)
		}
		block.EvmBlockHeader = metadata
	}
	return utils.Some(block), nil
}

// indexedEvmBlock reads transaction bodies from the matching RoadBlock when requested.
func (env *GigaEnvironment) indexedEvmBlock(ctx context.Context, header abevm.EvmBlockHeader, transactions bool) (utils.Option[*abevm.EvmBlock], error) {
	block := &abevm.EvmBlock{EvmBlockHeader: header, Hash: header.Hash()}
	if transactions {
		hashes, err := env.Proxy.EvmBlockTxHashes(header.Height)
		if err != nil {
			return utils.None[*abevm.EvmBlock](), err
		}
		ordered, ok := hashes.Get()
		if !ok {
			return utils.None[*abevm.EvmBlock](), nil
		}
		block.TxHashes = ordered
		block.Txs, err = env.Router.EvmTransactions(ctx, header.Height, ordered)
		if err != nil {
			return utils.None[*abevm.EvmBlock](), err
		}
	}
	return utils.Some(block), nil
}

// archivedEvmBlock returns block as this node serves it.
func archivedEvmBlock(block *archive.Block, transactions bool) *abevm.EvmBlock {
	result := &abevm.EvmBlock{
		TxHashes: make([]common.Hash, len(block.Txs)),
		EvmBlockHeader: abevm.EvmBlockHeader{
			ParentHash: block.ParentHash,
			Height:     block.Number,
			Timestamp:  abevm.EvmTimestamp(block.UnixNano),
		},
		Hash: block.Hash,
	}
	for i, raw := range block.Txs {
		result.TxHashes[i] = abevm.RawTx(raw).Hash()
	}
	if transactions {
		result.Txs = make([]abevm.RawTx, len(block.Txs))
		for i, tx := range block.Txs {
			result.Txs[i] = tx
		}
	}
	return result
}

// EvmBlockTxHashes returns the indexed transaction hashes in execution order.
func (env *GigaEnvironment) EvmBlockTxHashes(height abevm.EvmHeight) (utils.Option[[]common.Hash], error) {
	return env.Proxy.EvmBlockTxHashes(height)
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
func (env *GigaEnvironment) HighestFinalizedBlock() int64 { return env.Router.HighestFinalizedBlock() }

// PeerCount returns the number of remote nodes this node holds a Giga connection with.
func (env *GigaEnvironment) PeerCount() int { return env.Router.PeerCount() }

// GenesisInitialHeight returns the height of the chain's first block.
func (env *GigaEnvironment) GenesisInitialHeight() abevm.EvmHeight {
	return utils.Clamp[abevm.EvmHeight](env.GenDoc.InitialHeight)
}
