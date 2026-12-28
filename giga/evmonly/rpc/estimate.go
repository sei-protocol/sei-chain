package rpc

import (
	"context"
	"errors"
	"fmt"
	"math/big"

	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/ethereum/go-ethereum/core"
	"github.com/ethereum/go-ethereum/core/vm"
	"github.com/ethereum/go-ethereum/export"
	ethrpc "github.com/ethereum/go-ethereum/rpc"

	"github.com/sei-protocol/sei-chain/giga/evmonly/rpc/rpcerr"
	abevm "github.com/sei-protocol/sei-chain/sei-tendermint/autobahn/evm"
)

type estimateAPI struct {
	backend     Backend
	limits      overrideLimits
	simulations simulationLimiter
	// afterCalls caps eth_estimateGasAfterCalls within simulations.
	afterCalls simulationLimiter
	// maxCalls caps the calls one eth_estimateGasAfterCalls request may apply; zero disables the
	// cap.
	maxCalls int
}

// EstimateGas returns a gas limit that lets args execute without running out
// of gas against the committed state after block, the latest by default, with
// the state and block overrides applied. Like eth_call it persists no state
// change; a call that reverts even at the highest allowed gas returns the
// revert error.
func (api *estimateAPI) EstimateGas(ctx context.Context, args export.TransactionArgs, block *ethrpc.BlockNumberOrHash, stateOverrides *export.StateOverride, blockOverrides *export.BlockOverrides) (hexutil.Uint64, error) {
	overrides, err := api.limits.callOverrides(stateOverrides, blockOverrides)
	if err != nil {
		return 0, err
	}
	return api.estimateAfterCalls(ctx, args, nil, block, overrides)
}

// EstimateGasAfterCalls returns what eth_estimateGas returns for args against the committed state
// after block, the latest by default, with the state override applied and then calls applied, in
// order.
func (api *estimateAPI) EstimateGasAfterCalls(ctx context.Context, args export.TransactionArgs, calls []export.TransactionArgs, block *ethrpc.BlockNumberOrHash, stateOverrides *export.StateOverride) (hexutil.Uint64, error) {
	if api.maxCalls > 0 && len(calls) > api.maxCalls {
		return 0, rpcerr.LimitExceeded(fmt.Errorf("eth_estimateGasAfterCalls: too many calls (%d > %d)", len(calls), api.maxCalls))
	}
	overrides, err := api.limits.callOverrides(stateOverrides, nil)
	if err != nil {
		return 0, err
	}
	if err := api.afterCalls.acquire(); err != nil {
		return 0, err
	}
	defer api.afterCalls.release()
	return api.estimateAfterCalls(ctx, args, calls, block, overrides)
}

// estimateAfterCalls returns the gas args needs against the committed state after block, the
// latest by default, with overrides applied and then calls applied, in order.
func (api *estimateAPI) estimateAfterCalls(
	ctx context.Context,
	args export.TransactionArgs,
	calls []export.TransactionArgs,
	block *ethrpc.BlockNumberOrHash,
	overrides abevm.CallOverrides,
) (hexutil.Uint64, error) {
	if err := api.simulations.acquire(); err != nil {
		return 0, err
	}
	defer api.simulations.release()
	selector := ethrpc.BlockNumberOrHashWithNumber(ethrpc.LatestBlockNumber)
	if block != nil {
		selector = *block
	}
	height, err := stateHeight(ctx, api.backend, selector)
	if err != nil {
		return 0, err
	}
	executionBlock, err := executionBlockAt(ctx, api.backend, height)
	if err != nil {
		return 0, err
	}
	// Every message is priced at the base fee it executes under.
	baseFee := overrides.BaseFee(executionBlock.BaseFee)
	chainID := new(big.Int).SetUint64(api.backend.EvmChainID())
	gasCap := callGasCap(api.backend.EvmChainConfig())
	callMsgs := make([]*core.Message, len(calls))
	for i := range calls {
		if err := calls[i].CallDefaults(gasCap, baseFee, chainID); err != nil {
			return 0, fmt.Errorf("call %d: %w", i, err)
		}
		callMsgs[i] = calls[i].ToMessage(baseFee, true)
	}
	// A zero (not nil) Gas leaves an omitted limit to default to the block gas
	// limit downstream, rather than the call gas cap.
	if args.Gas == nil {
		args.Gas = new(hexutil.Uint64)
	}
	if err := args.CallDefaults(gasCap, baseFee, chainID); err != nil {
		return 0, err
	}
	msg := args.ToMessage(baseFee, true)

	estimate, revert, err := api.estimate(ctx, callMsgs, msg, gasCap, executionBlock, overrides)
	if err != nil {
		if errors.Is(err, vm.ErrExecutionReverted) {
			return 0, rpcerr.ExecutionReverted(revert)
		}
		return 0, err
	}
	return hexutil.Uint64(estimate), nil
}

// estimate searches msg's gas up to gasCap with overrides and then calls applied, against the
// state after block.
func (api *estimateAPI) estimate(ctx context.Context, calls []*core.Message, msg *core.Message, gasCap uint64, block abevm.BlockRef, overrides abevm.CallOverrides) (uint64, []byte, error) {
	if len(calls) == 0 {
		return api.backend.EvmEstimateGasAt(ctx, msg, gasCap, block, overrides)
	}
	return api.backend.EvmEstimateGasAfterCallsAt(ctx, calls, msg, gasCap, block, overrides)
}
