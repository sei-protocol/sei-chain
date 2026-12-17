package evmonly

import (
	"context"
	"math/big"
	"slices"
	"sync"
	"sync/atomic"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/vm"

	abevm "github.com/sei-protocol/sei-chain/sei-tendermint/autobahn/evm"
)

// speculationState is the executor's early-speculation bookkeeping.
type speculationState struct {
	// blocks holds each block being speculated ahead of execution, by block number.
	blocks map[abevm.EvmHeight]*earlySpeculation
	// recentChanges indexes, by block number, the changes of the executed blocks a speculation in
	// blocks may still be checked against, and of the last block executed.
	recentChanges map[abevm.EvmHeight]*pendingIndex
}

// earlySpeculation is a block's transactions speculated before the block executes.
type earlySpeculation struct {
	block PreparedBlock
	// base is the last block executed when the state was read; the state holds at least its writes.
	base    abevm.EvmHeight
	results []occTxExecution
	// done[i] reports that results[i] holds a finished speculation.
	done    []atomic.Bool
	claimed atomic.Int64
	// cancel stops the speculation's workers.
	cancel context.CancelFunc
	wg     sync.WaitGroup
}

// SpeculateEarly starts speculating b's transactions against the state the newest executed block
// left, so that executing b reuses every result no block executed in between invalidated. It returns
// without waiting, and does nothing unless early speculation is configured. The speculation stops
// when ctx ends or the block executes.
func (e *Executor) SpeculateEarly(ctx context.Context, b PreparedBlock) {
	if e.speculationSlots == nil || !e.useOCC(len(b.Txs)) {
		return
	}
	number := b.Context.Number
	// Read in this order so that the state holds at least base's writes: a block finishing in between
	// only adds writes that the check at execution treats as changes.
	base := abevm.EvmHeight(e.lastExecuted.Load())
	if number <= base {
		return
	}
	pending := e.pipelinePending()
	view := e.stateStore.OpenView()
	if view == nil {
		return
	}
	source := pending.overlay(gigaSnapshotStateReader{snapshot: view, missingState: e.missingState})

	ctx, cancel := context.WithCancel(ctx)
	s := &earlySpeculation{
		block:   b,
		base:    base,
		results: make([]occTxExecution, len(b.Txs)),
		done:    make([]atomic.Bool, len(b.Txs)),
		cancel:  cancel,
	}
	for state := range e.speculation.Lock() {
		if e.closed.Load() || state.blocks[number] != nil {
			cancel()
			view.Close()
			return
		}
		state.blocks[number] = s
		// Started under the lock, so a caller that finds s can wait for it.
		s.wg.Go(func() {
			defer view.Close()
			var workers sync.WaitGroup
			for range e.cfg.EarlySpeculationWorkers {
				workers.Go(func() { s.run(ctx, e, source) })
			}
			workers.Wait()
		})
	}
}

// run speculates claimed chunks of the block until every transaction is claimed or ctx ends,
// holding one of the executor's early slots per chunk.
func (s *earlySpeculation) run(ctx context.Context, e *Executor, source StateReader) {
	runner := newOCCSpeculativeRunner(e, s.block.Context, s.block.Txs, nil)
	hashes := &parentOnlyHashes{block: s.block.Context}
	runner.blockCtx.GetHash = func(number uint64) common.Hash {
		return hashes.get(abevm.EvmHeight(number))
	}
	stateDB := e.acquireStateDB(nil)
	defer e.releaseStateDB(stateDB)
	evm := vm.NewEVMWithCustomPrecompiles(runner.blockCtx, stateDB, runner.chainConfig, vm.Config{}, e.customContracts)
	stateDB.SetEVM(evm)
	n := len(s.block.Txs)
	batch := occChunkSize(n, e.cfg.EarlySpeculationWorkers)
	for {
		start := int(s.claimed.Add(int64(batch))) - batch
		if start >= n {
			return
		}
		release, err := e.speculationSlots.Acquire(ctx)
		if err != nil {
			return
		}
		for i := start; i < min(start+batch, n) && ctx.Err() == nil; i++ {
			task := occExecutionTask{
				txIndex:     i,
				txIndexUint: uint(i), //nolint:gosec // i is a non-negative transaction index.
				source:      source,
				gasLimit:    runner.blockCtx.GasLimit,
			}
			hashes.missed = false
			if err := runner.executeTaskInto(ctx, evm, stateDB, task, s.results); err != nil {
				break
			}
			// Left unfinished, so the transaction runs again when the block executes.
			if hashes.missed {
				continue
			}
			s.done[i].Store(true)
		}
		release()
	}
}

// parentOnlyHashes answers BLOCKHASH during an early speculation of block. It answers the parent's
// hash from block's context and records any other lookup as missed: the state a speculation reads
// predates the block starts that store the hashes of the blocks before it.
type parentOnlyHashes struct {
	block  BlockContext
	missed bool
}

func (h *parentOnlyHashes) get(n abevm.EvmHeight) common.Hash {
	if n+1 == h.block.Number && h.block.ParentHash != (common.Hash{}) {
		return h.block.ParentHash
	}
	h.missed = true
	return common.Hash{}
}

// recordExecutedChanges keeps the changes of the block whose commit just started, for checking early
// results against, and marks it the last block executed. It drops the changes no speculation needs.
func (e *Executor) recordExecutedChanges(blockNumber abevm.EvmHeight, changes *pendingIndex) {
	if e.speculationSlots == nil {
		return
	}
	for state := range e.speculation.Lock() {
		state.recentChanges[blockNumber] = changes
		// A speculation not yet in blocks that needs a dropped change is discarded at execution.
		oldest := blockNumber
		for _, s := range state.blocks {
			oldest = min(oldest, s.base+1)
		}
		for number := range state.recentChanges {
			if number < oldest {
				delete(state.recentChanges, number)
			}
		}
	}
	e.lastExecuted.Store(uint64(blockNumber))
}

// reuseEarlySpeculation fills results with the early speculation of req's block that neither a block
// executed since nor begin, the block's begin-blocker writes, invalidated, and reports which results it
// filled. It returns nil when the block was not speculated early, or was speculated for another context
// or against state too old to check.
func (e *Executor) reuseEarlySpeculation(ctx context.Context, req OrderedBlock, begin *StateChangeSet, results []occTxExecution) []bool {
	if e.speculationSlots == nil {
		return nil
	}
	number := req.Context.Number
	var s *earlySpeculation
	var between []*pendingIndex
	checkable := false
	for state := range e.speculation.Lock() {
		s = state.blocks[number]
		for other, speculation := range state.blocks {
			if other <= number {
				speculation.cancel()
				delete(state.blocks, other)
			}
		}
		checkable = s != nil
		for block := s.baseOrZero() + 1; checkable && block < number; block++ {
			changes := state.recentChanges[block]
			checkable = changes != nil
			between = append(between, changes)
		}
	}
	if s == nil {
		return nil
	}
	// The block's transactions execute after its begin blockers, which the speculation did not run.
	if begin != nil && !begin.IsEmpty() {
		between = append(between, newPendingIndex(begin))
	}
	s.wg.Wait()
	if !checkable || !sameBlockContext(s.block.Context, req.Context) {
		recordEarlyOutcome(ctx, earlyOutcomeDiscarded, len(results))
		return nil
	}
	for _, changes := range between {
		<-changes.ready
	}
	matched := s.matchResults(req.Txs)

	filled := make([]bool, len(results))
	var reused, stale, unfinished atomic.Int64
	ranges := occRanges(len(results), occChunkSize(len(results), e.cfg.OCCWorkers))
	err := e.occPool.Run(ctx, len(ranges), func(workerCtx context.Context, workerID int, workers int) error {
		for rangeIndex := workerID; rangeIndex < len(ranges); rangeIndex += workers {
			for i := ranges[rangeIndex].start; i < ranges[rangeIndex].end; i++ {
				j := matched[i]
				switch {
				case j < 0:
					unfinished.Add(1)
				// A write without a read carries the old value as its prior, so writes are checked too.
				case touchesAnyChange(s.results[j].readSet, between) || touchesAnyChange(s.results[j].writeSet, between):
					stale.Add(1)
				default:
					results[i] = rebaseCredits(s.results[j], between)
					filled[i] = true
					reused.Add(1)
				}
			}
		}
		return workerCtx.Err()
	})
	if err != nil {
		clear(results)
		return nil
	}
	recordEarlyOutcome(ctx, earlyOutcomeReused, int(reused.Load()))
	recordEarlyOutcome(ctx, earlyOutcomeStale, int(stale.Load()))
	recordEarlyOutcome(ctx, earlyOutcomeUnfinished, int(unfinished.Load()))
	return filled
}

// matchResults returns a completed speculative result index for each transaction, or -1 when absent.
func (s *earlySpeculation) matchResults(txs []abevm.EvmTx) []int {
	byHash := make(map[common.Hash]int, len(s.results))
	for i := range s.results {
		if s.done[i].Load() {
			byHash[s.block.Txs[i].Hash()] = i
		}
	}
	matched := make([]int, len(txs))
	for i, tx := range txs {
		hash := tx.Hash()
		j, ok := byHash[hash]
		matched[i] = -1
		if ok {
			matched[i] = j
			// Each result owns mutable receipts and logs, so it can only be reused once.
			delete(byHash, hash)
		}
	}
	return matched
}

func (s *earlySpeculation) baseOrZero() abevm.EvmHeight {
	if s == nil {
		return 0
	}
	return s.base
}

// stopEarlySpeculation stops every early speculation and waits for its workers.
func (e *Executor) stopEarlySpeculation() {
	if e.speculationSlots == nil {
		return
	}
	var stopped []*earlySpeculation
	for state := range e.speculation.Lock() {
		for number, s := range state.blocks {
			s.cancel()
			stopped = append(stopped, s)
			delete(state.blocks, number)
		}
	}
	for _, s := range stopped {
		s.wg.Wait()
	}
}

// touchesAnyChange reports whether any of keys names state one of blocks changed.
func touchesAnyChange(keys map[stateAccessKey]struct{}, blocks []*pendingIndex) bool {
	for key := range keys {
		for _, changes := range blocks {
			if key.kind == stateAccessStorage {
				if _, ok := changes.storage[storageChangeKey{address: key.address, key: key.slot}]; ok {
					return true
				}
				continue
			}
			if _, ok := changes.accounts[key.address]; ok {
				return true
			}
		}
	}
	return false
}

// rebaseCredits returns result with each account it only credited, and so never read, restarted from the
// state the newest of blocks left it in. The speculation saw the account as an older block left it.
func rebaseCredits(result occTxExecution, blocks []*pendingIndex) occTxExecution {
	var accounts []AccountChange
	for i, change := range result.changeSet.Accounts {
		delta := result.commutativeBalanceDeltas[change.Address]
		if delta == nil {
			continue
		}
		if _, ok := result.writeSet[stateAccessKey{kind: stateAccessBalance, address: change.Address}]; ok {
			continue
		}
		latest, ok := newestAccountState(blocks, change.Address, change.Prior.Balance)
		if !ok {
			continue
		}
		if accounts == nil {
			accounts = slices.Clone(result.changeSet.Accounts)
		}
		accounts[i].Prior = AccountState{Balance: cloneBig(latest.Balance), Nonce: latest.Nonce, Code: cloneBytes(latest.Code)}
		accounts[i].Account = AccountState{
			Balance: new(big.Int).Add(cloneBig(latest.Balance), delta),
			Nonce:   latest.Nonce,
			Code:    cloneBytes(latest.Code),
		}
	}
	if accounts != nil {
		result.changeSet.Accounts = accounts
	}
	return result
}

// newestAccountState returns addr's state after the last of blocks that changed it, and false when
// none did. Its balance is the one the last block that wrote the balance left, or prior when none did.
func newestAccountState(blocks []*pendingIndex, addr common.Address, prior *big.Int) (AccountState, bool) {
	var state AccountState
	found := false
	for i := len(blocks) - 1; i >= 0; i-- {
		account, ok := blocks[i].accounts[addr]
		if !ok {
			continue
		}
		if !found {
			state, found = account.state, true
		}
		if account.balanceChanged {
			state.Balance = account.state.Balance
			return state, true
		}
	}
	state.Balance = prior
	return state, found
}

// sameBlockContext reports whether a and b give execution the same block constants.
func sameBlockContext(a BlockContext, b BlockContext) bool {
	return a.Number == b.Number && a.Timestamp == b.Timestamp && a.GasLimit == b.GasLimit &&
		a.Coinbase == b.Coinbase && a.ParentHash == b.ParentHash && a.BlockHash == b.BlockHash &&
		a.PrevRandao == b.PrevRandao && a.ChainID == b.ChainID &&
		a.BaseFee == b.BaseFee && sameOptionalBig(a.BlobBaseFee, b.BlobBaseFee)
}

// sameOptionalBig reports whether a and b hold the same value, treating nil as its own value.
func sameOptionalBig(a *big.Int, b *big.Int) bool {
	if a == nil || b == nil {
		return a == nil && b == nil
	}
	return a.Cmp(b) == 0
}
