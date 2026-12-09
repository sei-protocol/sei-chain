package rpc

import (
	"context"
	"errors"
	"fmt"
	"math/big"

	"github.com/ethereum/go-ethereum/accounts/abi"
	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/ethereum/go-ethereum/core"
	"github.com/ethereum/go-ethereum/export"
	"github.com/ethereum/go-ethereum/params"
	ethrpc "github.com/ethereum/go-ethereum/rpc"

	receiptdb "github.com/sei-protocol/sei-chain/sei-db/receipt_db"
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
	store   receiptdb.GigaReceiptStore
	blocks  *blockAPI
	limits  overrideLimits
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
	height, latest, err := stateHeight(ctx, api.backend, api.store, block)
	if err != nil {
		return nil, err
	}
	baseFee := overrides.BaseFee(api.backend.EvmBaseFee())
	chainID := new(big.Int).SetUint64(api.backend.EvmChainID())
	if err := args.CallDefaults(callGasCap(api.backend.EvmChainConfig()), baseFee, chainID); err != nil {
		return nil, err
	}
	msg := args.ToMessage(baseFee, true)

	result, err := api.execute(ctx, msg, height, latest, overrides)
	if err != nil {
		return nil, err
	}
	if len(result.Revert()) > 0 {
		return nil, newRevertError(result.Revert())
	}
	if result.Err != nil {
		return nil, result.Err
	}
	return result.Return(), nil
}

// execute runs msg with overrides against the latest committed state, or else
// against the state after the block at height.
func (api *callAPI) execute(ctx context.Context, msg *core.Message, height int64, latest bool, overrides abevm.CallOverrides) (*core.ExecutionResult, error) {
	if latest {
		return api.backend.EvmCall(ctx, msg, overrides)
	}
	block, err := api.blocks.executionBlockAt(ctx, height)
	if err != nil {
		return nil, err
	}
	return api.backend.EvmCallAt(ctx, msg, block, overrides)
}

// newRevertError builds the JSON-RPC error for a reverted call: code 3 with
// the raw revert data and, when decodable, the reason in the message.
func newRevertError(revert []byte) *revertError {
	reason, errUnpack := abi.UnpackRevert(revert)
	err := errors.New("execution reverted")
	if errUnpack == nil {
		err = fmt.Errorf("execution reverted: %v", reason)
	}
	return &revertError{error: err, reason: hexutil.Encode(revert)}
}

// revertError is a JSON-RPC error carrying an EVM revert reason.
type revertError struct {
	error
	reason string // revert reason, hex encoded
}

// ErrorCode returns the JSON-RPC error code for a revert.
// See: https://github.com/ethereum/wiki/wiki/JSON-RPC-Error-Codes-Improvement-Proposal
func (e *revertError) ErrorCode() int {
	return 3
}

// ErrorData returns the hex encoded revert reason.
func (e *revertError) ErrorData() any {
	return e.reason
}
