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

// simulationBlock returns the selected execution context, or just the current base fee for a head tag.
func simulationBlock(ctx context.Context, backend Backend, selector ethrpc.BlockNumberOrHash) (abevm.BlockRef, bool, error) {
	target, err := resolveStateTarget(ctx, backend, selector)
	if err != nil {
		return abevm.BlockRef{}, false, err
	}
	if target.latest {
		return abevm.BlockRef{BaseFee: backend.EvmBaseFee()}, true, nil
	}
	if target.block != nil {
		ref, err := executionBlockRef(ctx, backend, target.block)
		return ref, false, err
	}
	ref, err := executionBlockAt(ctx, backend, target.height)
	return ref, false, err
}

// Call executes args as a read-only EVM message call against the committed
// state after block, in the context that block executed at, with the state and
// block overrides applied, and returns the return data. A latest tag runs
// against the latest committed state. It creates no transaction and persists
// no state change.
func (api *callAPI) Call(ctx context.Context, args export.TransactionArgs, block ethrpc.BlockNumberOrHash, stateOverrides *export.StateOverride, blockOverrides *export.BlockOverrides) (hexutil.Bytes, error) {
	overrides, err := api.limits.callOverrides(stateOverrides, blockOverrides)
	if err != nil {
		return nil, err
	}
	ref, latest, err := simulationBlock(ctx, api.backend, block)
	if err != nil {
		return nil, err
	}
	baseFee := overrides.BaseFee(ref.BaseFee)
	chainID := new(big.Int).SetUint64(api.backend.EvmChainID())
	if err := args.CallDefaults(callGasCap(api.backend.EvmChainConfig()), baseFee, chainID); err != nil {
		return nil, err
	}
	msg := args.ToMessage(baseFee, true)

	result, err := api.execute(ctx, msg, ref, latest, overrides)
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

// execute runs msg with overrides against the latest committed state, or else
// against the state after the selected block.
func (api *callAPI) execute(ctx context.Context, msg *core.Message, block abevm.BlockRef, latest bool, overrides abevm.CallOverrides) (*core.ExecutionResult, error) {
	if latest {
		return api.backend.EvmCall(ctx, msg, overrides)
	}
	return api.backend.EvmCallAt(ctx, msg, block, overrides)
}
