package rpc

import (
	"context"
	"math/big"

	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/ethereum/go-ethereum/core"
	ethtypes "github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/export"
	ethrpc "github.com/ethereum/go-ethereum/rpc"
)

// accessListResult is an eth_createAccessList response.
type accessListResult struct {
	AccessList *ethtypes.AccessList `json:"accessList"`
	Error      string               `json:"error,omitempty"`
	GasUsed    hexutil.Uint64       `json:"gasUsed"`
}

// CreateAccessList returns the access list args touches against the committed state after block,
// the latest by default, in the context that block executed at, the gas it uses with that list,
// and the error its execution ends with, if any. It creates no transaction and persists no state
// change.
func (api *callAPI) CreateAccessList(ctx context.Context, args export.TransactionArgs, block *ethrpc.BlockNumberOrHash) (*accessListResult, error) {
	selector := ethrpc.BlockNumberOrHashWithNumber(ethrpc.LatestBlockNumber)
	if block != nil {
		selector = *block
	}
	height, head, err := stateHeight(ctx, api.backend, selector)
	if err != nil {
		return nil, err
	}
	baseFee := api.backend.EvmBaseFee()
	chainID := new(big.Int).SetUint64(api.backend.EvmChainID())
	if err := args.CallDefaults(callGasCap(api.backend.EvmChainConfig()), baseFee, chainID); err != nil {
		return nil, err
	}
	accessList, result, err := api.createAccessList(ctx, args.ToMessage(baseFee, true), height, head)
	if err != nil {
		return nil, err
	}
	response := &accessListResult{AccessList: &accessList, GasUsed: hexutil.Uint64(result.UsedGas)}
	if result.Err != nil {
		response.Error = result.Err.Error()
	}
	return response, nil
}

// createAccessList builds msg's access list against the state after the block at height, reached
// through a head tag when head is set.
func (api *callAPI) createAccessList(ctx context.Context, msg *core.Message, height int64, head bool) (ethtypes.AccessList, *core.ExecutionResult, error) {
	block, err := executionBlockAt(ctx, api.backend, height)
	if err != nil {
		return nil, nil, err
	}
	accessList, result, err := api.backend.EvmCreateAccessListAt(ctx, msg, block)
	if pinnedStateMissing(head, err) {
		return api.backend.EvmCreateAccessList(ctx, msg)
	}
	return accessList, result, err
}
