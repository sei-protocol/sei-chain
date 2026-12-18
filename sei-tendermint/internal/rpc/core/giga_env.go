package core

import (
	"context"
	"fmt"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core"
	ethtypes "github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/core/vm"
	"github.com/ethereum/go-ethereum/eth/filters"
	ethrpc "github.com/ethereum/go-ethereum/rpc"
	"github.com/holiman/uint256"
	"github.com/sei-protocol/sei-chain/giga/evmonly/rpc"
	"github.com/sei-protocol/sei-chain/sei-db/receipt_db/logfilter"
	receipttypes "github.com/sei-protocol/sei-chain/sei-db/receipt_db/types"
	"github.com/sei-protocol/sei-chain/sei-tendermint/libs/utils"

	"github.com/sei-protocol/sei-chain/sei-db/bootstrap"
	abevm "github.com/sei-protocol/sei-chain/sei-tendermint/autobahn/evm"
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
func (env *GigaEnvironment) HighestFinalizedBlock() abevm.EvmHeight {
	return utils.Clamp[abevm.EvmHeight](env.Router.HighestFinalizedBlock())
}

// PeerCount returns the number of remote nodes this node holds a Giga connection with.
func (env *GigaEnvironment) PeerCount() int { return env.Router.PeerCount() }

// GenesisInitialHeight returns the height of the chain's first block.
func (env *GigaEnvironment) GenesisInitialHeight() abevm.EvmHeight {
	return utils.Clamp[abevm.EvmHeight](env.GenDoc.InitialHeight)
}

var _ rpc.Backend = (*GigaEnvironment)(nil)

func (env *GigaEnvironment) EvmChainID() abevm.ChainID {
	return abevm.ChainID(env.Proxy.EvmChainID())
}

func (env *GigaEnvironment) EvmBlockNumber() utils.AtomicRecv[abevm.EvmHeight] {
	return utils.MapAtomicRecv(env.Proxy.EvmBlockNumber(), utils.Clamp[abevm.EvmHeight])
}

func (env *GigaEnvironment) ReceiptHead() utils.AtomicRecv[abevm.EvmHeight] {
	return utils.MapAtomicRecv(env.ChainReader.ReceiptHead(), utils.Clamp[abevm.EvmHeight])
}

func (env *GigaEnvironment) LatestReceiptVersion() utils.Option[abevm.EvmHeight] {
	if height, ok := utils.SafeCast[abevm.EvmHeight](env.ChainReader.LatestReceiptVersion()); ok {
		return utils.Some(height)
	}
	return utils.None[abevm.EvmHeight]()
}

func (env *GigaEnvironment) EarliestBlock(ctx context.Context) abevm.EvmHeight {
	return abevm.EvmHeight(env.ChainReader.EarliestBlock(ctx))
}

func (env *GigaEnvironment) GetBlockReceipts(ctx context.Context, height abevm.EvmHeight) (utils.Option[[]receipttypes.ReceiptRecord], error) {
	return env.ChainReader.GetBlockReceipts(ctx, uint64(height))
}

func (env *GigaEnvironment) GetBlockStats(ctx context.Context, height abevm.EvmHeight) (receipttypes.BlockStats, error) {
	return env.ChainReader.GetBlockStats(ctx, uint64(height))
}

func (env *GigaEnvironment) BlockBloom(ctx context.Context, height abevm.EvmHeight) (ethtypes.Bloom, error) {
	return env.ChainReader.BlockBloom(ctx, uint64(height))
}

func (env *GigaEnvironment) FilterLogs(ctx context.Context, from, to abevm.EvmHeight, crit filters.FilterCriteria, budget *logfilter.LogBudget) ([]*ethtypes.Log, error) {
	return env.ChainReader.FilterLogs(ctx, uint64(from), uint64(to), crit, budget)
}

func applicationHeight(height abevm.EvmHeight) (int64, error) {
	n, ok := utils.SafeCast[int64](height)
	if !ok {
		return 0, fmt.Errorf("EVM block height %d exceeds int64", height)
	}
	return n, nil
}

func (env *GigaEnvironment) EvmBalanceAt(address common.Address, height abevm.EvmHeight) (uint256.Int, error) {
	n, err := applicationHeight(height)
	if err != nil {
		return uint256.Int{}, err
	}
	return env.Proxy.EvmBalanceAt(address, n)
}

func (env *GigaEnvironment) EvmCodeAt(address common.Address, height abevm.EvmHeight) ([]byte, error) {
	n, err := applicationHeight(height)
	if err != nil {
		return nil, err
	}
	return env.Proxy.EvmCodeAt(address, n)
}

func (env *GigaEnvironment) EvmNonceAt(address common.Address, height abevm.EvmHeight) (uint64, error) {
	n, err := applicationHeight(height)
	if err != nil {
		return 0, err
	}
	return env.Proxy.EvmNonceAt(address, n)
}

func (env *GigaEnvironment) EvmStorageAt(address common.Address, key common.Hash, height abevm.EvmHeight) (common.Hash, error) {
	n, err := applicationHeight(height)
	if err != nil {
		return common.Hash{}, err
	}
	return env.Proxy.EvmStorageAt(address, key, n)
}

func (env *GigaEnvironment) EvmStateAt(ctx context.Context, height utils.Option[abevm.EvmHeight]) (vm.SeiStateDB, func(), error) {
	h, ok := height.Get()
	if !ok {
		return env.Proxy.EvmStateAt(ctx, ethrpc.LatestBlockNumber.Int64())
	}
	n, err := applicationHeight(h)
	if err != nil {
		return nil, nil, err
	}
	return env.Proxy.EvmStateAt(ctx, n)
}

func (env *GigaEnvironment) EvmBlockContext(header abevm.EvmBlockHeader, state vm.StateDB) (vm.BlockContext, error) {
	return env.Proxy.EvmBlockContext(header.BlockRef(), state)
}

func (env *GigaEnvironment) EvmStateBeforeTx(ctx context.Context, header abevm.EvmBlockHeader, txs []abevm.RawTx) (vm.SeiStateDB, func(), error) {
	return env.Proxy.EvmStateBeforeTx(ctx, header.BlockRef(), txs)
}

func (env *GigaEnvironment) EvmCallAt(ctx context.Context, msg *core.Message, header abevm.EvmBlockHeader, overrides abevm.CallOverrides) (*core.ExecutionResult, error) {
	return env.Proxy.EvmCallAt(ctx, msg, header.BlockRef(), overrides)
}

func (env *GigaEnvironment) EvmEstimateGasAt(ctx context.Context, msg *core.Message, gasCap uint64, header abevm.EvmBlockHeader, overrides abevm.CallOverrides) (uint64, []byte, error) {
	return env.Proxy.EvmEstimateGasAt(ctx, msg, gasCap, header.BlockRef(), overrides)
}

func (env *GigaEnvironment) EvmEstimateGasAfterCallsAt(ctx context.Context, calls []*core.Message, msg *core.Message, gasCap uint64, header abevm.EvmBlockHeader, overrides abevm.CallOverrides) (uint64, []byte, error) {
	return env.Proxy.EvmEstimateGasAfterCallsAt(ctx, calls, msg, gasCap, header.BlockRef(), overrides)
}

func (env *GigaEnvironment) EvmCreateAccessListAt(ctx context.Context, msg *core.Message, header abevm.EvmBlockHeader) (ethtypes.AccessList, *core.ExecutionResult, error) {
	return env.Proxy.EvmCreateAccessListAt(ctx, msg, header.BlockRef())
}
