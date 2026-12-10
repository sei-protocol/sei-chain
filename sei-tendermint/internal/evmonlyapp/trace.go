package evmonlyapp

import (
	"context"
	"errors"
	"fmt"
	"math"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/vm"
	"github.com/sei-protocol/sei-chain/sei-tendermint/libs/utils"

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
	blockCtx, err := a.traceBlockContext(number, block)
	if err != nil {
		return vm.BlockContext{}, err
	}
	return evmonly.EVMBlockContext(blockCtx, state), nil
}

// EvmStateAt returns the committed state after height, or the latest committed state for
// None. The caller must close the returned handle.
func (a *evmOnlyApplication) EvmStateAt(ctx context.Context, height utils.Option[abevm.EvmHeight]) (*abevm.StateHandle, error) {
	return a.openTraceState(height, func(executor *evmonly.Executor, view gigatypes.StateView) (vm.SeiStateDB, error) {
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
	blockCtx, err := a.traceBlockContext(number, block)
	if err != nil {
		return nil, err
	}
	parent := utils.Some(number - 1)
	req := evmonly.BlockRequest{Context: blockCtx, Txs: txs, TxsOrdered: true}
	return a.openTraceState(parent, func(executor *evmonly.Executor, view gigatypes.StateView) (vm.SeiStateDB, error) {
		return executor.ReplayState(ctx, view, req)
	})
}

// traceBlockContext returns the historical execution context, or ErrMissingBaseFee when no fee is recorded.
func (a *evmOnlyApplication) traceBlockContext(number abevm.EvmHeight, block abevm.BlockRef) (evmonly.BlockContext, error) {
	baseFee, ok := block.BaseFee.Get()
	if !ok {
		return evmonly.BlockContext{}, abevm.ErrMissingBaseFee
	}
	// The gas limit is fixed at InitChain, so the committed one is every block's.
	// The block hash only stamps receipts, so replay leaves it zero.
	unixNano, ok := utils.SafeCast[uint64](block.Timestamp.UnixNano())
	if !ok {
		return evmonly.BlockContext{}, fmt.Errorf("block %d timestamp is negative: %s", block.Height, block.Timestamp)
	}
	return a.blockContext(number, unixNano, a.EvmGasLimit(), baseFee, block.PrevRandao, block.ParentHash, common.Hash{}), nil
}

// openTraceState opens the committed EVM state after height, or the latest committed state when
// height is None, and returns the state build makes of it. A read the state store
// can no longer serve, such as one at a height pruned mid-replay, is returned as an error.
func (a *evmOnlyApplication) openTraceState(height utils.Option[abevm.EvmHeight], build func(*evmonly.Executor, gigatypes.StateView) (vm.SeiStateDB, error)) (_ *abevm.StateHandle, err error) {
	executor, err := a.loadedExecutor("trace")
	if err != nil {
		return nil, err
	}
	view, err := a.traceView(height)
	if err != nil {
		return nil, err
	}
	defer func() {
		if r := recover(); r != nil {
			view.Close()
			err = fmt.Errorf("replay the EVM state after block %d: %v", view.GetBlockHeight(), r)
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
// None.
func (a *evmOnlyApplication) traceView(height utils.Option[abevm.EvmHeight]) (gigatypes.StateView, error) {
	if !height.IsPresent() {
		return a.openSettledView(), nil
	}
	return a.evmStateAt(height.OrPanic("historical height"))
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
func blockNumber(block abevm.BlockRef) (abevm.EvmHeight, error) {
	if block.Height > math.MaxInt64 {
		return 0, fmt.Errorf("block number %d is out of range", block.Height)
	}
	return block.Height, nil
}
