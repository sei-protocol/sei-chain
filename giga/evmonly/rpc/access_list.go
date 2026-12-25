package rpc

import (
	"context"
	"errors"
	"math/big"

	"github.com/ethereum/go-ethereum/common/hexutil"
	ethtypes "github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/export"
	ethrpc "github.com/ethereum/go-ethereum/rpc"

	"github.com/sei-protocol/sei-chain/giga/evmonly"
	"github.com/sei-protocol/sei-chain/giga/evmonly/rpc/rpcerr"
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
	if err := api.simulations.acquire(); err != nil {
		return nil, err
	}
	defer api.simulations.release()
	selector := ethrpc.BlockNumberOrHashWithNumber(ethrpc.LatestBlockNumber)
	if block != nil {
		selector = *block
	}
	height, err := stateHeight(ctx, api.backend, selector)
	if err != nil {
		return nil, err
	}
	executionBlock, err := executionBlockAt(ctx, api.backend, height)
	if err != nil {
		return nil, err
	}
	// The message is priced at the base fee it executes under.
	baseFee := executionBlock.BaseFee
	chainID := new(big.Int).SetUint64(api.backend.EvmChainID())
	if err := args.CallDefaults(callGasCap(api.backend.EvmChainConfig()), baseFee, chainID); err != nil {
		return nil, err
	}
	accessList, result, err := api.backend.EvmCreateAccessListAt(ctx, args.ToMessage(baseFee, true), executionBlock)
	if err != nil {
		if errors.Is(err, evmonly.ErrAccessListUnstable) {
			return nil, rpcerr.LimitExceeded(err)
		}
		return nil, err
	}
	response := &accessListResult{AccessList: &accessList, GasUsed: hexutil.Uint64(result.UsedGas)}
	if result.Err != nil {
		response.Error = result.Err.Error()
	}
	return response, nil
}
