package evmonlyapp

import (
	"context"
	"errors"
	"fmt"
	"math"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/vm"
	"github.com/ethereum/go-ethereum/rpc"

	"github.com/sei-protocol/sei-chain/giga/evmonly"
	gigatypes "github.com/sei-protocol/sei-chain/sei-db/state_db/giga/types"
	abevm "github.com/sei-protocol/sei-chain/sei-tendermint/autobahn/evm"
)

var errTraceGenesis = errors.New("block 0 has no parent state to trace against")

// EvmBlockContext returns the EVM execution context of block, with BLOCKHASH reading earlier blocks'
// hashes from state.
func (a *evmOnlyApplication) EvmBlockContext(block abevm.BlockRef, state vm.StateDB) (vm.BlockContext, error) {
	number, err := blockNumber(block)
	if err != nil {
		return vm.BlockContext{}, err
	}
	return evmonly.EVMBlockContext(a.traceBlockContext(number, block), state), nil
}

// EvmStateAt returns the committed state after height, or the latest committed state for
// rpc.LatestBlockNumber. The caller must close the returned handle.
func (a *evmOnlyApplication) EvmStateAt(ctx context.Context, height int64) (*abevm.StateHandle, error) {
	open := func() (gigatypes.EVMStateView, error) { return a.traceView(ctx, height) }
	return a.openTraceState(open, func(executor *evmonly.Executor, view gigatypes.EVMStateView) (vm.SeiStateDB, error) {
		return executor.ViewState(view), nil
	})
}

// EvmStateBeforeTx returns the state before transaction len(txs) in block, after replaying txs.
// The caller must close the returned handle.
func (a *evmOnlyApplication) EvmStateBeforeTx(ctx context.Context, block abevm.BlockRef, txs []abevm.RawTx) (*abevm.StateHandle, error) {
	number, err := blockNumber(block)
	if err != nil {
		return nil, err
	}
	if number == 0 {
		return nil, errTraceGenesis
	}
	open := func() (gigatypes.EVMStateView, error) {
		return a.blockStartView(ctx, int64(number)) //nolint:gosec // G115: blockNumber bounds number to int64.
	}
	req := evmonly.BlockRequest{Context: a.traceBlockContext(number, block), Txs: txs, TxsOrdered: true}
	return a.openTraceState(open, func(executor *evmonly.Executor, view gigatypes.EVMStateView) (vm.SeiStateDB, error) {
		return executor.ReplayState(ctx, view, req)
	})
}

// traceBlockContext returns the context block executed at, at its base fee. The block hash, which
// only stamps receipts, is left zero.
func (a *evmOnlyApplication) traceBlockContext(number uint64, block abevm.BlockRef) evmonly.BlockContext {
	// The gas limit is fixed at InitChain, so the committed one is every block's.
	return a.blockContext(number, block.UnixNano, a.EvmGasLimit(), block.BaseFee, block.PrevRandao, block.ParentHash, common.Hash{})
}

// openTraceState returns the state build makes of the committed EVM state that open opens. A read
// of the state that fails, such as one at a height pruned mid-replay, is returned as an error.
func (a *evmOnlyApplication) openTraceState(
	open func() (gigatypes.EVMStateView, error),
	build func(*evmonly.Executor, gigatypes.EVMStateView) (vm.SeiStateDB, error),
) (_ *abevm.StateHandle, err error) {
	executor, err := a.loadedExecutor("trace")
	if err != nil {
		return nil, err
	}
	view, err := open()
	if err != nil {
		return nil, err
	}
	defer func() {
		if r := recover(); r != nil {
			height := view.GetBlockHeight()
			view.Close()
			err = recoveredReadError(fmt.Sprintf("replay the EVM state after block %d", height), r)
		}
	}()
	stateDB, err := build(executor, view)
	if err != nil {
		view.Close()
		return nil, err
	}
	return abevm.NewStateHandle(stateDB, view.Close), nil
}

// traceView opens the committed EVM state after height, or the latest committed state when height is
// rpc.LatestBlockNumber.
func (a *evmOnlyApplication) traceView(ctx context.Context, height int64) (gigatypes.EVMStateView, error) {
	if height == rpc.LatestBlockNumber.Int64() {
		return a.openSettledView(), nil
	}
	return a.evmStateAt(ctx, height)
}

// loadedExecutor returns the executor, which exists once the chain is initialized. action names the
// caller for its error message.
func (a *evmOnlyApplication) loadedExecutor(action string) (*evmonly.Executor, error) {
	for exec := range a.executor.Lock() {
		executor, ok := exec.Get()
		if !ok {
			return nil, fmt.Errorf("EVM-only %s attempted before InitChain", action)
		}
		return executor, nil
	}
	panic("unreachable")
}

// blockNumber returns the block height, which must fit in an int64.
func blockNumber(block abevm.BlockRef) (uint64, error) {
	if uint64(block.Height) > math.MaxInt64 {
		return 0, fmt.Errorf("block number %d is out of range", block.Height)
	}
	return uint64(block.Height), nil
}
