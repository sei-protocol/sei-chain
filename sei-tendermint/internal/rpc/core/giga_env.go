package core

import (
	"context"

	atypes "github.com/sei-protocol/sei-chain/sei-tendermint/autobahn/types"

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

// EvmTransactions returns the requested transactions from a RoadBlock in hash order.
func (env *GigaEnvironment) EvmTransactions(ctx context.Context, height atypes.RoadHeight, hashes []common.Hash) ([]abevm.RawTx, error) {
	return env.Router.EvmTransactions(ctx, height, hashes)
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

// SyncStatus returns this node's RoadBlock synchronization cursors.
func (env *GigaEnvironment) SyncStatus() atypes.SyncStatus {
	return env.Router.SyncStatus()
}

// PeerCount returns the number of remote nodes this node holds a Giga connection with.
func (env *GigaEnvironment) PeerCount() int { return env.Router.PeerCount() }

// GenesisInitialHeight returns the height of the chain's first block.
func (env *GigaEnvironment) GenesisInitialHeight() abevm.EvmHeight {
	return utils.Clamp[abevm.EvmHeight](env.GenDoc.InitialHeight)
}
