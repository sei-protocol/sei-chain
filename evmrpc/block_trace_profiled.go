package evmrpc

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math/big"
	"runtime"
	"strings"
	"sync"
	"time"

	gethcommon "github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core"
	gethstate "github.com/ethereum/go-ethereum/core/state"
	gethtracing "github.com/ethereum/go-ethereum/core/tracing"
	gethtypes "github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/core/vm"
	"github.com/ethereum/go-ethereum/eth/tracers"
	traceLogger "github.com/ethereum/go-ethereum/eth/tracers/logger"
	"github.com/ethereum/go-ethereum/eth/tracers/tracersutils"
	"github.com/ethereum/go-ethereum/rpc"
)

const profiledDefaultTraceTimeout = 5 * time.Second
const maxProfiledTraceWorkers = 16

func (api *DebugAPI) shouldUseProfiledBlockTrace(config *tracers.TraceConfig) bool {
	return api.profiledBlockTrace && (config == nil || config.Tracer == nil || *config.Tracer == "")
}

func (api *DebugAPI) profiledTraceBlockByNumber(ctx context.Context, number rpc.BlockNumber, config *tracers.TraceConfig) (interface{}, error) {
	block, metadata, err := api.backend.BlockWithTraceMetadataByNumber(ctx, number)
	if err != nil {
		return nil, err
	}
	if block == nil {
		return nil, fmt.Errorf("block #%d not found", number)
	}
	return api.profiledTraceBlock(ctx, block, metadata, config)
}

func (api *DebugAPI) profiledTraceBlockByHash(ctx context.Context, hash gethcommon.Hash, config *tracers.TraceConfig) (interface{}, error) {
	block, metadata, err := api.backend.BlockWithTraceMetadataByHash(ctx, hash)
	if err != nil {
		return nil, err
	}
	if block == nil {
		return nil, fmt.Errorf("block %s not found", hash.Hex())
	}
	return api.profiledTraceBlock(ctx, block, metadata, config)
}

func (api *DebugAPI) profiledTraceBlock(
	ctx context.Context,
	block *gethtypes.Block,
	metadata []tracersutils.TraceBlockMetadata,
	config *tracers.TraceConfig,
) ([]*tracers.TxTraceResult, error) {
	if block.NumberU64() == 0 {
		return nil, errors.New("genesis is not traceable")
	}
	if !block.Number().IsInt64() {
		return nil, fmt.Errorf("block number exceeds int64: %s", block.Number())
	}

	parent, err := api.backend.BlockByNumber(ctx, rpc.BlockNumber(block.Number().Int64()-1))
	if err != nil {
		return nil, err
	}
	if parent == nil || parent.Hash() != block.ParentHash() {
		parent, err = api.backend.BlockByHash(ctx, block.ParentHash())
		if err != nil {
			return nil, err
		}
		if parent == nil {
			return nil, fmt.Errorf("parent block %s not found", block.ParentHash().Hex())
		}
	}

	statedb, release, err := api.backend.StateAtBlock(ctx, parent, nil, true, false)
	if err != nil {
		return nil, err
	}
	defer release()

	blockCtx, err := api.backend.GetBlockContext(ctx, block, statedb, api.backend)
	if err != nil {
		return nil, fmt.Errorf("cannot get block context: %w", err)
	}
	txs := block.Transactions()
	blockHash := block.Hash()
	signer := gethtypes.MakeSigner(api.backend.ChainConfig(), block.Number(), block.Time())
	results := make([]*tracers.TxTraceResult, len(txs))

	tracedCount := len(txs)
	if len(metadata) > 0 {
		tracedCount = 0
		for _, md := range metadata {
			if md.ShouldIncludeInTraceResult {
				tracedCount++
			}
		}
	}
	threads := min(runtime.NumCPU(), tracedCount)
	threads = min(threads, maxProfiledTraceWorkers)
	// Both paths return nil, ctx.Err() on block-level timeout/cancellation.
	// Partial results are only returned for per-tx trace failures or state-replay errors.
	if threads <= 1 {
		return api.profiledTraceBlockSequential(ctx, block, metadata, config, statedb, blockCtx, signer, blockHash, results)
	}
	return api.profiledTraceBlockParallel(ctx, block, metadata, config, statedb, signer, blockHash, results, threads)
}

func (api *DebugAPI) profiledTraceBlockSequential(
	ctx context.Context,
	block *gethtypes.Block,
	metadata []tracersutils.TraceBlockMetadata,
	config *tracers.TraceConfig,
	statedb vm.SeiStateDB,
	blockCtx vm.BlockContext,
	signer gethtypes.Signer,
	blockHash gethcommon.Hash,
	results []*tracers.TxTraceResult,
) ([]*tracers.TxTraceResult, error) {
	txs := block.Transactions()
	traceOne := func(i int, tx *gethtypes.Transaction) error {
		msg, _ := core.TransactionToMessage(tx, signer, block.BaseFee())
		txctx := &tracers.Context{
			BlockHash:   blockHash,
			BlockNumber: block.Number(),
			TxIndex:     i,
			TxHash:      tx.Hash(),
		}
		res, err := api.profiledTraceTx(ctx, tx, msg, txctx, blockCtx, statedb, config, nil, false, nil)
		if err != nil {
			results[i] = &tracers.TxTraceResult{TxHash: tx.Hash(), Error: err.Error()}
		} else {
			results[i] = &tracers.TxTraceResult{TxHash: tx.Hash(), Result: res}
		}
		return err
	}

	if len(metadata) == 0 {
		for i, tx := range txs {
			if err := ctx.Err(); err != nil {
				return nil, err
			}
			if err := traceOne(i, tx); leavesUnknownState(err) {
				fillUntraced(results, txs, metadata, err)
				break
			}
		}
		return results, nil
	}
	for _, md := range metadata {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if md.ShouldIncludeInTraceResult {
			i := md.IdxInEthBlock
			if err := traceOne(i, txs[i]); leavesUnknownState(err) {
				fillUntraced(results, txs, metadata, err)
				break
			}
			continue
		}
		md.TraceRunnable(statedb)
	}
	return results, nil
}

// leavesUnknownState reports whether the trace of a block transaction that returned err left
// a state the chain never had, as the transaction did not end in it as it did on chain.
func leavesUnknownState(err error) bool {
	return err != nil && !errors.As(err, new(profiledEndedTxError))
}

// fillUntraced reports err, which stopped the replay at an earlier transaction, for every
// transaction that has no result.
func fillUntraced(results []*tracers.TxTraceResult, txs gethtypes.Transactions, metadata []tracersutils.TraceBlockMetadata, err error) {
	fill := func(i int) {
		if results[i] == nil {
			results[i] = &tracers.TxTraceResult{
				TxHash: txs[i].Hash(),
				Error:  fmt.Sprintf("state advancement failed at prior tx: %v", err),
			}
		}
	}
	if len(metadata) == 0 {
		for i := range results {
			fill(i)
		}
		return
	}
	for _, md := range metadata {
		if md.ShouldIncludeInTraceResult {
			fill(md.IdxInEthBlock)
		}
	}
}

type profiledTxTraceTask struct {
	index   int
	statedb vm.SeiStateDB
}

func (api *DebugAPI) profiledTraceBlockParallel(
	ctx context.Context,
	block *gethtypes.Block,
	metadata []tracersutils.TraceBlockMetadata,
	config *tracers.TraceConfig,
	statedb vm.SeiStateDB,
	signer gethtypes.Signer,
	blockHash gethcommon.Hash,
	results []*tracers.TxTraceResult,
	threads int,
) ([]*tracers.TxTraceResult, error) {
	txs := block.Transactions()
	jobs := make(chan *profiledTxTraceTask, threads)
	var pend sync.WaitGroup

	for th := 0; th < threads; th++ {
		pend.Add(1)
		go func() {
			defer pend.Done()
			for task := range jobs {
				tx := txs[task.index]
				msg, _ := core.TransactionToMessage(tx, signer, block.BaseFee())
				txctx := &tracers.Context{
					BlockHash:   blockHash,
					BlockNumber: block.Number(),
					TxIndex:     task.index,
					TxHash:      tx.Hash(),
				}
				blockCtx, err := api.backend.GetBlockContext(ctx, block, task.statedb, api.backend)
				if err != nil {
					results[task.index] = &tracers.TxTraceResult{TxHash: tx.Hash(), Error: err.Error()}
					continue
				}
				res, err := api.profiledTraceTx(ctx, tx, msg, txctx, blockCtx, task.statedb, config, nil, true, nil)
				if err != nil {
					results[task.index] = &tracers.TxTraceResult{TxHash: tx.Hash(), Error: err.Error()}
				} else {
					results[task.index] = &tracers.TxTraceResult{TxHash: tx.Hash(), Result: res}
				}
			}
		}()
	}

	mainBlockCtx, err := api.backend.GetBlockContext(ctx, block, statedb, api.backend)
	if err != nil {
		close(jobs)
		pend.Wait()
		return nil, err
	}
	evm := vm.NewEVMWithCustomPrecompiles(mainBlockCtx, statedb, api.backend.ChainConfigAtHeight(block.Number().Int64()), vm.Config{}, api.backend.GetCustomPrecompiles(block.Number().Int64()))
	var failed error

	advanceState := func(i int, tx *gethtypes.Transaction) error {
		msg, _ := core.TransactionToMessage(tx, signer, block.BaseFee())
		statedb.SetTxContext(tx.Hash(), i, uint32(i+1)) //nolint:gosec
		preTx, err := api.backend.PrepareTxNoFlush(statedb, tx)
		if err == nil {
			_, err = core.ApplyMessage(evm, msg, core.NewGasPool(msg.GasLimit))
		}
		if err != nil {
			txctx := &tracers.Context{BlockHash: blockHash, BlockNumber: block.Number(), TxIndex: i, TxHash: tx.Hash()}
			ends, charged, chargedErr := api.failedTxCharged(ctx, statedb, msg, txctx, err)
			if chargedErr != nil {
				return chargedErr
			}
			if !ends {
				return err
			}
			if !charged {
				discardTx(statedb, preTx)
			}
			tracers.EndFailedTx(nil, statedb, tx, msg, txctx, err, charged)
		}
		statedb.Finalise(evm.GetRules())
		return nil
	}

	feedTraceTask := func(i int) error {
		task := &profiledTxTraceTask{statedb: statedb.Copy(), index: i}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case jobs <- task:
			return nil
		}
	}

	if len(metadata) == 0 {
		for i, tx := range txs {
			if err := ctx.Err(); err != nil {
				failed = err
				break
			}
			if err := feedTraceTask(i); err != nil {
				failed = err
				break
			}
			if err := advanceState(i, tx); err != nil {
				failed = err
				break
			}
		}
	} else {
		for _, md := range metadata {
			if err := ctx.Err(); err != nil {
				failed = err
				break
			}
			if md.ShouldIncludeInTraceResult {
				i := md.IdxInEthBlock
				if err := feedTraceTask(i); err != nil {
					failed = err
					break
				}
				if err := advanceState(i, txs[i]); err != nil {
					failed = err
					break
				}
				continue
			}
			md.TraceRunnable(statedb)
		}
	}

	close(jobs)
	pend.Wait()

	if failed != nil {
		if errors.Is(failed, context.DeadlineExceeded) || errors.Is(failed, context.Canceled) {
			return nil, failed
		}
		// Fill error entries for txs that were never dispatched to workers,
		// matching the sequential path's per-tx error semantics.
		fillUntraced(results, txs, metadata, failed)
	}
	return results, nil
}

// profiledTraceTx assumes config has already passed through clampDefaultStructLogLimit
// at the public API boundary; new callers must clamp before invoking it.
func (api *DebugAPI) profiledTraceTx(
	ctx context.Context,
	tx *gethtypes.Transaction,
	message *core.Message,
	txctx *tracers.Context,
	vmctx vm.BlockContext,
	statedb vm.SeiStateDB,
	config *tracers.TraceConfig,
	precompiles vm.PrecompiledContracts,
	noFlush bool,
	phaseDurations *traceExecutionPhaseDurations,
) (value interface{}, returnErr error) {
	var (
		tracer    *tracers.Tracer
		tracerMtx *sync.Mutex
		err       error
		timeout   = profiledDefaultTraceTimeout
	)

	startingNonce := statedb.GetNonce(message.From)
	var ended bool
	defer func() {
		if r := recover(); r != nil {
			value, returnErr = profiledErrorTrace(fmt.Errorf("%s", r), tx, message, txctx, vmctx, config)
		}
		nonce := statedb.GetNonce(message.From)
		if nonce == startingNonce {
			statedb.SetNonce(message.From, nonce+1, gethtracing.NonceChangeUnspecified)
		}
		if ended && returnErr != nil {
			returnErr = profiledEndedTxError{returnErr}
		}
	}()

	if config == nil {
		config = &tracers.TraceConfig{}
	}
	if tracer, err = api.newProfiledTracer(config, txctx, vmctx.BlockNumber); err != nil {
		return nil, err
	}
	tracingStateDB := gethstate.NewHookedState(statedb, tracer.Hooks)
	tracerMtx = &sync.Mutex{}
	txContext := core.NewEVMTxContext(message)
	evm := vm.NewEVMWithCustomPrecompiles(vmctx, tracingStateDB, api.backend.ChainConfigAtHeight(vmctx.BlockNumber.Int64()), vm.Config{Tracer: tracers.WithoutFailedTxEnd(tracer.Hooks)}, api.backend.GetCustomPrecompiles(vmctx.BlockNumber.Int64()))
	if precompiles != nil {
		evm.SetPrecompiles(precompiles)
	}
	evm.SetTxContext(txContext)

	if config.Timeout != nil {
		if timeout, err = time.ParseDuration(*config.Timeout); err != nil {
			return nil, err
		}
	}
	deadlineCtx, cancel := context.WithTimeout(ctx, timeout)
	go func() {
		<-deadlineCtx.Done()
		if errors.Is(deadlineCtx.Err(), context.DeadlineExceeded) {
			tracerMtx.Lock()
			tracer.Stop(errors.New("execution timeout"))
			tracerMtx.Unlock()
			evm.Cancel()
		}
	}()
	defer cancel()

	statedb.SetTxContext(txctx.TxHash, txctx.TxIndex, uint32(txctx.TxIndex+1)) //nolint:gosec
	// The snapshot of the state before tx.
	var preTx int
	prepareStart := time.Now()
	if noFlush {
		preTx, err = api.backend.PrepareTxNoFlush(statedb, tx)
	} else {
		err = api.backend.PrepareTx(statedb, tx)
	}
	if phaseDurations != nil {
		phaseDurations.PrepareTxNanos = time.Since(prepareStart).Nanoseconds()
	}
	if err == nil {
		executionStart := time.Now()
		_, _, err = core.ApplyTransactionWithEVM(ctx, message, core.NewGasPool(message.GasLimit), statedb, vmctx.BlockNumber, txctx.BlockHash, vmctx.Time, tx, evm)
		if phaseDurations != nil {
			phaseDurations.ExecutionNanos = time.Since(executionStart).Nanoseconds()
		}
	}
	if err != nil {
		ends, charged, chargedErr := api.failedTxCharged(ctx, statedb, message, txctx, err)
		if chargedErr != nil {
			return nil, chargedErr
		}
		if !ends {
			return profiledErrorTrace(err, tx, message, txctx, vmctx, config)
		}
		if !charged {
			// The chain discarded the changes made before the failure, those of the ante
			// handler that PrepareTx replays among them, and the tracer saw the transaction
			// start on them: a new tracer reports it from the state before it.
			fresh, freshErr := api.newProfiledTracer(config, txctx, vmctx.BlockNumber)
			if freshErr != nil {
				return nil, freshErr
			}
			discardTx(statedb, preTx)
			tracingStateDB = gethstate.NewHookedState(statedb, fresh.Hooks)
			if fresh.OnTxStart != nil {
				fresh.OnTxStart(evm.GetVMContext(), tx, message.From)
			}
			tracerMtx.Lock()
			if errors.Is(deadlineCtx.Err(), context.DeadlineExceeded) {
				fresh.Stop(errors.New("execution timeout"))
			}
			tracer = fresh
			tracerMtx.Unlock()
		}
		gasUsed, _ := tracers.EndFailedTx(tracer.Hooks, tracingStateDB, tx, message, txctx, err, charged)
		ended = true
		if frame, frameErr := tracers.ErrorFrame(err, tx, message, txctx, config, gasUsed); frame != nil || frameErr != nil {
			return frame, frameErr
		}
	} else if evm.Cancelled() {
		// The trace timed out before the execution was over, which may have cut it short.
		return nil, errors.New("execution timeout")
	} else {
		// The transaction executed, so the state holds it whether or not the tracer
		// returns its result.
		ended = true
	}
	resultStart := time.Now()
	// Not under tracerMtx: the timeout takes it to stop a tracer that is still busy with
	// its result.
	res, err := tracer.GetResult()
	if phaseDurations != nil {
		phaseDurations.TraceResultNanos = time.Since(resultStart).Nanoseconds()
	}
	if err == nil && errors.Is(deadlineCtx.Err(), context.DeadlineExceeded) {
		err = errors.New("execution timeout")
	}
	return res, err
}

func profiledErrorTrace(err error, tx *gethtypes.Transaction, message *core.Message, txctx *tracers.Context, vmctx vm.BlockContext, config *tracers.TraceConfig) (value interface{}, returnErr error) {
	if frame, frameErr := tracers.ErrorFrame(err, tx, message, txctx, config, 0); frame != nil || frameErr != nil {
		return frame, frameErr
	}
	if strings.Contains(err.Error(), core.ErrInsufficientFunds.Error()) {
		return json.RawMessage(`{}`), nil
	}
	return nil, fmt.Errorf("tracing failed: %w", err)
}

// profiledEndedTxError is the error of a trace that failed after its transaction ended,
// whether it executed or ended as a failed transaction. The state holds the transaction
// in full.
type profiledEndedTxError struct {
	error
}

func (e profiledEndedTxError) Unwrap() error {
	return e.error
}

// newProfiledTracer creates the tracer that config describes for the transaction of
// txctx, in block number. The default tracer is the struct logger.
func (api *DebugAPI) newProfiledTracer(config *tracers.TraceConfig, txctx *tracers.Context, number *big.Int) (*tracers.Tracer, error) {
	if config.Tracer == nil {
		logger := traceLogger.NewStructLogger(config.Config)
		return &tracers.Tracer{
			Hooks:     logger.Hooks(),
			GetResult: logger.GetResult,
			Stop:      logger.Stop,
		}, nil
	}
	return tracers.DefaultDirectory.New(*config.Tracer, txctx, config.TracerConfig, api.backend.ChainConfigAtHeight(number.Int64()))
}

// failedTxCharged reports whether a block transaction that PrepareTx or its state
// transition failed with txErr before execution ends as a failed transaction, and if so
// whether the chain charged it. If it did not, the caller discards the changes made since
// the start of the transaction before ending it, as the chain discarded them.
func (api *DebugAPI) failedTxCharged(ctx context.Context, statedb vm.StateDB, message *core.Message, txctx *tracers.Context, txErr error) (ends, charged bool, err error) {
	if !tracers.EndsAsFailedTx(statedb, message, txctx) {
		return false, false, nil
	}
	charged, err = api.backend.FailedTxCharged(ctx, txctx.TxHash, txErr)
	return err == nil, charged, err
}

// discardTx reverts statedb to preTx, the snapshot of the state before a transaction,
// and starts a new layer for the changes that follow: the parallel block trace takes
// copies of statedb that keep reading the layers below.
func discardTx(statedb vm.StateDB, preTx int) {
	statedb.RevertToSnapshot(preTx)
	statedb.Snapshot()
}
