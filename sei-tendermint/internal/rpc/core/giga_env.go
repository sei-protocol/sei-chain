package core

import (
	"context"

	"github.com/ethereum/go-ethereum/common"

	"github.com/sei-protocol/sei-chain/sei-db/bootstrap"
	abevm "github.com/sei-protocol/sei-chain/sei-tendermint/autobahn/evm"
	atypes "github.com/sei-protocol/sei-chain/sei-tendermint/autobahn/types"
	"github.com/sei-protocol/sei-chain/sei-tendermint/internal/p2p"
	"github.com/sei-protocol/sei-chain/sei-tendermint/types"
)

// GigaEnvironment provides RPC services for Autobahn and the EVM-only application.
type GigaEnvironment struct {
	*abevm.Proxy
	*bootstrap.ChainReader
	Router *p2p.GigaRouterCommon
	GenDoc *types.GenesisDoc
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
