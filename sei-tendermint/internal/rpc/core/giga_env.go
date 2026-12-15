package core

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/ethereum/go-ethereum/common"
	ethtypes "github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/eth/filters"

	sdk "github.com/sei-protocol/sei-chain/sei-cosmos/types"
	"github.com/sei-protocol/sei-chain/sei-db/archive"
	receiptdb "github.com/sei-protocol/sei-chain/sei-db/receipt_db"
	"github.com/sei-protocol/sei-chain/sei-db/receipt_db/logfilter"
	receipttypes "github.com/sei-protocol/sei-chain/sei-db/receipt_db/types"
	abevm "github.com/sei-protocol/sei-chain/sei-tendermint/autobahn/evm"
	atypes "github.com/sei-protocol/sei-chain/sei-tendermint/autobahn/types"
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
func (env *GigaEnvironment) GetBlockReceipts(blockNumber uint64) (utils.Option[[]receipttypes.ReceiptRecord], error) {
	if env.Receipts == nil {
		return utils.None[[]receipttypes.ReceiptRecord](), receiptdb.ErrNotConfigured
	}
	return env.Receipts.GetBlockReceipts(blockNumber)
}

// GetBlockStats returns the aggregate stats recorded when the block's receipts were written.
func (env *GigaEnvironment) GetBlockStats(ctx context.Context, blockNumber uint64) (receipttypes.BlockStats, error) {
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
func (env *GigaEnvironment) ReceiptHead() utils.AtomicRecv[int64] {
	if env.Receipts == nil {
		send := utils.NewAtomicSend(int64(-1))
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

// BlockByNumber returns a finalized EVM block at height, or the latest servable height when omitted, from the
// archive when this node no longer holds it. Future heights return None; heights neither holds and
// unrepresentable heights return a pruning error.
func (env *GigaEnvironment) BlockByNumber(ctx context.Context, height utils.Option[int64]) (utils.Option[*abevm.EvmBlock], error) {
	found, err := env.Router.BlockByNumber(ctx, height)
	number, ok := height.Get()
	if env.Archive == nil || !ok || number <= 0 || !errors.Is(err, abevm.ErrPruned) {
		return found, err
	}
	archived, archiveErr := env.Archive.BlockByNumber(ctx, utils.Clamp[uint64](number))
	return env.orArchived(ctx, found, err, archived, archiveErr)
}

// EvmWaitForBlock waits for a queryable block at height.
func (env *GigaEnvironment) EvmWaitForBlock(ctx context.Context, height int64) (*abevm.EvmBlock, error) {
	return env.Router.EvmWaitForBlock(ctx, height)
}

// BlockByHash returns the finalized EVM block with hash, from the archive when this node no longer holds it,
// or None when neither knows it.
func (env *GigaEnvironment) BlockByHash(ctx context.Context, hash common.Hash) (utils.Option[*abevm.EvmBlock], error) {
	found, err := env.Router.BlockByHash(ctx, hash)
	// This node answers an unknown or pruned block with None, and a block whose receipts it pruned with ErrPruned.
	if env.Archive == nil || found.IsPresent() || (err != nil && !errors.Is(err, abevm.ErrPruned)) {
		return found, err
	}
	archived, archiveErr := env.Archive.BlockByHash(ctx, hash)
	return env.orArchived(ctx, found, err, archived, archiveErr)
}

// orArchived returns the block the archive read returned with archiveErr, or found and err, this node's own
// answer, when the archive holds no such block at or below this node's committed head.
func (env *GigaEnvironment) orArchived(
	ctx context.Context,
	found utils.Option[*abevm.EvmBlock],
	err error,
	archived *archive.Block,
	archiveErr error,
) (utils.Option[*abevm.EvmBlock], error) {
	switch {
	case errors.Is(archiveErr, archive.ErrNotFound):
		return found, err
	case archiveErr != nil && ctx.Err() != nil:
		// A read cut short by the request can fail with a connection error rather than the request's own.
		return utils.None[*abevm.EvmBlock](), ctx.Err()
	case archiveErr != nil:
		return utils.None[*abevm.EvmBlock](), fmt.Errorf("read the block from the archive: %w", archiveErr)
	case archived.Number > utils.Clamp[uint64](env.EvmBlockNumber().Load()):
		// A restarted node executes again blocks the archive already holds.
		return found, err
	}
	return utils.Some(archivedEvmBlock(archived)), nil
}

// archivedEvmBlock returns block as this node serves it.
func archivedEvmBlock(block *archive.Block) *abevm.EvmBlock {
	txs := make([]abevm.RawTx, len(block.Txs))
	for i, tx := range block.Txs {
		txs[i] = tx
	}
	return &abevm.EvmBlock{
		ParentHash: block.ParentHash,
		Hash:       block.Hash,
		Height:     atypes.RoadHeight(block.Number),
		Time:       time.Unix(0, utils.Clamp[int64](block.UnixNano)),
		Txs:        txs,
	}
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

// EpochParams returns the consensus parameters of the epoch this node is processing blocks in.
func (env *GigaEnvironment) EpochParams() *atypes.EpochParams { return env.Router.EpochParams() }

// PeerCount returns the number of remote nodes this node holds a Giga connection with.
func (env *GigaEnvironment) PeerCount() int { return env.Router.PeerCount() }

// GenesisInitialHeight returns the height of the chain's first block.
func (env *GigaEnvironment) GenesisInitialHeight() int64 { return env.GenDoc.InitialHeight }
