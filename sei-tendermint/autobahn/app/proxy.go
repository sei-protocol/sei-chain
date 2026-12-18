package app

import (
	"context"
	"fmt"
	"math/big"
	"time"

	abevm "github.com/sei-protocol/sei-chain/sei-tendermint/autobahn/evm"

	ethrpc "github.com/ethereum/go-ethereum/rpc"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core"
	ethtypes "github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/core/vm"
	"github.com/ethereum/go-ethereum/params"
	"github.com/holiman/uint256"

	proxymetrics "github.com/sei-protocol/sei-chain/sei-tendermint/autobahn/evm/metrics"
	"github.com/sei-protocol/sei-chain/sei-tendermint/autobahn/types"
	"github.com/sei-protocol/sei-chain/sei-tendermint/libs/utils"
)

// Proxy records application method timings and adapts EVM RPC inputs and results.
type Proxy struct{ app Application }

// NewProxy wraps an EVM application and records its method timings.
func NewProxy(app Application) *Proxy { return &Proxy{app: app} }

func (app *Proxy) Info() *ResponseInfo {
	defer proxymetrics.Observe("info", "sync")()
	return app.app.Info()
}

func (app *Proxy) LastBlockHeight() int64 {
	defer proxymetrics.Observe("last_block_height", "sync")()
	return app.app.LastBlockHeight()
}

// EvmBlockNumber returns the receipt-indexed EVM block head and its updates.
func (app *Proxy) EvmBlockNumber() utils.AtomicRecv[int64] {
	defer proxymetrics.Observe("evm_block_number", "sync")()
	return app.app.EvmBlockNumber()
}

func (app *Proxy) InitChain(req InitConfig) error {
	defer proxymetrics.Observe("init_chain", "sync")()
	return app.app.InitChain(req)
}

func (app *Proxy) RestoreBlockTime(blockTime time.Time) {
	defer proxymetrics.Observe("init_last_header", "sync")()
	app.app.RestoreBlockTime(blockTime)
}

// CheckTx checks a transaction with a verified sender for admission and marks rejection errors with ErrTxRejected.
func (app *Proxy) CheckTx(tx abevm.EvmTx) (CheckTxResp, error) {
	defer proxymetrics.Observe("check_tx", "sync")()
	res, err := app.app.CheckTx(tx)
	if err != nil {
		return CheckTxResp{}, fmt.Errorf("%w: %w", abevm.ErrTxRejected, err)
	}
	return res, nil
}

func (app *Proxy) EvmNonce(addr common.Address) uint64 {
	defer proxymetrics.Observe("evm_nonce", "sync")()
	return app.app.EvmNonce(addr)
}

// EvmCommittedNonce returns addr's nonce in the wrapped application's committed EVM state without
// waiting for a commit in flight.
func (app *Proxy) EvmCommittedNonce(addr common.Address) uint64 {
	defer proxymetrics.Observe("evm_committed_nonce", "sync")()
	return app.app.EvmCommittedNonce(addr)
}

func (app *Proxy) FinalizeBlock(ctx context.Context, req FinalizeBlockReq) (FinalizeBlockResp, error) {
	defer proxymetrics.Observe("finalize_block", "sync")()
	return app.app.FinalizeBlock(ctx, req)
}

func (app *Proxy) EvmCall(ctx context.Context, msg *core.Message, overrides abevm.CallOverrides) (*core.ExecutionResult, error) {
	defer proxymetrics.Observe("evm_call", "sync")()
	return app.app.EvmCall(ctx, msg, overrides)
}

func (app *Proxy) EvmEstimateGas(ctx context.Context, msg *core.Message, gasCap uint64, overrides abevm.CallOverrides) (uint64, []byte, error) {
	defer proxymetrics.Observe("evm_estimate_gas", "sync")()
	return app.app.EvmEstimateGas(ctx, msg, gasCap, overrides)
}

func (app *Proxy) EvmCallAt(ctx context.Context, msg *core.Message, block abevm.EvmBlockHeader, overrides abevm.CallOverrides) (*core.ExecutionResult, error) {
	defer proxymetrics.Observe("evm_call_at", "sync")()
	return app.app.EvmCallAt(ctx, msg, block.BlockRef(), overrides)
}

func (app *Proxy) EvmEstimateGasAt(ctx context.Context, msg *core.Message, gasCap uint64, block abevm.EvmBlockHeader, overrides abevm.CallOverrides) (uint64, []byte, error) {
	defer proxymetrics.Observe("evm_estimate_gas_at", "sync")()
	return app.app.EvmEstimateGasAt(ctx, msg, gasCap, block.BlockRef(), overrides)
}

func (app *Proxy) EvmEstimateGasAfterCalls(ctx context.Context, calls []*core.Message, msg *core.Message, gasCap uint64, overrides abevm.CallOverrides) (uint64, []byte, error) {
	defer proxymetrics.Observe("evm_estimate_gas_after_calls", "sync")()
	return app.app.EvmEstimateGasAfterCalls(ctx, calls, msg, gasCap, overrides)
}

func (app *Proxy) EvmEstimateGasAfterCallsAt(ctx context.Context, calls []*core.Message, msg *core.Message, gasCap uint64, block abevm.EvmBlockHeader, overrides abevm.CallOverrides) (uint64, []byte, error) {
	defer proxymetrics.Observe("evm_estimate_gas_after_calls_at", "sync")()
	return app.app.EvmEstimateGasAfterCallsAt(ctx, calls, msg, gasCap, block.BlockRef(), overrides)
}

func (app *Proxy) EvmCreateAccessList(ctx context.Context, msg *core.Message) (ethtypes.AccessList, *core.ExecutionResult, error) {
	defer proxymetrics.Observe("evm_create_access_list", "sync")()
	return app.app.EvmCreateAccessList(ctx, msg)
}

func (app *Proxy) EvmCreateAccessListAt(ctx context.Context, msg *core.Message, block abevm.EvmBlockHeader) (ethtypes.AccessList, *core.ExecutionResult, error) {
	defer proxymetrics.Observe("evm_create_access_list_at", "sync")()
	return app.app.EvmCreateAccessListAt(ctx, msg, block.BlockRef())
}

func (app *Proxy) EvmChainID() abevm.ChainID {
	defer proxymetrics.Observe("evm_chain_id", "sync")()
	return abevm.ChainID(app.app.EvmChainID())
}

func (app *Proxy) EvmChainConfig() *params.ChainConfig {
	defer proxymetrics.Observe("evm_chain_config", "sync")()
	return app.app.EvmChainConfig()
}

func (app *Proxy) EvmBaseFee() *big.Int {
	defer proxymetrics.Observe("evm_base_fee", "sync")()
	return app.app.EvmBaseFee()
}

func (app *Proxy) EvmNextBaseFee() *big.Int {
	defer proxymetrics.Observe("evm_next_base_fee", "sync")()
	return app.app.EvmNextBaseFee()
}

func (app *Proxy) EvmGasLimit() uint64 {
	defer proxymetrics.Observe("evm_gas_limit", "sync")()
	return app.app.EvmGasLimit()
}

func (app *Proxy) EvmMinGasPrice() *big.Int {
	defer proxymetrics.Observe("evm_min_gas_price", "sync")()
	return app.app.EvmMinGasPrice()
}

func (app *Proxy) EvmBlockContext(block abevm.EvmBlockHeader, state vm.StateDB) (vm.BlockContext, error) {
	defer proxymetrics.Observe("evm_block_context", "sync")()
	return app.app.EvmBlockContext(block.BlockRef(), state)
}

func (app *Proxy) EvmStateAt(ctx context.Context, height utils.Option[abevm.EvmHeight]) (vm.SeiStateDB, func(), error) {
	defer proxymetrics.Observe("evm_state_at", "sync")()
	number := ethrpc.LatestBlockNumber.Int64()
	if h, ok := height.Get(); ok {
		var err error
		number, err = applicationHeight(h)
		if err != nil {
			return nil, nil, err
		}
	}
	state, err := app.app.EvmStateAt(ctx, number)
	if err != nil {
		return nil, nil, err
	}
	return state, state.Close, nil
}

func (app *Proxy) EvmStateBeforeTx(ctx context.Context, block abevm.EvmBlockHeader, txs []abevm.RawTx) (vm.SeiStateDB, func(), error) {
	defer proxymetrics.Observe("evm_state_before_tx", "sync")()
	state, err := app.app.EvmStateBeforeTx(ctx, block.BlockRef(), txs)
	if err != nil {
		return nil, nil, err
	}
	return state, state.Close, nil
}

func (app *Proxy) AwaitCommits() error {
	defer proxymetrics.Observe("await_commits", "sync")()
	return app.app.AwaitCommits()
}

func (app *Proxy) EvmBalance(addr common.Address) uint256.Int {
	defer proxymetrics.Observe("evm_balance", "sync")()
	return app.app.EvmBalance(addr)
}

func (app *Proxy) EvmCode(addr common.Address) ([]byte, error) {
	defer proxymetrics.Observe("evm_code", "sync")()
	return app.app.EvmCode(addr), nil
}

func (app *Proxy) EvmStorage(addr common.Address, key common.Hash) (common.Hash, error) {
	defer proxymetrics.Observe("evm_storage", "sync")()
	return app.app.EvmStorage(addr, key), nil
}

func (app *Proxy) EvmBalanceAt(addr common.Address, height abevm.EvmHeight) (uint256.Int, error) {
	defer proxymetrics.Observe("evm_balance_at", "sync")()
	number, err := applicationHeight(height)
	if err != nil {
		return uint256.Int{}, err
	}
	return app.app.EvmBalanceAt(addr, number)
}

func (app *Proxy) EvmCodeAt(addr common.Address, height abevm.EvmHeight) ([]byte, error) {
	defer proxymetrics.Observe("evm_code_at", "sync")()
	number, err := applicationHeight(height)
	if err != nil {
		return nil, err
	}
	return app.app.EvmCodeAt(addr, number)
}

func (app *Proxy) EvmNonceAt(addr common.Address, height abevm.EvmHeight) (uint64, error) {
	defer proxymetrics.Observe("evm_nonce_at", "sync")()
	number, err := applicationHeight(height)
	if err != nil {
		return 0, err
	}
	return app.app.EvmNonceAt(addr, number)
}

func (app *Proxy) EvmStorageAt(addr common.Address, key common.Hash, height abevm.EvmHeight) (common.Hash, error) {
	defer proxymetrics.Observe("evm_storage_at", "sync")()
	number, err := applicationHeight(height)
	if err != nil {
		return common.Hash{}, err
	}
	return app.app.EvmStorageAt(addr, key, number)
}

// applicationHeight returns the signed height accepted by the execution application.
func applicationHeight(height abevm.EvmHeight) (int64, error) {
	number, ok := utils.SafeCast[int64](height)
	if !ok {
		return 0, fmt.Errorf("EVM block height %d exceeds int64", height)
	}
	return number, nil
}

// EpochRegistry returns the wrapped application's retained epoch window. It returns
// ErrWrongChainID when the committees of the window are not of the application's EVM chain ID.
func (app *Proxy) EpochRegistry() (*types.EpochRegistry, error) {
	defer proxymetrics.Observe("epoch_registry", "sync")()
	registry, err := app.app.EpochRegistry()
	if err != nil {
		return nil, err
	}
	if err := registry.VerifyChainID(abevm.ChainID(app.app.EvmChainID())); err != nil {
		return nil, err
	}
	return registry, nil
}
