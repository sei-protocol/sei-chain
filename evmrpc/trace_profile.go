package evmrpc

import (
	"context"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/eth/tracers"
	sdk "github.com/sei-protocol/sei-chain/sei-cosmos/types"
)

type traceExecutionPhaseDurations struct {
	// PrepareTxNanos covers the ante handler and building the block context.
	PrepareTxNanos   int64 `json:"prepareTxNanos"`
	ExecutionNanos   int64 `json:"executionNanos"`
	TraceResultNanos int64 `json:"traceResultNanos"`
}

type TraceTransactionProfilePhases struct {
	LookupTransactionNanos int64 `json:"lookupTransactionNanos"`
	// LoadBlockNanos covers loading the block and the state it starts from.
	LoadBlockNanos           int64 `json:"loadBlockNanos"`
	ReplayHistoricalTxsNanos int64 `json:"replayHistoricalTxsNanos"`
	// BuildBlockContextNanos covers decoding the transaction.
	BuildBlockContextNanos int64 `json:"buildBlockContextNanos"`
	traceExecutionPhaseDurations
}

type TraceTransactionProfile struct {
	TotalNanos              int64                         `json:"totalNanos"`
	HistoricalDBLookupNanos int64                         `json:"historicalDbLookupNanos"`
	OtherNanos              int64                         `json:"otherNanos"`
	Phases                  TraceTransactionProfilePhases `json:"phases"`
	Store                   *sdk.StoreTraceDump           `json:"store,omitempty"`
}

type TraceTransactionProfileResponse struct {
	Trace   interface{}             `json:"trace"`
	Profile TraceTransactionProfile `json:"profile"`
}

func (api *DebugAPI) TraceTransactionProfile(ctx context.Context, hash common.Hash, config *tracers.TraceConfig) (result interface{}, returnErr error) {
	startTime := time.Now()
	defer func() {
		recordMetricsWithError(ctx, "debug_traceTransactionProfile", api.connectionType, startTime, returnErr, recover())
	}()

	if returnErr = api.validateTraceTracer(config); returnErr != nil {
		return nil, returnErr
	}
	if returnErr = api.guardHistoricalDebugTraceByTxHash(ctx, "debug_traceTransactionProfile", hash); returnErr != nil {
		return nil, returnErr
	}

	ctx, done, err := api.prepareTraceContext(ctx)
	if err != nil {
		return nil, err
	}
	defer done()

	if config == nil {
		config = &tracers.TraceConfig{}
	}
	api.clampDefaultStructLogLimit(config)
	profileStart := time.Now()
	trace, err := replayTracer{backend: api.newProfileTracingBackend()}.traceTransaction(ctx, hash, config)
	if _, err = resultUnlessExpired(ctx, trace.result, err); err != nil {
		return nil, err
	}

	storeDump := dumpStoreTrace(trace.ctx)
	historicalLookupNanos := historicalLookupNanos(storeDump)
	totalNanos := time.Since(profileStart).Nanoseconds()
	otherNanos := totalNanos - historicalLookupNanos - trace.phases.ExecutionNanos
	if otherNanos < 0 {
		otherNanos = 0
	}

	return TraceTransactionProfileResponse{
		Trace: trace.result,
		Profile: TraceTransactionProfile{
			TotalNanos:              totalNanos,
			HistoricalDBLookupNanos: historicalLookupNanos,
			OtherNanos:              otherNanos,
			Phases:                  trace.phases,
			Store:                   storeDump,
		},
	}, nil
}

func (api *DebugAPI) newProfileTracingBackend() *Backend {
	tracingBackend := *api.backend
	tracingBackend.ctxProvider = func(height int64) sdk.Context {
		return api.ctxProvider(height).WithIsTracing(true)
	}
	tracingBackend.traceCtxProvider = defaultTraceContextProvider(tracingBackend.ctxProvider)
	return &tracingBackend
}

func dumpStoreTrace(ctx sdk.Context) *sdk.StoreTraceDump {
	if dumpable, ok := ctx.StoreTracer().(interface{ Dump() sdk.StoreTraceDump }); ok {
		dump := dumpable.Dump()
		return &dump
	}
	return nil
}

func historicalLookupNanos(storeDump *sdk.StoreTraceDump) int64 {
	if storeDump == nil {
		return 0
	}
	var total int64
	for _, key := range []string{"get", "has", "iterator", "iteratorNext"} {
		total += storeDump.Stats[key].TotalNanos
	}
	return total
}
