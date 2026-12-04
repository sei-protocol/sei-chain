package core

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/ethereum/go-ethereum/common"

	"github.com/sei-protocol/sei-chain/sei-db/archive"
	abevm "github.com/sei-protocol/sei-chain/sei-tendermint/autobahn/evm"
	atypes "github.com/sei-protocol/sei-chain/sei-tendermint/autobahn/types"
	"github.com/sei-protocol/sei-chain/sei-tendermint/internal/p2p"
	"github.com/sei-protocol/sei-chain/sei-tendermint/libs/utils"
	"github.com/sei-protocol/sei-chain/sei-tendermint/types"
)

// GigaEnvironment provides RPC services for Autobahn and the EVM-only application.
type GigaEnvironment struct {
	*abevm.Proxy
	Router *p2p.GigaRouterCommon
	GenDoc *types.GenesisDoc
	// Archive serves the blocks this node no longer holds. It is nil when the node has no archive.
	Archive archive.ArchivalReader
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
		// TODO: the archive keeps block times to the second, so an archived block's mixHash and milliTimestamp
		// differ from the ones this node served before it pruned the block. Storing block_time with nanoseconds
		// fixes it.
		Time: time.Unix(utils.Clamp[int64](block.Time), 0),
		Txs:  txs,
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

// PeerCount returns the number of remote nodes this node holds a Giga connection with.
func (env *GigaEnvironment) PeerCount() int { return env.Router.PeerCount() }

// GenesisInitialHeight returns the height of the chain's first block.
func (env *GigaEnvironment) GenesisInitialHeight() int64 { return env.GenDoc.InitialHeight }
