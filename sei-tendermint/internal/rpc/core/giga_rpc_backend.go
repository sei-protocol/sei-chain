package core

import (
	"context"

	abapp "github.com/sei-protocol/sei-chain/sei-tendermint/autobahn/app"

	"github.com/ethereum/go-ethereum/common"
	ethtypes "github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/eth/filters"
	"github.com/sei-protocol/sei-chain/giga/evmonly/rpc"
	"github.com/sei-protocol/sei-chain/sei-db/receipt_db/logfilter"
	receipttypes "github.com/sei-protocol/sei-chain/sei-db/receipt_db/types"
	"github.com/sei-protocol/sei-chain/sei-tendermint/libs/utils"

	"github.com/sei-protocol/sei-chain/sei-db/bootstrap"
	abevm "github.com/sei-protocol/sei-chain/sei-tendermint/autobahn/evm"
	"github.com/sei-protocol/sei-chain/sei-tendermint/internal/p2p"
	"github.com/sei-protocol/sei-chain/sei-tendermint/types"
)

// GigaRPCBackend implements the EVM-only JSON-RPC backend for Autobahn.
type GigaRPCBackend struct {
	*abapp.Proxy
	*bootstrap.ChainReader
	Router *p2p.GigaRouterCommon
	GenDoc *types.GenesisDoc
}

// InsertTx admits input into this validator's mempool, or on a full node forwards
// it to the lane that the node picks for its sender, and returns the transaction hash.
func (env *GigaRPCBackend) InsertTx(ctx context.Context, input abevm.RawTx) (common.Hash, error) {
	return env.Router.InsertTx(ctx, input)
}

// EvmTransactionCount returns the committed EVM nonce for address.
func (env *GigaRPCBackend) EvmTransactionCount(address common.Address) uint64 {
	return env.EvmNonce(address)
}

// EvmPendingNonce returns the next nonce of address from this validator's mempool,
// or on a full node from the lane that the node picks for address.
func (env *GigaRPCBackend) EvmPendingNonce(ctx context.Context, address common.Address) (uint64, error) {
	return env.Router.EvmPendingNonce(ctx, address)
}

// HighestFinalizedBlock returns the highest block this node holds a CommitQC for.
func (env *GigaRPCBackend) HighestFinalizedBlock() abevm.EvmHeight {
	return utils.Clamp[abevm.EvmHeight](env.Router.HighestFinalizedBlock())
}

// PeerCount returns the number of remote nodes this node holds a Giga connection with.
func (env *GigaRPCBackend) PeerCount() int { return env.Router.PeerCount() }

// GenesisInitialHeight returns the height of the chain's first block.
func (env *GigaRPCBackend) GenesisInitialHeight() abevm.EvmHeight {
	return utils.Clamp[abevm.EvmHeight](env.GenDoc.InitialHeight)
}

var _ rpc.Backend = (*GigaRPCBackend)(nil)

func (env *GigaRPCBackend) LatestReceiptVersion() utils.Option[abevm.EvmHeight] {
	if height, ok := utils.SafeCast[abevm.EvmHeight](env.ChainReader.LatestReceiptVersion()); ok {
		return utils.Some(height)
	}
	return utils.None[abevm.EvmHeight]()
}

func (env *GigaRPCBackend) EarliestBlock(ctx context.Context) abevm.EvmHeight {
	return abevm.EvmHeight(env.ChainReader.EarliestBlock(ctx))
}

func (env *GigaRPCBackend) GetBlockReceipts(ctx context.Context, height abevm.EvmHeight) (utils.Option[[]receipttypes.ReceiptRecord], error) {
	return env.ChainReader.GetBlockReceipts(ctx, uint64(height))
}

func (env *GigaRPCBackend) GetBlockStats(ctx context.Context, height abevm.EvmHeight) (receipttypes.BlockStats, error) {
	return env.ChainReader.GetBlockStats(ctx, uint64(height))
}

func (env *GigaRPCBackend) BlockBloom(ctx context.Context, height abevm.EvmHeight) (ethtypes.Bloom, error) {
	return env.ChainReader.BlockBloom(ctx, uint64(height))
}

func (env *GigaRPCBackend) FilterLogs(ctx context.Context, from, to abevm.EvmHeight, crit filters.FilterCriteria, budget *logfilter.LogBudget) ([]*ethtypes.Log, error) {
	return env.ChainReader.FilterLogs(ctx, uint64(from), uint64(to), crit, budget)
}
