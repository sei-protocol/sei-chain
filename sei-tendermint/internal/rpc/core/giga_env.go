package core

import (
	"context"

	abapp "github.com/sei-protocol/sei-chain/sei-tendermint/autobahn/app"

	"github.com/ethereum/go-ethereum/common"

	abevm "github.com/sei-protocol/sei-chain/sei-tendermint/autobahn/evm"
	"github.com/sei-protocol/sei-chain/sei-tendermint/internal/p2p"
	"github.com/sei-protocol/sei-chain/sei-tendermint/libs/utils"
	"github.com/sei-protocol/sei-chain/sei-tendermint/types"
)

// GigaEnvironment provides RPC services for Autobahn and the EVM-only application.
type GigaEnvironment struct {
	*abapp.Proxy
	Router *p2p.GigaRouterCommon
	GenDoc *types.GenesisDoc
}

// BlockByNumber returns a finalized EVM block at height, or the latest servable height when omitted.
// Future heights return None; pruned or unrepresentable heights return a pruning error.
func (env *GigaEnvironment) BlockByNumber(ctx context.Context, height utils.Option[abevm.EvmHeight]) (utils.Option[*abevm.EvmBlock], error) {
	return env.Router.BlockByNumber(ctx, height)
}

// EvmWaitForBlock waits for a queryable block at height.
func (env *GigaEnvironment) EvmWaitForBlock(ctx context.Context, height abevm.EvmHeight) (*abevm.EvmBlock, error) {
	return env.Router.EvmWaitForBlock(ctx, height)
}

// BlockByHash returns the finalized EVM block with hash, or None when unknown.
func (env *GigaEnvironment) BlockByHash(ctx context.Context, hash common.Hash) (utils.Option[*abevm.EvmBlock], error) {
	return env.Router.BlockByHash(ctx, hash)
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
	return utils.Clamp[abevm.EvmHeight](env.GenDoc.InitialHeight)
}
