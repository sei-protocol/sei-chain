package rpc

import (
	"context"
	"math/big"

	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/ethereum/go-ethereum/core"
	"github.com/ethereum/go-ethereum/export"
	"github.com/ethereum/go-ethereum/params"
	ethrpc "github.com/ethereum/go-ethereum/rpc"

	"github.com/sei-protocol/sei-chain/giga/evmonly/rpc/rpcerr"
	abevm "github.com/sei-protocol/sei-chain/sei-tendermint/autobahn/evm"
)

// defaultCallGasCap is the call gas cap before Osaka. It matches evmrpc's simulation_gas_limit
// default.
const defaultCallGasCap = 10_000_000

// callGasCap returns the gas an eth_call, eth_estimateGas, eth_createAccessList or traced call may
// use under cfg, filling in an omitted gas limit and capping a caller-supplied one: the EIP-7825
// transaction gas cap once Osaka is scheduled, and defaultCallGasCap before.
func callGasCap(cfg *params.ChainConfig) uint64 {
	// Gated on Osaka being scheduled, as transaction admission is, so any transaction the node
	// admits can be estimated.
	if cfg.OsakaTime != nil {
		return params.MaxTxGas
	}
	return defaultCallGasCap
}

type callAPI struct {
	backend Backend
	limits  overrideLimits
}

// Call executes args as a read-only EVM message call against the committed
// state after block, in the context that block executed at, with the state and
// block overrides applied, and returns the return data. A head tag names the
// request's pinned head. It creates no transaction and persists no state change.
func (api *callAPI) Call(ctx context.Context, args export.TransactionArgs, block ethrpc.BlockNumberOrHash, stateOverrides *export.StateOverride, blockOverrides *export.BlockOverrides) (hexutil.Bytes, error) {
	overrides, err := api.limits.callOverrides(stateOverrides, blockOverrides)
	if err != nil {
		return nil, err
	}
	height, head, err := stateHeight(ctx, api.backend, block)
	if err != nil {
		return nil, err
	}
	baseFee := overrides.BaseFee(api.backend.EvmBaseFee())
	chainID := new(big.Int).SetUint64(api.backend.EvmChainID())
	if err := args.CallDefaults(callGasCap(api.backend.EvmChainConfig()), baseFee, chainID); err != nil {
		return nil, err
	}
	msg := args.ToMessage(baseFee, true)

	result, err := api.execute(ctx, msg, height, head, overrides)
	if err != nil {
		return nil, err
	}
	if len(result.Revert()) > 0 {
		return nil, rpcerr.ExecutionReverted(result.Revert())
	}
	if result.Err != nil {
		return nil, result.Err
	}
	return result.Return(), nil
}

// execute runs msg with overrides against the state after the block at height, reached through a
// head tag when head is set.
func (api *callAPI) execute(ctx context.Context, msg *core.Message, height int64, head bool, overrides abevm.CallOverrides) (*core.ExecutionResult, error) {
	block, err := executionBlockAt(ctx, api.backend, height)
	if err != nil {
		return nil, err
	}
	result, err := api.backend.EvmCallAt(ctx, msg, block, overrides)
	if pinnedStateMissing(head, err) {
		return api.backend.EvmCall(ctx, msg, overrides)
	}
	return result, err
}
