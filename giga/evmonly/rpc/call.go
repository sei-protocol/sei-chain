package rpc

import (
	"context"
	"math/big"

	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/ethereum/go-ethereum/export"
	"github.com/ethereum/go-ethereum/params"
	ethrpc "github.com/ethereum/go-ethereum/rpc"

	"github.com/sei-protocol/sei-chain/giga/evmonly/rpc/rpcerr"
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
	backend     Backend
	limits      overrideLimits
	simulations simulationLimiter
}

// Call executes args as a read-only EVM message call against the committed
// state after block, in the context that block executed at, with the state and
// block overrides applied, and returns the return data. A head tag names the
// request's pinned head. It creates no transaction and persists no state change.
func (api *callAPI) Call(ctx context.Context, args export.TransactionArgs, block ethrpc.BlockNumberOrHash, stateOverrides *export.StateOverride, blockOverrides *export.BlockOverrides) (hexutil.Bytes, error) {
	if err := api.simulations.acquire(); err != nil {
		return nil, err
	}
	defer api.simulations.release()
	overrides, err := api.limits.callOverrides(stateOverrides, blockOverrides)
	if err != nil {
		return nil, err
	}
	height, err := stateHeight(ctx, api.backend, block)
	if err != nil {
		return nil, err
	}
	executionBlock, err := executionBlockAt(ctx, api.backend, height)
	if err != nil {
		return nil, err
	}
	// The message is priced at the base fee it executes under.
	baseFee := overrides.BaseFee(executionBlock.BaseFee)
	chainID := new(big.Int).SetUint64(api.backend.EvmChainID())
	if err := args.CallDefaults(callGasCap(api.backend.EvmChainConfig()), baseFee, chainID); err != nil {
		return nil, err
	}
	result, err := api.backend.EvmCallAt(ctx, args.ToMessage(baseFee, true), executionBlock, overrides)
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
