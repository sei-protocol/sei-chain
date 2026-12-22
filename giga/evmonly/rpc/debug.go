package rpc

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/ethereum/go-ethereum/eth/tracers"
	tracerlogger "github.com/ethereum/go-ethereum/eth/tracers/logger"
	_ "github.com/ethereum/go-ethereum/eth/tracers/native" // registers the native tracers
	"github.com/ethereum/go-ethereum/export"
	ethrpc "github.com/ethereum/go-ethereum/rpc"

	gigaconfig "github.com/sei-protocol/sei-chain/giga/config"
	"github.com/sei-protocol/sei-chain/giga/evmonly/rpc/rpcerr"
	"github.com/sei-protocol/sei-chain/sei-tendermint/libs/utils"
)

const (
	muxTracerName = "muxTracer"
	// maxMuxTracerNestingDepth bounds how deeply muxTracer configs may nest, as in the v2 EVM RPC.
	maxMuxTracerNestingDepth = 16
)

// allowedTracers are go-ethereum's native tracers. JavaScript tracers are never run.
var allowedTracers = map[string]struct{}{
	"callTracer":     {},
	"flatCallTracer": {},
	"prestateTracer": {},
	"4byteTracer":    {},
	muxTracerName:    {},
	"noopTracer":     {},
}

var (
	errTraceBusy           = errors.New("trace request rejected due to concurrency limit: " + rpcerr.MsgServerBusy)
	errTraceTxNotFound     = errors.New("transaction not found")
	errTraceTxNotExecuted  = errors.New("transaction was rejected by its block and never executed")
	errTracerNameEmpty     = errors.New("debug tracer name must not be empty")
	errTracerNotAllowed    = errors.New("debug tracer is not allowed; only go-ethereum's native tracers may be used")
	errMuxTracerTooDeep    = fmt.Errorf("muxTracer nesting depth exceeds maximum of %d", maxMuxTracerNestingDepth)
	errNestedTracerPadding = errors.New("nested debug tracer name must not have leading or trailing whitespace")
)

// debugAPI serves the debug_trace* methods through go-ethereum's tracer API, bounding how many run
// at once, how long each may take, and what each may retain.
type debugAPI struct {
	tracers *tracers.API
	// txs resolves transactions with the request ctx before tracing.
	txs *traceBackend
	// calls traces calls, which read a block's header and state but not its transactions.
	calls *tracers.API
	// slots holds one entry per running trace; nil when the number is unbounded.
	slots               chan struct{}
	timeout             time.Duration
	maxStructLogBytes   int
	maxTraceOutputBytes int
	overrides           overrideLimits
}

func newDebugAPI(backend Backend, limits gigaconfig.RPCConfig) *debugAPI {
	traces := newTraceBackend(backend)
	api := &debugAPI{
		tracers:             tracers.NewAPI(traces),
		txs:                 traces,
		calls:               tracers.NewAPI(traces.forCalls()),
		timeout:             limits.TraceTimeout,
		maxStructLogBytes:   limits.MaxTraceStructLogBytes,
		maxTraceOutputBytes: limits.MaxTraceOutputBytes,
		overrides:           newOverrideLimits(limits),
	}
	api.tracers.SetTraceOutputBytes(int64(limits.MaxTraceOutputBytes))
	api.calls.SetTraceOutputBytes(int64(limits.MaxTraceOutputBytes))
	if limits.MaxConcurrentTraceCalls > 0 {
		api.slots = make(chan struct{}, limits.MaxConcurrentTraceCalls)
	}
	return api
}

// TraceTransaction replays the finalized transaction hash with a tracer and returns its trace. A
// transaction its block rejected never executed, and is refused.
func (api *debugAPI) TraceTransaction(ctx context.Context, hash common.Hash, config *tracers.TraceConfig) (any, error) {
	found, err := transactionReceipt(ctx, api.txs.backend, hash)
	if err != nil {
		return nil, err
	}
	receipt, ok := found.Get()
	if !ok {
		return nil, rpcerr.ResourceNotFound(errTraceTxNotFound)
	}
	if !executed(&receipt.Receipt) {
		return nil, rpcerr.InvalidParams(errTraceTxNotExecuted)
	}
	// The tracer's lookup has no ctx and reports any failure as not found.
	if _, _, _, _, _, err := api.txs.GetTransaction(ctx, hash); err != nil {
		return nil, err
	}
	return api.trace(ctx, config, func(ctx context.Context, config *tracers.TraceConfig) (any, error) {
		return api.tracers.TraceTransaction(ctx, hash, config)
	})
}

// TraceCall traces args as a call against the committed state after the block blockNrOrHash names,
// a head tag naming the request's pinned head, with config's state and block overrides applied.
func (api *debugAPI) TraceCall(ctx context.Context, args export.TransactionArgs, blockNrOrHash ethrpc.BlockNumberOrHash, config *tracers.TraceCallConfig) (any, error) {
	if config == nil {
		config = &tracers.TraceCallConfig{}
	}
	if err := api.overrides.check(config.StateOverrides); err != nil {
		return nil, err
	}
	if number, ok := blockNrOrHash.Number(); ok {
		resolved, err := api.traceBlockNumber(ctx, number)
		if err != nil {
			return nil, err
		}
		blockNrOrHash = ethrpc.BlockNumberOrHashWithNumber(resolved)
	}
	return api.trace(ctx, &config.TraceConfig, func(ctx context.Context, _ *tracers.TraceConfig) (any, error) {
		return api.calls.TraceCall(ctx, args, &blockNrOrHash, config)
	})
}

// TraceBlockByNumber traces every transaction of the block at number that executed.
func (api *debugAPI) TraceBlockByNumber(ctx context.Context, number ethrpc.BlockNumber, config *tracers.TraceConfig) (any, error) {
	number, err := api.traceBlockNumber(ctx, number)
	if err != nil {
		return nil, err
	}
	return api.trace(ctx, config, func(ctx context.Context, config *tracers.TraceConfig) (any, error) {
		return api.tracers.TraceBlockByNumber(ctx, number, config)
	})
}

// TraceBlockByHash traces every transaction of the block with hash that executed.
func (api *debugAPI) TraceBlockByHash(ctx context.Context, hash common.Hash, config *tracers.TraceConfig) (any, error) {
	return api.trace(ctx, config, func(ctx context.Context, config *tracers.TraceConfig) (any, error) {
		return api.tracers.TraceBlockByHash(ctx, hash, config)
	})
}

// traceBlockNumber returns number as the trace backend reads it, with earliest and 0x0 resolved to
// the earliest block whose receipts are held. It rejects a height below the chain's first block or
// above the latest committed block.
func (api *debugAPI) traceBlockNumber(ctx context.Context, number ethrpc.BlockNumber) (ethrpc.BlockNumber, error) {
	kind, err := classifyBlockNumber(number)
	if err != nil {
		return 0, err
	}
	switch kind {
	case headBlock:
		return number, nil
	case earliestBlock:
		return ethrpc.BlockNumber(earliestHeight(ctx, api.txs.backend)), nil
	}
	if number.Int64() < firstBlockHeight(api.txs.backend) {
		return 0, rpcerr.ResourceNotFound(fmt.Errorf("%w: %d", errBlockNotFound, number))
	}
	head, err := committedHead(ctx, api.txs.backend)
	if err != nil {
		return 0, err
	}
	if number.Int64() > head {
		return 0, rpcerr.InvalidParams(fmt.Errorf("%w: block %d, latest %d", errBlockAboveHead, number, head))
	}
	return number, nil
}

// GetRawHeader implements debug_getRawHeader, matching v2: Sei serves no raw header.
func (*debugAPI) GetRawHeader(context.Context, ethrpc.BlockNumberOrHash) (hexutil.Bytes, error) {
	return nil, rpcerr.MethodNotSupported(errors.New("debug_getRawHeader is not supported on Sei EVM RPC"))
}

// GetRawBlock implements debug_getRawBlock, matching v2: Sei serves no raw block.
func (*debugAPI) GetRawBlock(context.Context, ethrpc.BlockNumberOrHash) (hexutil.Bytes, error) {
	return nil, rpcerr.MethodNotSupported(errors.New("debug_getRawBlock is not supported on Sei EVM RPC"))
}

// GetRawReceipts implements debug_getRawReceipts, matching v2: Sei serves no raw receipts.
func (*debugAPI) GetRawReceipts(context.Context, ethrpc.BlockNumberOrHash) ([]hexutil.Bytes, error) {
	return nil, rpcerr.MethodNotSupported(errors.New("debug_getRawReceipts is not supported on Sei EVM RPC"))
}

// GetRawTransaction implements debug_getRawTransaction, matching v2: Sei serves no raw transaction.
func (*debugAPI) GetRawTransaction(context.Context, common.Hash) (hexutil.Bytes, error) {
	return nil, rpcerr.MethodNotSupported(errors.New("debug_getRawTransaction is not supported on Sei EVM RPC"))
}

// trace runs one trace under config, once the config is accepted and a trace slot is free, bounded
// by the trace timeout. A nil config is the default struct logger's. A trace whose state failed a
// read is refused.
func (api *debugAPI) trace(ctx context.Context, config *tracers.TraceConfig, run func(context.Context, *tracers.TraceConfig) (any, error)) (result any, err error) {
	if config == nil {
		config = &tracers.TraceConfig{}
	}
	if err := api.prepareTraceConfig(config); err != nil {
		return nil, err
	}
	ctx, done, err := api.beginTrace(ctx)
	if err != nil {
		return nil, err
	}
	defer done()
	ctx, states := withTracedStates(ctx)
	defer func() {
		// Geth reads the sender before installing its panic handler. Later read
		// failures can come back as the trace of a failed transaction.
		failed := states.failure()
		if p := recover(); p != nil {
			if cause, ok := p.(error); !ok || !errors.Is(failed, cause) {
				panic(p)
			}
		}
		if expired := ctx.Err(); expired != nil {
			result, err = nil, expired
			return
		}
		if failed != nil {
			result, err = nil, failed
		}
		if errors.Is(err, tracerlogger.ErrTraceLimitExceeded) {
			result, err = nil, rpcerr.LimitExceeded(fmt.Errorf("%w of %d bytes", err, api.maxStructLogBytes))
		}
		if errors.Is(err, tracers.ErrOutputBudgetExceeded) {
			result, err = nil, rpcerr.LimitExceeded(fmt.Errorf("%w of %d bytes", err, api.maxTraceOutputBytes))
		}
		err = translateStateError(err)
	}()
	return run(ctx, config)
}

// translateStateError returns err as the RPC reports it: unavailable state with the code of a pruned
// block, and any other error, including one that already carries a code, unchanged.
func translateStateError(err error) error {
	if _, coded := err.(ethrpc.Error); coded {
		return err
	}
	return TranslateBlockError(err, utils.None[int64]())
}

// beginTrace takes a trace slot and bounds the trace by the trace timeout, returning the function
// that releases both. It refuses at once when every slot is taken.
func (api *debugAPI) beginTrace(ctx context.Context) (context.Context, func(), error) {
	release := func() {}
	if api.slots != nil {
		select {
		case api.slots <- struct{}{}:
			release = func() { <-api.slots }
		default:
			return nil, nil, rpcerr.LimitExceeded(errTraceBusy)
		}
	}
	if api.timeout <= 0 {
		return ctx, release, nil
	}
	ctx, cancel := context.WithTimeout(ctx, api.timeout)
	return ctx, func() {
		cancel()
		release()
	}, nil
}

// prepareTraceConfig refuses a tracer this node does not run, and limits the default struct logger's
// output: to the request's limit when it is at or below the configured cap, truncating the output there,
// and otherwise to the cap, failing a trace whose output passes it.
func (api *debugAPI) prepareTraceConfig(config *tracers.TraceConfig) error {
	if err := validateTracer(config); err != nil {
		return rpcerr.InvalidParams(err)
	}
	if config.Tracer != nil || api.maxStructLogBytes <= 0 {
		return nil
	}
	if config.Config == nil {
		config.Config = &tracerlogger.Config{}
	}
	if config.Limit <= 0 || config.Limit > api.maxStructLogBytes {
		config.Limit = api.maxStructLogBytes
		config.FailOnLimit = true
	}
	return nil
}

// validateTracer refuses a tracer outside allowedTracers, including any nested in a muxTracer. It
// trims the tracer's name in place, so go-ethereum resolves the tracer that was checked rather than
// reading a padded name as JavaScript.
func validateTracer(config *tracers.TraceConfig) error {
	if config.Tracer == nil {
		return nil
	}
	name := strings.TrimSpace(*config.Tracer)
	if name == "" {
		return errTracerNameEmpty
	}
	*config.Tracer = name
	if _, ok := allowedTracers[name]; !ok {
		return fmt.Errorf("%w: %q", errTracerNotAllowed, name)
	}
	if name == muxTracerName {
		if err := validateMuxTracerConfig(config.TracerConfig, 1); err != nil {
			return fmt.Errorf("invalid muxTracer config: %w", err)
		}
	}
	return nil
}

// validateMuxTracerConfig refuses a muxTracer config naming a tracer outside allowedTracers, at any
// nesting depth up to maxMuxTracerNestingDepth.
func validateMuxTracerConfig(raw json.RawMessage, depth int) error {
	if len(raw) == 0 {
		return nil
	}
	if depth > maxMuxTracerNestingDepth {
		return errMuxTracerTooDeep
	}
	var nested map[string]json.RawMessage
	if err := json.Unmarshal(raw, &nested); err != nil {
		return err
	}
	for name, cfg := range nested {
		// A nested name is forwarded to go-ethereum as written, so a padded one is refused rather
		// than trimmed.
		if strings.TrimSpace(name) == "" {
			return errTracerNameEmpty
		}
		if name != strings.TrimSpace(name) {
			return fmt.Errorf("%w: %q", errNestedTracerPadding, name)
		}
		if _, ok := allowedTracers[name]; !ok {
			return fmt.Errorf("%w: %q", errTracerNotAllowed, name)
		}
		if name == muxTracerName {
			if err := validateMuxTracerConfig(cfg, depth+1); err != nil {
				return err
			}
		}
	}
	return nil
}
