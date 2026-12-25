package evmonly

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"math"
	"math/big"
	"slices"
	"sort"
	"sync"
	"sync/atomic"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core"
	ethtypes "github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/core/vm"
	"github.com/ethereum/go-ethereum/params"
	abevm "github.com/sei-protocol/sei-chain/sei-tendermint/autobahn/evm"
	"github.com/sei-protocol/sei-chain/sei-tendermint/libs/utils"
)

const occMaxTxIncarnations = 10

const (
	occFallbackReasonConflict         = "conflict"
	occFallbackReasonGasLimit         = "gas_limit"
	occFallbackReasonGasOverflow      = "gas_overflow"
	occFallbackReasonMaxIncarnation   = "max_incarnation"
	occFallbackReasonWorkerPoolClosed = "worker_pool_closed"
)

type occTxExecution struct {
	txResult                 TxResult
	receipt                  *ethtypes.Receipt
	changeSet                StateChangeSet
	readSet                  occAccessSet
	writeSet                 occAccessSet
	gasUsed                  uint64
	gasLimit                 uint64
	commutativeBalanceDeltas []commutativeBalanceDelta
	shards                   occShardSet
	incarnation              int
	sourcePrefix             int
	// chain is the chain the result executed in, or noChain.
	chain senderChain
	err   error
}

type occTxRange struct {
	start     int
	end       int
	startUint uint
}

type occSpeculativeRunner struct {
	executor    *Executor
	context     BlockContext
	txs         []abevm.EvmTx
	chainConfig *params.ChainConfig
	blockCtx    vm.BlockContext
}

func newOCCSpeculativeRunner(e *Executor, context BlockContext, txs []abevm.EvmTx, source HistoryReader) occSpeculativeRunner {
	return occSpeculativeRunner{
		executor:    e,
		context:     context,
		txs:         txs,
		chainConfig: e.chainConfig(context),
		blockCtx:    EVMBlockContext(context, source),
	}
}

func (e *Executor) executeBlockOCC(ctx context.Context, req OrderedBlock, source StateReader, begin *StateChangeSet) (*BlockResult, error) {
	runner := newOCCSpeculativeRunner(e, req.Context, req.Txs, source)
	workers := min(e.cfg.OCCWorkers, len(req.Txs))
	executionPool := e.occPool

	results := make([]occTxExecution, len(req.Txs))
	e.blockPhases.SetPhase(phaseEarlySpeculation)
	early := e.reuseEarlySpeculation(ctx, req, begin, results)
	e.blockPhases.SetPhase(phaseOCCSpeculate)
	if err := runner.speculate(ctx, executionPool, workers, source, results, early); err != nil {
		if errors.Is(err, errOCCWorkerPoolClosed) {
			return e.executeBlockOCCSequentialFallback(ctx, req, source, occValidationResult{}, occFallbackReasonWorkerPoolClosed)
		}
		return nil, err
	}

	e.blockPhases.SetPhase(phaseOCCValidate)
	results, finalState, validation, err := e.validateBlockSTM(ctx, runner, executionPool, source, results)
	if errors.Is(err, errOCCMaxIncarnation) || errors.Is(err, errOCCWorkerPoolClosed) {
		reason := validation.fallbackReason
		switch {
		case errors.Is(err, errOCCWorkerPoolClosed):
			reason = occFallbackReasonWorkerPoolClosed
		case errors.Is(err, errOCCMaxIncarnation) && reason == "":
			reason = occFallbackReasonMaxIncarnation
		}
		return e.executeBlockOCCSequentialFallback(ctx, req, source, validation, reason)
	}
	if err != nil {
		return nil, err
	}
	defer releaseBlockSTMState(finalState)
	e.blockPhases.SetPhase(phaseOCCMerge)
	result, err := e.mergeOCCResults(ctx, results, finalState)
	if errors.Is(err, errOCCWorkerPoolClosed) {
		return e.executeBlockOCCSequentialFallback(ctx, req, source, validation, occFallbackReasonWorkerPoolClosed)
	}
	if err != nil {
		return nil, err
	}
	result.OCCStats = validation.stats(false)
	return result, nil
}

func (e *Executor) executeBlockOCCSequentialFallback(ctx context.Context, req OrderedBlock, source StateReader, validation occValidationResult, reason string) (*BlockResult, error) {
	if reason != "" {
		validation.fallbackReason = reason
	}
	result, err := e.executeBlockSequential(ctx, req, source)
	if err != nil {
		return nil, err
	}
	result.OCCStats = validation.stats(true)
	return result, nil
}

func (r occSpeculativeRunner) runRanges(
	ctx context.Context,
	pool *occWorkerPool,
	ranges []occTxRange,
	source StateReader,
	results []occTxExecution,
) error {
	if len(ranges) == 0 {
		return ctx.Err()
	}
	// Ranges are claimed as workers finish, so a slow slice does not idle the rest of the pass.
	var claimed atomic.Int64
	return pool.Run(ctx, len(ranges), func(workerCtx context.Context, _ int, _ int) error {
		stateDB := r.executor.acquireStateDB(nil)
		defer r.executor.releaseStateDB(stateDB)
		evm := vm.NewEVMWithCustomPrecompiles(r.blockCtx, stateDB, r.chainConfig, vm.Config{}, r.executor.customContracts)
		stateDB.SetEVM(evm)
		for {
			rangeIndex := int(claimed.Add(1) - 1)
			if rangeIndex >= len(ranges) {
				return nil
			}
			txRange := ranges[rangeIndex]
			for idx, idxUint := txRange.start, txRange.startUint; idx < txRange.end; idx, idxUint = idx+1, idxUint+1 {
				if err := workerCtx.Err(); err != nil {
					return err
				}
				task := occExecutionTask{
					txIndex:      idx,
					txIndexUint:  idxUint,
					incarnation:  0,
					sourcePrefix: 0,
					source:       source,
					gasLimit:     r.blockCtx.GasLimit,
				}
				if err := r.executeTaskInto(workerCtx, evm, stateDB, task, results); err != nil {
					return err
				}
			}
		}
	})
}

// speculate runs every transaction early speculation did not fill, all of them when filled is nil.
func (r occSpeculativeRunner) speculate(
	ctx context.Context,
	pool *occWorkerPool,
	workers int,
	source StateReader,
	results []occTxExecution,
	filled []bool,
) error {
	if chains := senderChains(r.txs); filled == nil && len(chains) < len(r.txs) {
		return r.runChains(ctx, pool, chains, 1, source, results)
	}
	if filled == nil {
		return r.runRanges(ctx, pool, occRanges(len(results), occChunkSize(len(results), workers)), source, results)
	}
	tasks := make([]occExecutionTask, 0, len(results))
	for i, done := range filled {
		if !done {
			tasks = append(tasks, occExecutionTask{
				txIndex:     i,
				txIndexUint: uint(i), //nolint:gosec // i is a non-negative transaction index.
				source:      source,
				gasLimit:    r.blockCtx.GasLimit,
			})
		}
	}
	return r.runTasks(ctx, pool, tasks, results)
}

func (r occSpeculativeRunner) runTasks(
	ctx context.Context,
	pool *occWorkerPool,
	tasks []occExecutionTask,
	results []occTxExecution,
) error {
	if len(tasks) == 0 {
		return ctx.Err()
	}
	return pool.Run(ctx, len(tasks), func(workerCtx context.Context, workerID int, workers int) error {
		stateDB := r.executor.acquireStateDB(nil)
		defer r.executor.releaseStateDB(stateDB)
		evm := vm.NewEVMWithCustomPrecompiles(r.blockCtx, stateDB, r.chainConfig, vm.Config{}, r.executor.customContracts)
		stateDB.SetEVM(evm)
		for taskIndex := workerID; taskIndex < len(tasks); taskIndex += workers {
			if err := workerCtx.Err(); err != nil {
				return err
			}
			if err := r.executeTaskInto(workerCtx, evm, stateDB, tasks[taskIndex], results); err != nil {
				return err
			}
		}
		return nil
	})
}

func (r occSpeculativeRunner) executeTaskInto(ctx context.Context, evm *vm.EVM, stateDB *nativeStateDB, task occExecutionTask, results []occTxExecution) error {
	result, err := r.executor.executeTxSpeculative(
		ctx,
		task.source,
		r.context,
		r.txs[task.txIndex],
		task.txIndex,
		task.txIndexUint,
		r.blockCtx.BaseFee,
		task.gasLimit,
		evm,
		stateDB,
	)
	if err != nil {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return ctxErr
		}
		result.err = err
	}
	result.incarnation = task.incarnation
	result.sourcePrefix = task.sourcePrefix
	result.chain = task.chain
	result.shards = result.touchedShards()
	results[task.txIndex] = result
	return nil
}

func occRanges(txCount int, chunkSize int) []occTxRange {
	chunkSize = max(chunkSize, 1)
	ranges := make([]occTxRange, 0, (txCount+chunkSize-1)/chunkSize)
	startUint := uint(0)
	for start := 0; start < txCount; {
		end := min(start+chunkSize, txCount)
		ranges = append(ranges, occTxRange{start: start, end: end, startUint: startUint})
		width := end - start
		start = end
		startUint += uint(width) //nolint:gosec // width is non-negative and bounded by txCount.
	}
	return ranges
}

func occChunkSize(txCount int, workers int) int {
	if txCount <= 0 || workers <= 0 {
		return 1
	}
	targetChunks := workers * 8
	chunkSize := (txCount + targetChunks - 1) / targetChunks
	return min(max(chunkSize, 1), 256)
}

func (e *Executor) executeTxSpeculative(
	ctx context.Context,
	source StateReader,
	block BlockContext,
	p abevm.EvmTx,
	txIndex int,
	txIndexUint uint,
	baseFee *big.Int,
	blockGasLimit uint64,
	evm *vm.EVM,
	stateDB *nativeStateDB,
) (occTxExecution, error) {
	if err := ctx.Err(); err != nil {
		return occTxExecution{}, err
	}
	stateDB.reset(source)
	stateDB.enableAccessTracking()
	evm.StateDB = stateDB
	stateDB.SetEVM(evm)
	gasPool := core.NewGasPool(blockGasLimit)
	txResult, receipt, err := e.executeTx(
		evm,
		stateDB,
		gasPool,
		block,
		p,
		txIndex,
		txIndexUint,
		baseFee,
	)
	readSet, writeSet := stateDB.takeAccessSets()
	gasLimit := p.Gas()
	if txResult.Rejected {
		// A rejected transaction occupies no block gas, so validation must not charge its declared limit.
		gasLimit = 0
	}
	result := occTxExecution{
		txResult:                 txResult,
		receipt:                  receipt,
		readSet:                  readSet,
		writeSet:                 writeSet,
		gasUsed:                  txResult.GasUsed,
		gasLimit:                 gasLimit,
		commutativeBalanceDeltas: stateDB.takeCommutativeBalanceDeltas(),
	}
	if err != nil {
		return result, fmt.Errorf("execute tx %d %s: %w", txIndex, p.Hash(), err)
	}
	stateDB.ChangeSetInto(&result.changeSet)
	return result, nil
}

type blockSTMValidationState struct {
	prefix            *blockSTMState
	writes            *stateAccessIndex
	txShards          []occShardSet
	cumulativeGasUsed uint64
	nextToValidate    int
	// passLookahead is how many results the next parallel pass looks ahead over.
	passLookahead int
	// passCumulative is the parallel passes' cumulative-gas buffer, reused across the block.
	passCumulative []uint64
}

func newBlockSTMValidationState(source StateReader, txCount int) *blockSTMValidationState {
	return &blockSTMValidationState{
		prefix:        newBlockSTMState(source),
		writes:        newStateAccessIndex(),
		txShards:      make([]occShardSet, txCount),
		passLookahead: occMinPassLookahead,
	}
}

func acquireBlockSTMValidationState(source StateReader, txCount int) *blockSTMValidationState {
	return &blockSTMValidationState{
		prefix:        acquireBlockSTMState(source),
		writes:        acquireStateAccessIndex(),
		txShards:      make([]occShardSet, txCount),
		passLookahead: occMinPassLookahead,
	}
}

// indexResults records which state every result touched and wrote.
func (s *blockSTMValidationState) indexResults(ctx context.Context, pool *occWorkerPool, results []occTxExecution) error {
	for i := range results {
		s.txShards[i] = results[i].shards
	}
	return s.writes.indexResults(ctx, pool, results, s.txShards)
}

func (e *Executor) validateBlockSTM(
	ctx context.Context,
	runner occSpeculativeRunner,
	pool *occWorkerPool,
	source StateReader,
	results []occTxExecution,
) ([]occTxExecution, *blockSTMState, occValidationResult, error) {
	state := acquireBlockSTMValidationState(source, len(results))
	defer releaseStateAccessIndex(state.writes)
	var returnedPrefix bool
	defer func() {
		if !returnedPrefix {
			releaseBlockSTMState(state.prefix)
		}
	}()
	validation := occValidationResult{}
	if err := state.indexResults(ctx, pool, results); err != nil {
		return nil, nil, validation, err
	}
	regrouped, err := runner.regroupConflicts(ctx, pool, source, results, state.writes, &validation)
	if err != nil {
		return nil, nil, validation, err
	}
	if regrouped {
		state.writes.reset()
		if err := state.indexResults(ctx, pool, results); err != nil {
			return nil, nil, validation, err
		}
	}
	var backoff serialBackoff
	for state.nextToValidate < len(results) {
		if backoff.parallelPassDue(state.nextToValidate) {
			accepted, err := e.acceptValidatedPrefix(ctx, runner, pool, results, state, &validation)
			if err != nil {
				return nil, nil, validation, err
			}
			if state.nextToValidate == len(results) {
				break
			}
			backoff.record(state.nextToValidate, accepted)
		}
		end := backoff.serialEnd(state.nextToValidate, len(results))
		rerun, err := validateBlockSTMFrontier(ctx, runner, results, state, &validation, end)
		if err != nil {
			return nil, nil, validation, err
		}
		if rerun == nil {
			continue
		}
		if replaced := &results[rerun.txIndex]; replaced.chain != noChain {
			// The rest of the chain executed over the writes being replaced, so they now conflict with it.
			state.writes.addAllAt(rerun.txIndex, replaced.writeSet)
		}
		if err := runner.runTasks(ctx, pool, []occExecutionTask{*rerun}, results); err != nil {
			return nil, nil, validation, err
		}
		state.txShards[rerun.txIndex] = results[rerun.txIndex].shards
		// The rerun's writes join the index; the previous incarnation's stay, which can only cost a
		// later transaction a rerun it did not need, never miss a conflict.
		state.writes.addAllAt(rerun.txIndex, results[rerun.txIndex].writeSet)
		state.writes.addCommutativeBalanceDeltasAt(rerun.txIndex, results[rerun.txIndex].commutativeBalanceDeltas)
	}
	returnedPrefix = true
	return results, state.prefix, validation, nil
}

// serialBackoff decides how far the serial frontier runs before the next parallel pass.
//
// The frontier alternates between a parallel pass, which accepts every result up to the first one
// that needs attention, and the serial frontier, which handles that one. A block whose transactions
// depend on each other one after another makes every parallel pass accept nothing, so after a pass
// that accepts too little to pay for itself the serial frontier keeps going for a stretch that
// doubles each time it happens again, and resets once a pass accepts enough.
type serialBackoff struct {
	until   int
	stretch int
}

// parallelPassDue reports whether the frontier at nextToValidate has left the serial stretch.
func (b *serialBackoff) parallelPassDue(nextToValidate int) bool {
	return nextToValidate >= b.until
}

// record sets the serial stretch that follows a parallel pass which accepted accepted results.
func (b *serialBackoff) record(nextToValidate int, accepted int) {
	if accepted >= occMinParallelValidation {
		b.stretch = 0
		return
	}
	b.stretch = max(2*b.stretch, occMinParallelValidation)
	b.until = nextToValidate + b.stretch
}

// serialEnd returns the index the serial frontier runs up to, at least one past nextToValidate and
// never past n.
func (b *serialBackoff) serialEnd(nextToValidate int, n int) int {
	return min(n, max(b.until, nextToValidate+1))
}

// validateBlockSTMFrontier accepts results in block order on the calling goroutine until it reaches
// end or a result that has to be rerun, which it returns as a task.
func validateBlockSTMFrontier(
	ctx context.Context,
	runner occSpeculativeRunner,
	results []occTxExecution,
	state *blockSTMValidationState,
	validation *occValidationResult,
	end int,
) (*occExecutionTask, error) {
	for state.nextToValidate < end {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		txIndex := state.nextToValidate
		txIndexUint := uint(txIndex) //nolint:gosec // transaction count is bounded by available memory.
		result := &results[txIndex]
		validation.validationCount++
		needsRerun, err := needsSTMRerun(
			validation,
			state.writes,
			result,
			state.cumulativeGasUsed,
			runner.blockCtx.GasLimit,
			result.sourcePrefix,
			txIndex,
			txIndex,
		)
		if err != nil {
			return nil, err
		}
		if needsRerun {
			rerun, err := newSTMRerunTask(
				validation,
				result,
				txIndex,
				txIndexUint,
				state.prefix,
				availableGas(runner.blockCtx.GasLimit, state.cumulativeGasUsed),
			)
			if err != nil {
				return nil, err
			}
			return &rerun, nil
		}
		if result.gasUsed > math.MaxUint64-state.cumulativeGasUsed {
			validation.fallbackReason = occFallbackReasonGasOverflow
			return nil, errors.New(occFallbackReasonGasOverflow)
		}
		state.cumulativeGasUsed += result.gasUsed
		state.prefix.apply(result)
		state.nextToValidate++
	}
	return nil, nil
}

func needsSTMRerun(
	validation *occValidationResult,
	writes *stateAccessIndex,
	result *occTxExecution,
	cumulativeGasUsed uint64,
	gasLimit uint64,
	sourcePrefix int,
	txIndex int,
	nextToValidate int,
) (bool, error) {
	if result.err != nil {
		if txIndex == nextToValidate && sourcePrefix >= txIndex {
			return false, result.err
		}
		return nextToValidate > sourcePrefix, nil
	}
	if err := stmGasValidationError(validation, result, cumulativeGasUsed, gasLimit); err != nil {
		if txIndex == nextToValidate && sourcePrefix >= txIndex {
			return false, err
		}
		return nextToValidate > sourcePrefix, nil
	}
	return !validateSTMResultAgainstPrefix(validation, writes, result, cumulativeGasUsed, gasLimit, sourcePrefix, txIndex), nil
}

func newSTMRerunTask(
	validation *occValidationResult,
	result *occTxExecution,
	txIndex int,
	txIndexUint uint,
	source StateReader,
	gasLimit uint64,
) (occExecutionTask, error) {
	nextIncarnation := result.incarnation + 1
	if nextIncarnation >= occMaxTxIncarnations {
		validation.fallbackReason = occFallbackReasonMaxIncarnation
		return occExecutionTask{}, errOCCMaxIncarnation
	}
	validation.rerunCount++
	validation.maxIncarnation = max(validation.maxIncarnation, utils.Clamp[uint64](nextIncarnation))
	return occExecutionTask{
		txIndex:      txIndex,
		txIndexUint:  txIndexUint,
		incarnation:  nextIncarnation,
		sourcePrefix: txIndex,
		source:       source,
		gasLimit:     gasLimit,
	}, nil
}

func availableGas(gasLimit uint64, cumulativeGasUsed uint64) uint64 {
	if cumulativeGasUsed >= gasLimit {
		return 0
	}
	return gasLimit - cumulativeGasUsed
}

var errOCCMaxIncarnation = errors.New("occ max incarnation reached")

type occExecutionTask struct {
	txIndex      int
	txIndexUint  uint
	incarnation  int
	sourcePrefix int
	source       StateReader
	gasLimit     uint64
	chain        senderChain
}

type occValidationResult struct {
	fallbackReason  string
	rerunCount      uint64
	maxIncarnation  uint64
	conflictCount   uint64
	validationCount uint64
	conflicts       map[occConflictAggregationKey]uint64
}

type occConflictAggregationKey struct {
	access  string
	kind    stateAccessKind
	address common.Address
	slot    common.Hash
}

// validateSTMResultAgainstPrefix reports whether the result at txIndex, executed against the prefix
// [0, sourcePrefix), still holds once the writes at [sourcePrefix, txIndex) are accepted, recording
// every conflict it finds.
func validateSTMResultAgainstPrefix(
	validation *occValidationResult,
	writes *stateAccessIndex,
	result *occTxExecution,
	cumulativeGasUsed uint64,
	gasLimit uint64,
	sourcePrefix int,
	txIndex int,
) bool {
	if err := stmGasValidationError(validation, result, cumulativeGasUsed, gasLimit); err != nil {
		return false
	}
	conflictsBefore := validation.conflictCount
	validation.addConflicts("read", writes, result.readSet, sourcePrefix, txIndex, result.chain)
	validation.addConflicts("write", writes, result.writeSet, sourcePrefix, txIndex, result.chain)
	if validation.conflictCount == conflictsBefore {
		return true
	}
	validation.fallbackReason = occFallbackReasonConflict
	return false
}

func stmGasValidationError(validation *occValidationResult, result *occTxExecution, cumulativeGasUsed uint64, gasLimit uint64) error {
	reason, err := stmGasFailure(result, cumulativeGasUsed, gasLimit)
	if err != nil {
		validation.fallbackReason = reason
	}
	return err
}

// stmGasFailure returns the fallback reason and error for a result that does not fit the block gas
// accounting after cumulativeGasUsed, or an empty reason and nil error when it does.
func stmGasFailure(result *occTxExecution, cumulativeGasUsed uint64, gasLimit uint64) (string, error) {
	if result.gasUsed > math.MaxUint64-cumulativeGasUsed {
		return occFallbackReasonGasOverflow, errors.New(occFallbackReasonGasOverflow)
	}
	if cumulativeGasUsed > gasLimit || result.gasLimit > gasLimit-cumulativeGasUsed {
		return occFallbackReasonGasLimit, core.ErrGasLimitReached
	}
	return "", nil
}

func (r *occValidationResult) addConflicts(access string, writes *stateAccessIndex, set occAccessSet, sourcePrefix int, txIndex int, chain senderChain) {
	for i := range set.addrs {
		entry := set.addrs[i]
		for kind := stateAccessAccount; kind <= stateAccessCode; kind++ {
			if entry.kinds&stateAccessBit(kind) == 0 {
				continue
			}
			key := stateAccessKey{kind: kind, address: entry.address}
			if !writes.conflictsWithin(key, sourcePrefix, txIndex, chain) {
				continue
			}
			r.recordConflict(access, key)
		}
	}
	for i := range set.storage {
		slot := set.storage[i]
		key := stateAccessKey{kind: stateAccessStorage, address: slot.address, slot: slot.key}
		if !writes.conflictsWithin(key, sourcePrefix, txIndex, chain) {
			continue
		}
		r.recordConflict(access, key)
	}
}

func (r *occValidationResult) recordConflict(access string, key stateAccessKey) {
	if r.conflicts == nil {
		r.conflicts = map[occConflictAggregationKey]uint64{}
	}
	r.conflictCount++
	r.conflicts[occConflictAggregationKey{
		access:  access,
		kind:    key.kind,
		address: key.address,
		slot:    key.slot,
	}]++
}

func (r occValidationResult) stats(fallback bool) OCCStats {
	stats := OCCStats{
		Attempted:       true,
		Fallback:        fallback,
		RerunCount:      r.rerunCount,
		MaxIncarnation:  r.maxIncarnation,
		ConflictCount:   r.conflictCount,
		ValidationCount: r.validationCount,
	}
	if fallback {
		stats.FallbackReason = r.fallbackReason
	}
	if len(r.conflicts) == 0 {
		return stats
	}
	keys := make([]occConflictAggregationKey, 0, len(r.conflicts))
	for key := range r.conflicts {
		keys = append(keys, key)
	}
	sort.Slice(keys, func(i, j int) bool {
		left, right := keys[i], keys[j]
		if left.access != right.access {
			return left.access < right.access
		}
		if left.kind != right.kind {
			return left.kind < right.kind
		}
		if cmp := bytes.Compare(left.address[:], right.address[:]); cmp != 0 {
			return cmp < 0
		}
		return bytes.Compare(left.slot[:], right.slot[:]) < 0
	})
	for _, key := range keys {
		stats.ConflictSamples = append(stats.ConflictSamples, OCCConflictCount{
			Access:  key.access,
			Kind:    key.kind.String(),
			Address: key.address,
			Slot:    key.slot,
			Count:   r.conflicts[key],
		})
	}
	return stats
}

func (k stateAccessKind) String() string {
	switch k {
	case stateAccessAccount:
		return "account"
	case stateAccessBalance:
		return "balance"
	case stateAccessNonce:
		return "nonce"
	case stateAccessCode:
		return "code"
	case stateAccessStorage:
		return "storage"
	default:
		return "unknown"
	}
}

// occMergeChunk is how many results one worker copies into the block result at a time.
const occMergeChunk = 1024

// fillMergedResults copies each result's outcome and receipt into blockResult in block order.
func fillMergedResults(ctx context.Context, pool *occWorkerPool, blockResult *BlockResult, results []occTxExecution) error {
	if pool == nil || len(results) < 2*occMergeChunk {
		blockResult.GasUsed, _ = fillMergedRange(blockResult, results, 0, len(results), 0, 0)
		return ctx.Err()
	}
	chunkSize := min(occMergeChunk, max(256, (len(results)+pool.workers*2-1)/(pool.workers*2)))
	chunks := (len(results) + chunkSize - 1) / chunkSize
	gasBefore := make([]uint64, chunks+1)
	logsBefore := make([]uint, chunks+1)
	err := pool.Run(ctx, chunks, func(workerCtx context.Context, workerID int, workers int) error {
		for c := workerID; c < chunks; c += workers {
			var gas uint64
			var logs uint
			end := min((c+1)*chunkSize, len(results))
			for i := c * chunkSize; i < end; i++ {
				gas += results[i].gasUsed
				if results[i].receipt != nil {
					logs += uint(len(results[i].receipt.Logs))
				}
			}
			gasBefore[c+1] = gas
			logsBefore[c+1] = logs
		}
		return workerCtx.Err()
	})
	if err != nil {
		return err
	}
	for c := range chunks {
		gasBefore[c+1] += gasBefore[c]
		logsBefore[c+1] += logsBefore[c]
	}
	err = pool.Run(ctx, chunks, func(workerCtx context.Context, workerID int, workers int) error {
		for c := workerID; c < chunks; c += workers {
			fillMergedRange(blockResult, results, c*chunkSize, min((c+1)*chunkSize, len(results)), gasBefore[c], logsBefore[c])
		}
		return workerCtx.Err()
	})
	if err != nil {
		return err
	}
	blockResult.GasUsed = gasBefore[chunks]
	return nil
}

// fillMergedRange fills results [start, end) into blockResult, continuing from gasUsed and logIndex.
func fillMergedRange(blockResult *BlockResult, results []occTxExecution, start int, end int, gasUsed uint64, logIndex uint) (uint64, uint) {
	for i := start; i < end; i++ {
		result := &results[i]
		gasUsed += result.gasUsed
		result.txResult.CumulativeGasUsed = gasUsed
		if result.receipt != nil {
			result.receipt.CumulativeGasUsed = gasUsed
			result.receipt.TransactionIndex = uint(i) //nolint:gosec // i is a non-negative transaction index.
			for _, log := range result.receipt.Logs {
				log.TxIndex = result.receipt.TransactionIndex
				log.Index = logIndex
				logIndex++
			}
		}
		blockResult.Txs[i] = result.txResult
		blockResult.Receipts[i] = result.receipt
	}
	return gasUsed, logIndex
}

func (e *Executor) mergeOCCResults(ctx context.Context, results []occTxExecution, finalState *blockSTMState) (*BlockResult, error) {
	blockResult, err := e.acquireBlockResult(ctx, len(results))
	if err != nil {
		return nil, err
	}
	blockResult.prepareIndexedResults(len(results))
	if err := fillMergedResults(ctx, e.occPool, blockResult, results); err != nil {
		blockResult.Release()
		return nil, err
	}
	if err := finalState.changeSetIntoParallel(ctx, e.occPool, &blockResult.ChangeSet); err != nil {
		blockResult.Release()
		return nil, err
	}
	return blockResult, nil
}

// blockSTMState is the accepted prefix of a block's state, split into address shards so that
// applying results and emitting the changeset can proceed shard by shard on different workers.
type blockSTMState struct {
	source StateReader
	shards [occStateShards]blockSTMShard
}

// blockSTMAccount holds an accepted account change and whether its Account.Balance is owned by the
// shard (safe to mutate in place for subsequent commutative credits).
type blockSTMAccount struct {
	change       AccountChange
	balanceOwned bool
}

// blockSTMShard holds the accepted writes for the addresses of one shard.
type blockSTMShard struct {
	// An account's Prior, and a slot's PriorValue, is its value before the block: the prior the first
	// accepted write to it carried. No transaction ahead of that writer wrote it, so what it read was
	// the pre-block value. Later writers read an earlier writer's value.
	accountIndex map[common.Address]int
	accounts     []blockSTMAccount
	storageIndex map[storageChangeKey]int
	storage      []StorageChange
}

var blockSTMStatePool = sync.Pool{
	New: func() any {
		return &blockSTMState{}
	},
}

func newBlockSTMState(source StateReader) *blockSTMState {
	if source == nil {
		source = NewMemoryState()
	}
	return &blockSTMState{source: source}
}

func acquireBlockSTMState(source StateReader) *blockSTMState {
	if source == nil {
		source = NewMemoryState()
	}
	state := blockSTMStatePool.Get().(*blockSTMState)
	state.source = source
	return state
}

func releaseBlockSTMState(state *blockSTMState) {
	if state == nil {
		return
	}
	state.source = nil
	for i := range state.shards {
		shard := &state.shards[i]
		if len(shard.accounts) > 0 {
			if cap(shard.accounts) > occMaxPooledShardEntries {
				shard.accounts = nil
				shard.accountIndex = nil
			} else {
				clear(shard.accounts)
				shard.accounts = shard.accounts[:0]
				clear(shard.accountIndex)
			}
		} else if len(shard.accountIndex) > 0 {
			clear(shard.accountIndex)
		}
		if len(shard.storage) > 0 {
			if cap(shard.storage) > occMaxPooledShardEntries {
				shard.storage = nil
				shard.storageIndex = nil
			} else {
				clear(shard.storage)
				shard.storage = shard.storage[:0]
				clear(shard.storageIndex)
			}
		} else if len(shard.storageIndex) > 0 {
			clear(shard.storageIndex)
		}
	}
	blockSTMStatePool.Put(state)
}

func (s *blockSTMState) shard(addr common.Address) *blockSTMShard {
	return &s.shards[occShardOf(addr)]
}

func (s *blockSTMState) GetBalance(addr common.Address) *big.Int {
	shard := s.shard(addr)
	if idx, ok := shard.accountIndex[addr]; ok {
		return cloneBig(shard.accounts[idx].change.Account.Balance)
	}
	return s.source.GetBalance(addr)
}

func (s *blockSTMState) GetNonce(addr common.Address) uint64 {
	shard := s.shard(addr)
	if idx, ok := shard.accountIndex[addr]; ok {
		return shard.accounts[idx].change.Account.Nonce
	}
	return s.source.GetNonce(addr)
}

func (s *blockSTMState) GetCode(addr common.Address) []byte {
	shard := s.shard(addr)
	if idx, ok := shard.accountIndex[addr]; ok {
		return cloneBytes(shard.accounts[idx].change.Account.Code)
	}
	return s.source.GetCode(addr)
}

func (s *blockSTMState) GetState(addr common.Address, key common.Hash) common.Hash {
	shard := s.shard(addr)
	if idx, ok := shard.storageIndex[storageChangeKey{address: addr, key: key}]; ok {
		return shard.storage[idx].Value
	}
	return s.source.GetState(addr, key)
}

type occApplyCache struct {
	valid   bool
	address common.Address
	index   int
}

// apply folds one accepted result into the prefix.
func (s *blockSTMState) apply(result *occTxExecution) {
	s.applyOwned(result, occAllShards, 0, nil)
}

// applyOwned folds the parts of one accepted result whose addresses fall in the shards owns
// reports true for. Two callers with disjoint ownership can run concurrently.
//
// Results must be applied in block order, each once, for every account and slot to keep the first
// writer's prior.
func (s *blockSTMState) applyOwned(result *occTxExecution, owns occShardSet, shardHint int, cache *occApplyCache) {
	accounts := result.changeSet.Accounts
	deltas := result.commutativeBalanceDeltas
	hasDeltas := len(deltas) > 0
	for i := range accounts {
		change := &accounts[i]
		shardID := occShardOf(change.Address)
		if !owns.has(shardID) {
			continue
		}
		shard := &s.shards[shardID]
		var delta *big.Int
		if hasDeltas {
			delta = findCommutativeBalanceDelta(deltas, change.Address)
		}
		var idx int
		var ok bool
		if cache != nil && cache.valid && cache.address == change.Address {
			idx = cache.index
			ok = true
		} else {
			idx, ok = shard.accountIndex[change.Address]
		}
		if !ok {
			if shard.accountIndex == nil {
				capHint := max(shardHint, 8)
				shard.accountIndex = make(map[common.Address]int, capHint)
				shard.accounts = make([]blockSTMAccount, 0, capHint)
			}
			entry := blockSTMAccount{change: AccountChange{Address: change.Address, Account: change.Prior, Prior: change.Prior}}
			// Only the fields the transaction wrote are folded in: one it left alone holds the value it
			// read, which a transaction ahead of it may since have changed.
			//
			// A credit is never zero, so an account credited without a balance write has a changed
			// balance, and so a change here; one whose credit a balance write undid has nothing to fold.
			switch {
			case delta != nil && !result.writeSet.hasBalanceWrite(change.Address):
				balance := cloneBig(entry.change.Account.Balance)
				entry.change.Account.Balance = balance.Add(balance, delta)
				entry.balanceOwned = true
			case change.BalanceChanged():
				entry.change.Account.Balance = change.Account.Balance
			}
			if change.NonceChanged() {
				entry.change.Account.Nonce = change.Account.Nonce
			}
			if change.CodeChanged() {
				entry.change.Account.Code = change.Account.Code
			}
			idx = len(shard.accounts)
			shard.accountIndex[change.Address] = idx
			shard.accounts = append(shard.accounts, entry)
			if cache != nil && delta != nil {
				cache.valid = true
				cache.address = change.Address
				cache.index = idx
			}
			continue
		}
		if cache != nil && delta != nil && (!cache.valid || cache.address != change.Address) {
			cache.valid = true
			cache.address = change.Address
			cache.index = idx
		}
		entry := &shard.accounts[idx]
		accepted := &entry.change
		switch {
		case delta != nil && !result.writeSet.hasBalanceWrite(change.Address):
			if !entry.balanceOwned {
				accepted.Account.Balance = cloneBig(accepted.Account.Balance)
				entry.balanceOwned = true
			}
			accepted.Account.Balance.Add(accepted.Account.Balance, delta)
		case change.BalanceChanged():
			accepted.Account.Balance = change.Account.Balance
			entry.balanceOwned = false
		}
		if change.NonceChanged() {
			accepted.Account.Nonce = change.Account.Nonce
		}
		if change.CodeChanged() {
			accepted.Account.Code = change.Account.Code
		}
	}
	storage := result.changeSet.Storage
	for i := range storage {
		change := storage[i]
		shardID := occShardOf(change.Address)
		if !owns.has(shardID) {
			continue
		}
		shard := &s.shards[shardID]
		key := storageChangeKey{address: change.Address, key: change.Key}
		if idx, ok := shard.storageIndex[key]; ok {
			change.PriorValue = shard.storage[idx].PriorValue
			shard.storage[idx] = change
			continue
		}
		if shard.storageIndex == nil {
			shard.storageIndex = make(map[storageChangeKey]int, 8)
		}
		shard.storageIndex[key] = len(shard.storage)
		shard.storage = append(shard.storage, change)
	}
}

func (s *blockSTMState) ChangeSet() StateChangeSet {
	var changes StateChangeSet
	s.ChangeSetInto(&changes)
	return changes
}

// ChangeSetInto writes the block's net state changes, in canonical order, on the calling goroutine.
func (s *blockSTMState) ChangeSetInto(changes *StateChangeSet) {
	changes.Reset()
	// Every entry a shard holds is an upper bound on what it contributes, so the set never grows.
	accountCount, storageCount := 0, 0
	for i := range s.shards {
		accountCount += len(s.shards[i].accounts)
		storageCount += len(s.shards[i].storage)
	}
	changes.Accounts = slices.Grow(changes.Accounts, accountCount)
	changes.Storage = slices.Grow(changes.Storage, storageCount)
	for i := range s.shards {
		s.shards[i].changeSetInto(changes)
	}
}

func compareAccountChange(a, b AccountChange) int {
	return bytes.Compare(a.Address[:], b.Address[:])
}

// changeSetInto appends the shard's net changes, in canonical order, to changes. Shards partition
// the address space in canonical order, so appending shard by shard yields a canonically ordered
// changeset.
func (h *blockSTMShard) changeSetInto(changes *StateChangeSet) {
	if len(h.accounts) > 0 {
		start := len(changes.Accounts)
		changes.Accounts = slices.Grow(changes.Accounts, len(h.accounts))
		for i := range h.accounts {
			change := &h.accounts[i].change
			if change.NonceChanged() || change.CodeChanged() || change.BalanceChanged() {
				changes.Accounts = append(changes.Accounts, *change)
			}
		}
		slices.SortFunc(changes.Accounts[start:], compareAccountChange)
	}
	if len(h.storage) > 0 {
		start := len(changes.Storage)
		changes.Storage = slices.Grow(changes.Storage, len(h.storage))
		for i := range h.storage {
			if change := h.storage[i]; change.Value != change.PriorValue {
				changes.Storage = append(changes.Storage, change)
			}
		}
		slices.SortFunc(changes.Storage[start:], compareStorageChange)
	}
}

const (
	spanAccount uint8 = 1 << iota
	spanBalance
	spanNonce
	spanCode
	spanTouched
	spanCommutativeBalance
)

// addrWriteSpans records the write index spans for all non-storage access kinds on one address.
type addrWriteSpans struct {
	present            uint8
	account            txIndexSpan
	balance            txIndexSpan
	nonce              txIndexSpan
	code               txIndexSpan
	touched            txIndexSpan
	commutativeBalance txIndexSpan
}

// stateAccessIndex records, per state key and per address, the range of transaction indexes that
// wrote it. It is split into address shards so that disjoint shards can be filled concurrently.
type stateAccessIndex struct {
	shards [occStateShards]stateAccessShard
}

// stateAccessShard indexes the writes to the addresses of one shard.
type stateAccessShard struct {
	addrs            map[common.Address]addrWriteSpans
	storage          map[storageChangeKey]txIndexSpan
	hasAccountWrites bool
}

// txIndexSpan is the lowest and highest transaction index recorded for one key.
type txIndexSpan struct {
	first int32
	last  int32
	// chain is the chain every recorded writer executed in, or noChain when they differ.
	chain senderChain
}

// overlaps reports whether a write in the span would invalidate an access by a transaction of chain that
// executed against the prefix [0, lo) and sits at index hi. A transaction executes over the earlier writes
// of its own chain, so they do not.
func (s txIndexSpan) overlaps(lo int32, hi int32, chain senderChain) bool {
	return s.last >= lo && s.first < hi && (chain == noChain || s.chain != chain)
}

// widen returns the span that covers both s and other.
func (s txIndexSpan) widen(other txIndexSpan) txIndexSpan {
	if s.chain != other.chain {
		s.chain = noChain
	}
	return txIndexSpan{first: min(s.first, other.first), last: max(s.last, other.last), chain: s.chain}
}

func clampSpanBound(index int) int32 {
	if index >= math.MaxInt32 {
		return math.MaxInt32
	}
	if index <= math.MinInt32 {
		return math.MinInt32
	}
	return int32(index)
}

func widenSpan(present *uint8, bit uint8, dst *txIndexSpan, span txIndexSpan) {
	if *present&bit != 0 {
		*dst = dst.widen(span)
		return
	}
	*present |= bit
	*dst = span
}

var stateAccessIndexPool = sync.Pool{
	New: func() any {
		return &stateAccessIndex{}
	},
}

func newStateAccessIndex() *stateAccessIndex {
	return &stateAccessIndex{}
}

func acquireStateAccessIndex() *stateAccessIndex {
	return stateAccessIndexPool.Get().(*stateAccessIndex)
}

func releaseStateAccessIndex(idx *stateAccessIndex) {
	if idx == nil {
		return
	}
	idx.reset()
	stateAccessIndexPool.Put(idx)
}

// reset forgets every recorded write.
func (i *stateAccessIndex) reset() {
	for s := range i.shards {
		shard := &i.shards[s]
		shard.hasAccountWrites = false
		if len(shard.addrs) > occMaxPooledShardEntries {
			shard.addrs = nil
		} else if len(shard.addrs) > 0 {
			clear(shard.addrs)
		}
		if len(shard.storage) > occMaxPooledShardEntries {
			shard.storage = nil
		} else if len(shard.storage) > 0 {
			clear(shard.storage)
		}
	}
}

func (i *stateAccessIndex) shard(addr common.Address) *stateAccessShard {
	return &i.shards[occShardOf(addr)]
}

// conflictsWithin reports whether a write recorded for key would invalidate a read or write of it
// by a transaction that executed against the prefix [0, lo) and sits at index hi, i.e. whether the
// key was written at an index in [lo, hi) outside the transaction's own chain. Only the first and last write of a key are recorded, so
// the answer can be a false positive when both fall outside the range with a gap across it; it is
// never a false negative, and a false positive costs one rerun, not correctness.
func (i *stateAccessIndex) conflictsWithin(key stateAccessKey, lo int, hi int, chain senderChain) bool {
	if lo >= hi {
		return false
	}
	if key.kind == stateAccessStorage {
		return i.conflictsWithinStorage(key.address, key.slot, lo, hi, chain)
	}
	return i.conflictsWithinAddrKinds(key.address, stateAccessBit(key.kind), lo, hi, chain)
}

func (i *stateAccessIndex) conflictsWithinAddrKinds(addr common.Address, kinds uint8, lo int, hi int, chain senderChain) bool {
	if lo >= hi || kinds == 0 {
		return false
	}
	entry, ok := i.shard(addr).addrs[addr]
	if !ok {
		return false
	}
	lo32, hi32 := clampSpanBound(lo), clampSpanBound(hi)
	if entry.present&spanAccount != 0 && entry.account.overlaps(lo32, hi32, chain) {
		return true
	}
	if kinds&accessBitAccount != 0 {
		if (entry.present&spanTouched != 0 && entry.touched.overlaps(lo32, hi32, chain)) ||
			(entry.present&spanCommutativeBalance != 0 && entry.commutativeBalance.overlaps(lo32, hi32, chain)) {
			return true
		}
	}
	if kinds&accessBitBalance != 0 {
		if (entry.present&spanBalance != 0 && entry.balance.overlaps(lo32, hi32, chain)) ||
			(entry.present&spanCommutativeBalance != 0 && entry.commutativeBalance.overlaps(lo32, hi32, chain)) {
			return true
		}
	}
	if kinds&accessBitNonce != 0 && entry.present&spanNonce != 0 && entry.nonce.overlaps(lo32, hi32, chain) {
		return true
	}
	if kinds&accessBitCode != 0 && entry.present&spanCode != 0 && entry.code.overlaps(lo32, hi32, chain) {
		return true
	}
	return false
}

func (i *stateAccessIndex) conflictsWithinStorage(addr common.Address, slot common.Hash, lo int, hi int, chain senderChain) bool {
	if lo >= hi {
		return false
	}
	shard := i.shard(addr)
	lo32, hi32 := clampSpanBound(lo), clampSpanBound(hi)
	if len(shard.storage) > 0 {
		if span, ok := shard.storage[storageChangeKey{address: addr, key: slot}]; ok && span.overlaps(lo32, hi32, chain) {
			return true
		}
	}
	if shard.hasAccountWrites {
		if entry, ok := shard.addrs[addr]; ok && entry.present&spanAccount != 0 && entry.account.overlaps(lo32, hi32, chain) {
			return true
		}
	}
	return false
}

// addAll records the set as written by transactions at every index.
func (i *stateAccessIndex) addAll(set occAccessSet) {
	i.addSpan(txIndexSpan{first: 0, last: math.MaxInt32}, set, occAllShards, 0)
}

// addAllAt records the set as written by the transaction at txIndex, outside any chain.
func (i *stateAccessIndex) addAllAt(txIndex int, set occAccessSet) {
	idx := clampSpanBound(txIndex)
	i.addSpan(txIndexSpan{first: idx, last: idx}, set, occAllShards, 0)
}

func (i *stateAccessIndex) addSpan(span txIndexSpan, set occAccessSet, owns occShardSet, shardHint int) {
	for idx := range set.addrs {
		entry := set.addrs[idx]
		shardID := occShardOf(entry.address)
		if !owns.has(shardID) {
			continue
		}
		shard := &i.shards[shardID]
		if shard.addrs == nil {
			shard.addrs = make(map[common.Address]addrWriteSpans, max(shardHint, 8))
		}
		spans := shard.addrs[entry.address]
		// Exist/Empty account reads depend on account metadata, not storage slots.
		widenSpan(&spans.present, spanTouched, &spans.touched, span)
		if entry.kinds&accessBitAccount != 0 {
			widenSpan(&spans.present, spanAccount, &spans.account, span)
			shard.hasAccountWrites = true
		}
		if entry.kinds&accessBitBalance != 0 {
			widenSpan(&spans.present, spanBalance, &spans.balance, span)
		}
		if entry.kinds&accessBitNonce != 0 {
			widenSpan(&spans.present, spanNonce, &spans.nonce, span)
		}
		if entry.kinds&accessBitCode != 0 {
			widenSpan(&spans.present, spanCode, &spans.code, span)
		}
		shard.addrs[entry.address] = spans
	}
	for idx := range set.storage {
		slot := set.storage[idx]
		shardID := occShardOf(slot.address)
		if !owns.has(shardID) {
			continue
		}
		shard := &i.shards[shardID]
		if shard.storage == nil {
			shard.storage = make(map[storageChangeKey]txIndexSpan, 8)
		}
		if existing, ok := shard.storage[slot]; ok {
			shard.storage[slot] = existing.widen(span)
		} else {
			shard.storage[slot] = span
		}
	}
}

// addCommutativeBalanceDeltasAt records the non-zero deltas as balance credits by the transaction
// at txIndex.
func (i *stateAccessIndex) addCommutativeBalanceDeltasAt(txIndex int, deltas []commutativeBalanceDelta) {
	i.addCommutativeBalanceDeltas(txIndex, deltas, occAllShards, 0)
}

func (i *stateAccessIndex) addCommutativeBalanceDeltaSpan(addr common.Address, span txIndexSpan, shardHint int) {
	shard := &i.shards[occShardOf(addr)]
	if shard.addrs == nil {
		shard.addrs = make(map[common.Address]addrWriteSpans, max(shardHint, 8))
	}
	spans := shard.addrs[addr]
	widenSpan(&spans.present, spanCommutativeBalance, &spans.commutativeBalance, span)
	shard.addrs[addr] = spans
}

func (i *stateAccessIndex) addCommutativeBalanceDeltas(txIndex int, deltas []commutativeBalanceDelta, owns occShardSet, shardHint int) {
	if len(deltas) == 0 {
		return
	}
	idx := clampSpanBound(txIndex)
	span := txIndexSpan{first: idx, last: idx}
	for j := range deltas {
		d := deltas[j]
		if d.delta == nil || d.delta.Sign() == 0 {
			continue
		}
		shardID := occShardOf(d.address)
		if !owns.has(shardID) {
			continue
		}
		i.addCommutativeBalanceDeltaSpan(d.address, span, shardHint)
	}
}

type storageChangeKey struct {
	address common.Address
	key     common.Hash
}
