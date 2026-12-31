package evmrpc

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math/big"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/ethereum/go-ethereum/core"
	"github.com/ethereum/go-ethereum/core/tracing"
	ethtypes "github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/core/vm"
	"github.com/ethereum/go-ethereum/eth/tracers"
	traceLogger "github.com/ethereum/go-ethereum/eth/tracers/logger"
	"github.com/ethereum/go-ethereum/params"
	"github.com/ethereum/go-ethereum/rpc"
	"golang.org/x/sync/errgroup"

	"github.com/sei-protocol/sei-chain/app/ante"
	"github.com/sei-protocol/sei-chain/evmrpc/rpcutils"
	sdk "github.com/sei-protocol/sei-chain/sei-cosmos/types"
	sdkerrors "github.com/sei-protocol/sei-chain/sei-cosmos/types/errors"
	abci "github.com/sei-protocol/sei-chain/sei-tendermint/abci/types"
	"github.com/sei-protocol/sei-chain/sei-tendermint/rpc/coretypes"
	tmtypes "github.com/sei-protocol/sei-chain/sei-tendermint/types"
	"github.com/sei-protocol/sei-chain/utils"
	"github.com/sei-protocol/sei-chain/x/evm/state"
	"github.com/sei-protocol/sei-chain/x/evm/types"
)

const (
	defaultTxTraceTimeout = 5 * time.Second
	maxBlockTraceWorkers  = 16
)

var errGenesisNotTraceable = errors.New("genesis is not traceable")

// TxExecutor executes the transactions of a block. The app that produced the block implements it.
type TxExecutor interface {
	// DeliverTxWithResult executes tx on ctx, writing its effects to ctx's store.
	DeliverTxWithResult(ctx sdk.Context, tx []byte, typedTx sdk.Tx) *abci.ExecTxResult
}

// replayTracer traces committed transactions by executing their block again with the TxExecutor that
// produced it, showing the execution of the requested transactions to a tracer.
type replayTracer struct {
	backend *Backend
	// workers is how many transactions of a block the struct logger traces at once.
	workers int
	// checkReplay is whether to compare each replayed block with the chain.
	checkReplay bool
}

// replayedTx is a transaction of a block being replayed.
type replayedTx struct {
	index   int // position in the block
	bytes   tmtypes.Tx
	decoded sdk.Tx
	// eth is the EVM transaction if the block's EVM view includes it, nil otherwise.
	eth *ethtypes.Transaction
}

// transactionTrace is the trace of one transaction and how it was obtained.
type transactionTrace struct {
	result interface{}
	ctx    sdk.Context
	phases TraceTransactionProfilePhases
}

func (r replayTracer) TraceTransaction(ctx context.Context, hash common.Hash, config *tracers.TraceConfig) (interface{}, error) {
	trace, err := r.traceTransaction(ctx, hash, config)
	return trace.result, err
}

func (r replayTracer) traceTransaction(ctx context.Context, hash common.Hash, config *tracers.TraceConfig) (trace transactionTrace, err error) {
	defer recoverTracePanic(&err, "tx: "+hash.Hex())
	phase := newPhaseTimer()
	found, ethTx, blockHash, blockNumber, index, err := r.backend.GetTransaction(ctx, hash)
	if err != nil {
		return trace, err
	}
	if !found {
		return trace, errors.New("transaction not found")
	}
	if blockNumber == 0 {
		return trace, errGenesisNotTraceable
	}
	if ethTx == nil {
		return trace, fmt.Errorf("cannot replay non-EVM transaction %d at block %d", index, blockNumber)
	}
	height := int64(blockNumber) //nolint:gosec
	spec, err := r.backend.newTraceSpec(config, height)
	if err != nil {
		return trace, err
	}
	phase.end(&trace.phases.LookupTransactionNanos)

	sdkCtx, tmBlock, release, err := r.backend.initializeBlock(ctx, height, r.backend.traceCtxProvider)
	if err != nil {
		return trace, err
	}
	defer release()
	trace.ctx = sdkCtx
	phase.end(&trace.phases.LoadBlockNanos)

	position := int(index) //nolint:gosec
	if err := r.backend.replayTxsBefore(ctx, sdkCtx, tmBlock, position); err != nil {
		return trace, err
	}
	phase.end(&trace.phases.ReplayHistoricalTxsNanos)

	tx := replayedTx{index: position, bytes: tmBlock.Block.Txs[position], eth: ethTx}
	if tx.decoded, err = r.backend.traceTxDecoder(height)(tx.bytes); err != nil {
		return trace, err
	}
	phase.end(&trace.phases.BuildBlockContextNanos)

	txctx := &tracers.Context{BlockHash: blockHash, BlockNumber: big.NewInt(height), TxIndex: position, TxHash: hash}
	trace.result, err = r.backend.traceTx(ctx, sdkCtx, tx, txctx, spec, &trace.phases.traceExecutionPhaseDurations)
	return trace, err
}

func (r replayTracer) TraceBlockByNumber(ctx context.Context, number rpc.BlockNumber, config *tracers.TraceConfig) ([]*tracers.TxTraceResult, error) {
	block, txs, err := r.backend.blockToReplay(ctx, number)
	if err != nil {
		return nil, err
	}
	return r.traceBlock(ctx, block, txs, config)
}

func (r replayTracer) TraceBlockByHash(ctx context.Context, hash common.Hash, config *tracers.TraceConfig) ([]*tracers.TxTraceResult, error) {
	block, txs, err := r.backend.blockToReplayByHash(ctx, hash)
	if err != nil {
		return nil, err
	}
	return r.traceBlock(ctx, block, txs, config)
}

// traceBlock returns the traces of block's EVM transactions.
func (r replayTracer) traceBlock(ctx context.Context, block *ethtypes.Block, txs []replayedTx, config *tracers.TraceConfig) (_ []*tracers.TxTraceResult, err error) {
	defer recoverTracePanic(&err, "block: "+block.Number().String())
	if block.NumberU64() == 0 {
		return nil, errGenesisNotTraceable
	}
	height := block.Number().Int64()
	spec, err := r.backend.newTraceSpec(config, height)
	if err != nil {
		return nil, err
	}
	sdkCtx, tmBlock, release, err := r.backend.initializeBlock(ctx, height, r.backend.traceCtxProvider)
	if err != nil {
		return nil, err
	}
	defer release()

	jobs := make([]blockTraceJob, 0, len(txs))
	results := make([]*tracers.TxTraceResult, 0, len(block.Transactions()))
	for _, tx := range txs {
		job := blockTraceJob{tx: tx}
		if tx.eth != nil {
			job.txctx = &tracers.Context{BlockHash: block.Hash(), BlockNumber: block.Number(), TxIndex: len(results), TxHash: tx.eth.Hash()}
			job.result = &tracers.TxTraceResult{TxHash: tx.eth.Hash()}
			results = append(results, job.result)
		}
		jobs = append(jobs, job)
	}
	parallel := r.workers > 1 && spec.config.Tracer == nil
	check := r.startCheck(sdkCtx, tmBlock, parallel)
	if parallel {
		err = r.backend.runTraceJobsParallel(ctx, sdkCtx, jobs, spec, r.workers)
	} else {
		err = r.backend.runTraceJobs(ctx, sdkCtx, jobs, spec, check)
	}
	if err != nil {
		return nil, err
	}
	check.finish(ctx, sdkCtx, jobs)
	return results, nil
}

// recoverTracePanic is deferred to report a panic while tracing subject in err.
func recoverTracePanic(err *error, subject string) {
	if p := recover(); p != nil {
		*err = fmt.Errorf("panic occurred: %v, could not trace %s", p, subject)
	}
}

// blockTraceJob is one step of replaying a block: a transaction to execute and, if it is to be
// traced, what identifies it to the tracer and where its trace goes.
type blockTraceJob struct {
	tx     replayedTx
	txctx  *tracers.Context
	result *tracers.TxTraceResult
}

// trace executes the job's transaction on sdkCtx and records its trace.
func (j blockTraceJob) trace(ctx context.Context, b *Backend, sdkCtx sdk.Context, spec traceSpec) {
	result, err := b.traceTx(ctx, sdkCtx, j.tx, j.txctx, spec, nil)
	if err != nil {
		j.result.Error = err.Error()
		return
	}
	j.result.Result = result
}

// runTraceJobs executes the jobs of a block in order on sdkCtx, telling check which one is next.
func (b *Backend) runTraceJobs(ctx context.Context, sdkCtx sdk.Context, jobs []blockTraceJob, spec traceSpec, check *replayCheck) error {
	for _, job := range jobs {
		if err := ctx.Err(); err != nil {
			return err
		}
		check.beginTx(job.tx.index)
		if job.result == nil {
			b.replayTx(sdkCtx, job.tx)
			continue
		}
		job.trace(ctx, b, sdkCtx, spec)
	}
	return ctx.Err()
}

// runTraceJobsParallel executes the block untraced, while workers trace each requested transaction
// on a copy of the state it starts from.
func (b *Backend) runTraceJobsParallel(ctx context.Context, sdkCtx sdk.Context, jobs []blockTraceJob, spec traceSpec, workers int) error {
	var pool errgroup.Group
	pool.SetLimit(workers)
	// The caller releases the state the workers read, also when executing the block panics.
	defer func() { _ = pool.Wait() }()
	for _, job := range jobs {
		if ctx.Err() != nil {
			break
		}
		if job.result != nil {
			var workerCtx sdk.Context
			workerCtx, sdkCtx = forkStore(sdkCtx)
			traced := job
			pool.Go(func() (err error) {
				defer recoverTracePanic(&err, "tx: "+traced.result.TxHash.Hex())
				// Execution caches the sender in the decoded transaction, so it cannot be shared.
				if traced.tx.decoded, err = spec.decode(traced.tx.bytes); err != nil {
					return err
				}
				traced.trace(ctx, b, workerCtx, spec)
				return nil
			})
		}
		b.replayTx(sdkCtx, job.tx)
	}
	return errors.Join(pool.Wait(), ctx.Err())
}

// forkStore returns two contexts that each continue from ctx's store without seeing the other's
// writes. ctx's own store must not be written to afterwards.
func forkStore(ctx sdk.Context) (sdk.Context, sdk.Context) {
	if layer, ok := ctx.MultiStore().(interface{ Freeze() }); ok {
		layer.Freeze()
	}
	a, _ := branchStore(ctx)
	b, _ := branchStore(ctx)
	return a, b
}

// traceTx executes tx on sdkCtx while showing it to a tracer, and returns the trace. What becomes of
// the trace has no bearing on the effects tx leaves in sdkCtx's store.
func (b *Backend) traceTx(ctx context.Context, sdkCtx sdk.Context, tx replayedTx, txctx *tracers.Context, spec traceSpec, durations *traceExecutionPhaseDurations) (interface{}, error) {
	started := time.Now()
	tracer, err := spec.newTracer(txctx)
	if err != nil {
		b.replayTx(sdkCtx, tx)
		return nil, err
	}
	before := b.stateBefore(sdkCtx, tx)
	observer := newTxObserver(tracer, tx.eth, before)
	defer observer.stopAfter(ctx, spec.timeout)()

	// tx gets a layer of its own, so that the state before it stays readable.
	txCtx, layer := branchStore(sdkCtx)
	defer layer.Write()
	res := b.replayTx(txCtx.WithEVMHooks(observer.hooks()), tx)
	executed := time.Now()

	outcome := replayedOutcome{res: res, receipt: b.replayReceipt(txCtx, tx), before: before, after: b.stateOf(txCtx, tx)}
	var result interface{}
	switch {
	case observer.entered && !outcome.discarded():
		result, err = observer.finish(outcome.after, outcome.receipt)
	case observer.failed() != nil:
		err = observer.failed()
	default:
		if observer.evmStarted.IsZero() {
			// The ante handler failed, which discards the associations it made as well.
			untouched, _ := branchStore(sdkCtx)
			outcome.before = b.stateOf(untouched, tx)
		}
		result, err = b.traceFailedTx(ctx, sdkCtx, tx, txctx, spec, outcome)
	}
	if durations != nil {
		evmStarted := observer.evmStarted
		if evmStarted.IsZero() {
			evmStarted = executed
		}
		durations.PrepareTxNanos = evmStarted.Sub(started).Nanoseconds()
		durations.ExecutionNanos = executed.Sub(evmStarted).Nanoseconds()
		durations.TraceResultNanos = time.Since(executed).Nanoseconds()
	}
	return result, err
}

// replayedOutcome is what replaying a transaction resulted in.
type replayedOutcome struct {
	res     *abci.ExecTxResult
	receipt *ethtypes.Receipt
	// before and after are the states the transaction started from and left behind.
	before, after *state.DBImpl
}

// discarded returns whether the chain kept nothing of the transaction's execution, even if the EVM ran it.
func (o replayedOutcome) discarded() bool {
	return o.res.Code != abci.CodeTypeOK && o.res.EvmTxInfo == nil
}

// failure returns why tx, sent by from in a block with baseFee, failed.
func (o replayedOutcome) failure(tx *ethtypes.Transaction, from common.Address, baseFee *big.Int) error {
	if o.res.EvmTxInfo != nil && o.res.EvmTxInfo.VmError != "" {
		return errors.New(o.res.EvmTxInfo.VmError)
	}
	insufficientFee := o.res.Codespace == sdkerrors.RootCodespace && o.res.Code == sdkerrors.ErrInsufficientFee.ABCICode()
	if insufficientFee && tx.GasFeeCap().Cmp(baseFee) < 0 {
		// The chain's own error does not say which fee was too low.
		return fmt.Errorf("%w: address %v, maxFeePerGas: %s, baseFee: %s", core.ErrFeeCapTooLow, from.Hex(), tx.GasFeeCap(), baseFee)
	}
	return errors.New(o.res.Log)
}

// traceFailedTx returns the trace of a transaction the chain kept without executing it: a top-level call
// that failed, using the gas the transaction was charged.
func (b *Backend) traceFailedTx(ctx context.Context, sdkCtx sdk.Context, tx replayedTx, txctx *tracers.Context, spec traceSpec, outcome replayedOutcome) (interface{}, error) {
	env, err := b.vmContext(sdkCtx, outcome.before, spec.chainConfig)
	if err != nil {
		return nil, err
	}
	from, _ := rpcutils.RecoverEVMSenderWithContext(sdkCtx, tx.eth)
	failure := outcome.failure(tx.eth, from, env.BaseFee)
	if trace, err := failedCallTrace(failure, outcome.receipt.GasUsed, tx.eth, from, txctx, spec.config); trace != nil || err != nil {
		return trace, err
	}
	// The tracer that watched the replay may have seen execution that the chain discarded.
	tracer, err := spec.newTracer(txctx)
	if err != nil {
		return nil, err
	}
	observer := newTxObserver(tracer, tx.eth, outcome.before)
	defer observer.stopAfter(ctx, spec.timeout)()
	observer.showFailedCall(env, from, failure, outcome.receipt.GasUsed)
	return observer.finish(outcome.after, outcome.receipt)
}

// vmContext returns what the EVM tells a tracer about running a transaction on ctx, whose state is statedb.
func (b *Backend) vmContext(ctx sdk.Context, statedb vm.StateDB, chainConfig *params.ChainConfig) (*tracing.VMContext, error) {
	blockCtx, err := b.keeper.GetVMBlockContext(ctx, b.keeper.GetGasPool())
	if err != nil {
		return nil, err
	}
	evm := vm.NewEVMWithCustomPrecompiles(*blockCtx, statedb, chainConfig, vm.Config{}, b.keeper.CustomPrecompiles())
	defer evm.Release()
	return evm.GetVMContext(), nil
}

// replayReceipt returns the outcome that executing tx on ctx recorded, as tracers read it. A transaction
// that recorded none failed without being charged for gas.
func (b *Backend) replayReceipt(ctx sdk.Context, tx replayedTx) *ethtypes.Receipt {
	receipt, err := b.keeper.GetTransientReceipt(ctx, tx.eth.Hash(), uint64(tx.index)) //nolint:gosec
	if err != nil {
		return &ethtypes.Receipt{Status: ethtypes.ReceiptStatusFailed}
	}
	return &ethtypes.Receipt{Status: uint64(receipt.Status), GasUsed: receipt.GasUsed}
}

// stateBefore returns the state tx starts from on ctx. The accounts tx associates before the EVM runs
// are already associated in it, so that they show the balances tx can spend.
func (b *Backend) stateBefore(ctx sdk.Context, tx replayedTx) *state.DBImpl {
	ctx, _ = branchStore(ctx)
	ctx = ctx.WithTxIndex(tx.index).WithGasMeter(sdk.NewInfiniteGasMeterWithMultiplier(ctx))
	msg := types.MustGetEVMTransactionMessage(tx.decoded)
	if txData, err := types.UnpackTxData(msg.Data); err == nil {
		// Execution rejects a transaction this fails for, before the tracer reads any state.
		_, _, _, err = ante.EvmDeliverHandleSignatures(ctx, b.keeper, txData, b.keeper.ChainID(ctx), msg)
		if err == nil {
			ante.AssociateAuthorizationAuthorities(ctx, b.keeper, tx.eth)
		}
	}
	return b.stateOf(ctx, tx)
}

// stateOf returns the state in ctx's store as tx's tracer reads it.
func (b *Backend) stateOf(ctx sdk.Context, tx replayedTx) *state.DBImpl {
	return state.NewDBImpl(ctx.WithTxIndex(tx.index), b.keeper, true)
}

// replayTx executes tx on ctx the way the block did, writing its effects to ctx's store.
func (b *Backend) replayTx(ctx sdk.Context, tx replayedTx) *abci.ExecTxResult {
	ctx = ctx.WithTxIndex(tx.index).WithIsEVM(false).WithEVMEntryViaWasmdPrecompile(false)
	return b.app.DeliverTxWithResult(ctx, tx.bytes, tx.decoded)
}

// replayTxsBefore executes the transactions of tmBlock that precede position end on sdkCtx.
func (b *Backend) replayTxsBefore(ctx context.Context, sdkCtx sdk.Context, tmBlock *coretypes.ResultBlock, end int) error {
	decode := b.traceTxDecoder(tmBlock.Block.Height)
	for i, bytes := range tmBlock.Block.Txs[:end] {
		if err := ctx.Err(); err != nil {
			return err
		}
		decoded, err := decode(bytes)
		if err != nil {
			return err
		}
		if utils.IsTxPrioritized(decoded) {
			continue
		}
		b.replayTx(sdkCtx, replayedTx{index: i, bytes: bytes, decoded: decoded})
	}
	return ctx.Err()
}

// branchStore returns ctx on a new cache layer above its store, together with that layer.
func branchStore(ctx sdk.Context) (sdk.Context, sdk.CacheMultiStore) {
	layer := ctx.MultiStore().CacheMultiStore()
	return ctx.WithMultiStore(layer).WithEventManager(sdk.NewEventManager()), layer
}

// traceTxDecoder returns the decoder for the transactions of the block at height.
func (b *Backend) traceTxDecoder(height int64) sdk.TxDecoder {
	return traceCompatTxDecoder(b.txConfigProvider(height), b.isV65ActiveAtHeight(height), b.isV67ActiveAtHeight(height))
}

// traceSpec is how to trace the transactions of one block.
type traceSpec struct {
	config      *tracers.TraceConfig
	timeout     time.Duration // per transaction
	chainConfig *params.ChainConfig
	decode      sdk.TxDecoder
}

func (b *Backend) newTraceSpec(config *tracers.TraceConfig, height int64) (traceSpec, error) {
	if config == nil {
		config = &tracers.TraceConfig{}
	}
	timeout := defaultTxTraceTimeout
	if config.Timeout != nil {
		var err error
		if timeout, err = time.ParseDuration(*config.Timeout); err != nil {
			return traceSpec{}, err
		}
	}
	return traceSpec{config: config, timeout: timeout, chainConfig: b.chainConfigForHeight(height), decode: b.traceTxDecoder(height)}, nil
}

// newTracer returns a tracer for the transaction txctx identifies: the one the config names, or the
// struct logger if it names none.
func (s traceSpec) newTracer(txctx *tracers.Context) (*tracers.Tracer, error) {
	if s.config.Tracer != nil {
		return tracers.DefaultDirectory.New(*s.config.Tracer, txctx, s.config.TracerConfig, s.chainConfig)
	}
	logger := traceLogger.NewStructLogger(s.config.Config)
	return &tracers.Tracer{Hooks: logger.Hooks(), GetResult: logger.GetResult, Stop: logger.Stop}, nil
}

// failedCallTrace returns the trace that the call tracers have for a transaction whose top-level call
// failed with err, using gasUsed, before it ran. It returns nil for the other tracers.
func failedCallTrace(err error, gasUsed uint64, tx *ethtypes.Transaction, from common.Address, txctx *tracers.Context, config *tracers.TraceConfig) (interface{}, error) {
	if config.Tracer == nil {
		return nil, nil
	}
	switch *config.Tracer {
	case callTracerName:
		trace := map[string]interface{}{
			"from":    from.Hex(),
			"gas":     hexutil.Uint64(tx.Gas()),
			"gasUsed": hexutil.Uint64(gasUsed),
			"input":   hexutil.Bytes(tx.Data()),
			"value":   (*hexutil.Big)(tx.Value()),
			"error":   err.Error(),
			"type":    "CREATE",
		}
		if tx.To() != nil {
			trace["type"], trace["to"] = "CALL", tx.To().Hex()
		}
		return marshalTrace(trace)
	case flatCallTracerName:
		action := map[string]interface{}{
			"callType": "call",
			"from":     from.Hex(),
			"gas":      hexutil.Uint64(tx.Gas()),
			"input":    hexutil.Bytes(tx.Data()),
			"value":    (*hexutil.Big)(tx.Value()),
		}
		if tx.To() != nil {
			action["to"] = tx.To().Hex()
		}
		return marshalTrace([]map[string]interface{}{{
			"action":              action,
			"blockHash":           txctx.BlockHash,
			"blockNumber":         txctx.BlockNumber,
			"result":              map[string]interface{}{"gasUsed": hexutil.Uint64(gasUsed), "output": "0x"},
			"subtraces":           0,
			"traceAddress":        []string{},
			"transactionHash":     tx.Hash(),
			"transactionPosition": txctx.TxIndex,
			"error":               err.Error(),
		}})
	}
	return nil, nil
}

func marshalTrace(trace interface{}) (interface{}, error) {
	bz, err := json.Marshal(trace)
	if err != nil {
		return nil, fmt.Errorf("tracing failed: %w", err)
	}
	return json.RawMessage(bz), nil
}

// phaseTimer splits a stretch of time into consecutive phases.
type phaseTimer struct{ last time.Time }

func newPhaseTimer() *phaseTimer { return &phaseTimer{last: time.Now()} }

// end stores the time since the previous phase ended in nanos.
func (t *phaseTimer) end(nanos *int64) {
	now := time.Now()
	*nanos = now.Sub(t.last).Nanoseconds()
	t.last = now
}
