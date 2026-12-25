package evmonly

import (
	"context"
	"sync/atomic"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/vm"

	abevm "github.com/sei-protocol/sei-chain/sei-tendermint/autobahn/evm"
)

// senderChain numbers a group of a block's transactions, from 1. They execute in order on one worker, each
// over the writes of those before it, so only writes from outside the group can invalidate them.
type senderChain int32

// noChain marks a transaction that executed on the block's starting state or on its accepted prefix.
const noChain senderChain = 0

// senderChains returns the indexes of each sender's transactions, in block order.
func senderChains(txs []abevm.EvmTx) [][]int { return groupBySender(txs).txs }

// runChains executes every chain, each on one worker, and numbers them from firstID.
func (r occSpeculativeRunner) runChains(ctx context.Context, pool *occWorkerPool, chains [][]int, firstID senderChain, source StateReader, results []occTxExecution) error {
	var claimed atomic.Int64
	return pool.Run(ctx, len(chains), func(workerCtx context.Context, _ int, _ int) error {
		stateDB := r.executor.acquireStateDB(nil)
		defer r.executor.releaseStateDB(stateDB)
		evm := vm.NewEVMWithCustomPrecompiles(r.blockCtx, stateDB, r.chainConfig, vm.Config{}, r.executor.customContracts)
		stateDB.SetEVM(evm)
		written := &pendingOverlay{base: source, accounts: map[common.Address]overlayAccount{}, storage: map[storageChangeKey]common.Hash{}}
		for {
			c := int(claimed.Add(1) - 1)
			if c >= len(chains) {
				return nil
			}
			if err := r.runChain(workerCtx, evm, stateDB, firstID+senderChain(c), chains[c], written, results); err != nil { //nolint:gosec // a block holds far fewer than 2^31 transactions.
				return err
			}
		}
	})
}

// runChain executes the transactions txs of chain id in order. It uses written, an overlay of the block's
// starting state, for what they have written so far.
func (r occSpeculativeRunner) runChain(
	ctx context.Context,
	evm *vm.EVM,
	stateDB *nativeStateDB,
	id senderChain,
	txs []int,
	written *pendingOverlay,
	results []occTxExecution,
) error {
	task := occExecutionTask{source: written.base, gasLimit: r.blockCtx.GasLimit}
	if len(txs) > 1 {
		clear(written.accounts)
		clear(written.storage)
		task.source, task.chain = written, id
	}
	for n, txIndex := range txs {
		if err := ctx.Err(); err != nil {
			return err
		}
		task.txIndex, task.txIndexUint = txIndex, uint(txIndex) //nolint:gosec // txIndex is non-negative.
		if err := r.executeTaskInto(ctx, evm, stateDB, task, results); err != nil {
			return err
		}
		if n+1 < len(txs) {
			indexChangesInto(written.accounts, written.storage, &results[txIndex].changeSet)
		}
	}
	return nil
}
