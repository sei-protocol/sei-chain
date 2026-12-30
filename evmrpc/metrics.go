package evmrpc

import (
	"context"
	"errors"
	"slices"
	"time"

	"github.com/ethereum/go-ethereum/rpc"
	"github.com/sei-protocol/sei-chain/x/evm/types"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/metric"
)

const (
	endpointKey     = "endpoint"
	connectionKey   = "connection"
	successKey      = "success"
	errorClassKey   = "error_class"
	jsonrpcCodeKey  = "jsonrpc_code"
	rejectReasonKey = "reason"
	protocolKey     = "protocol"
	protocolHTTP    = "http"
	protocolWS      = "ws"
	// reject reason values for requestRejectedCount.
	rejectReasonOversize      = "oversize"       // body exceeded max_request_body_bytes
	rejectReasonBudgetMidread = "budget_midread" // global byte budget exhausted mid-body read
	rejectReasonSlowBody      = "slow_body"      // body read idle timeout exceeded
	rejectReasonBusy          = "busy"           // WS admission budget/frame wait timed out
	rejectReasonRateLimited   = "rate_limited"   // per-IP token bucket exhausted
	rejectReasonUnparseable   = "unparseable"    // rate-limit method parse failed (malformed JSON-RPC)
	rejectReasonReadError     = "read_error"     // request body could not be read (I/O error, missing body)
	// drop reason values for newHeadsDroppedBlockCount.
	newHeadsDropMissed             = "missed"               // the event never reached the newHeads goroutine
	newHeadsDropBaseFeeUnavailable = "base_fee_unavailable" // the parent's state could not be read
	newHeadsDropStateUnavailable   = "state_unavailable"    // the block's own state could not be read
	// skip reason values for replayCheckSkippedBlockCount.
	replaySkipParallel    = "parallel"    // replayed through enable_parallelized_block_trace
	replaySkipUpgrade     = "upgrade"     // the block ran an upgrade, which a replay leaves out
	replaySkipCancelled   = "cancelled"   // the caller went away during the check
	replaySkipDeadline    = "deadline"    // the trace had too little time left for the check
	replaySkipUnavailable = "unavailable" // committed state, a receipt or the block's events could not be read
	replaySkipPanic       = "panic"       // the check panicked
	// kind values for replayCheckMismatchedBlockCount.
	mismatchKindKey       = "kind"
	replayMismatchBalance = "balance"
	replayMismatchReceipt = "receipt"
	// error_class values; empty string ("") means success.
	errorClassPanic              = "panic"
	errorClassExecutionReverted  = "execution_reverted"
	errorClassEVMNotSupported    = "evm_not_supported"
	errorClassSeiLegacyDisabled  = "sei_legacy_disabled"
	errorClassAssociationMissing = "association_missing"
	errorClassLogQueryRefused    = "log_query_refused"
	errorClassJSONRPCError       = "jsonrpc_error"
	errorClassUnknown            = "unknown"
	// jsonrpc_code bucket values; empty string ("") means no code (success or untyped error).
	// Ranges follow JSON-RPC 2.0: predefined codes -32700..-32600, server codes -32099..-32000.
	jsonrpcCodeBucketSpec   = "spec"
	jsonrpcCodeBucketServer = "server"
	jsonrpcCodeBucketOther  = "other"
)

// JSON-RPC and websocket connection metrics use the OpenTelemetry Meter API.
// The process-wide MeterProvider (e.g. Prometheus exporter with namespace) is
// configured by the application.

var (
	rpcTelemetryMeter = otel.Meter("evmrpc")

	metrics = struct {
		requestLatencySeconds            metric.Float64Histogram
		wsConnectionCount                metric.Int64Counter
		wsActiveConnectionCount          metric.Int64UpDownCounter
		historicalDebugTraceAttemptCount metric.Int64Counter
		requestRejectedCount             metric.Int64Counter
		newHeadsDroppedBlockCount        metric.Int64Counter
		replayCheckBlockCount            metric.Int64Counter
		replayCheckMismatchedBlockCount  metric.Int64Counter
		replayCheckSkippedBlockCount     metric.Int64Counter
		replayCheckSeconds               metric.Float64Histogram
	}{
		requestLatencySeconds: must(rpcTelemetryMeter.Float64Histogram(
			"evmrpc_request_latency_seconds",
			metric.WithDescription("RPC request latency in seconds (labeled by success, error_class, and jsonrpc_code bucket)"),
			metric.WithUnit("s"),
			metric.WithExplicitBucketBoundaries(
				0.0005, 0.001, 0.0025, 0.005, 0.01, 0.025, 0.05, 0.1, 0.25,
				0.5, 1, 2.5, 5, 10, 30,
			),
		)),
		wsConnectionCount: must(rpcTelemetryMeter.Int64Counter(
			"evmrpc_websocket_connects_total",
			metric.WithDescription("Number of new websocket connections"),
			metric.WithUnit("{count}"),
		)),
		wsActiveConnectionCount: must(rpcTelemetryMeter.Int64UpDownCounter(
			"evmrpc_websocket_connections",
			metric.WithDescription("Number of currently connected websocket clients"),
			metric.WithUnit("{count}"),
		)),
		historicalDebugTraceAttemptCount: must(rpcTelemetryMeter.Int64Counter(
			"evmrpc_historical_debug_trace_attempts_total",
			metric.WithDescription("Number of debug_trace* requests targeting historical blocks"),
			metric.WithUnit("{count}"),
		)),
		requestRejectedCount: must(rpcTelemetryMeter.Int64Counter(
			"evmrpc_requests_rejected_total",
			metric.WithDescription("Number of JSON-RPC requests rejected by admission control (labeled by protocol and reason: oversize or busy)"),
			metric.WithUnit("{count}"),
		)),
		newHeadsDroppedBlockCount: must(rpcTelemetryMeter.Int64Counter(
			"evmrpc_newheads_dropped_blocks_total",
			metric.WithDescription("Number of blocks eth_subscribe(\"newHeads\") sent no header for (labeled by reason: missed or base_fee_unavailable)"),
			metric.WithUnit("{count}"),
		)),
		replayCheckBlockCount: must(rpcTelemetryMeter.Int64Counter(
			"evmrpc_trace_replay_check_blocks_total",
			metric.WithDescription("Number of traced blocks whose replay was compared in full with committed receipts and balances"),
			metric.WithUnit("{count}"),
		)),
		replayCheckMismatchedBlockCount: must(rpcTelemetryMeter.Int64Counter(
			"evmrpc_trace_replay_check_mismatched_blocks_total",
			metric.WithDescription("Number of traced blocks whose replay differs from the chain (labeled by kind: balance or receipt)"),
			metric.WithUnit("{count}"),
		)),
		replayCheckSkippedBlockCount: must(rpcTelemetryMeter.Int64Counter(
			"evmrpc_trace_replay_check_skipped_blocks_total",
			metric.WithDescription("Number of traced blocks whose replay was not compared in full (labeled by reason: parallel, upgrade, cancelled, deadline, unavailable or panic)"),
			metric.WithUnit("{count}"),
		)),
		replayCheckSeconds: must(rpcTelemetryMeter.Float64Histogram(
			"evmrpc_trace_replay_check_seconds",
			metric.WithDescription("Time the replay check added to a block trace, in seconds"),
			metric.WithUnit("s"),
			metric.WithExplicitBucketBoundaries(
				0.0001, 0.00025, 0.0005, 0.001, 0.0025, 0.005, 0.01, 0.025, 0.05, 0.1, 0.25, 0.5, 1, 2.5, 5, 15,
			),
		)),
	}
)

// rpcJSONCoder matches errors serialized by go-ethereum rpc with a JSON-RPC error code.
type rpcJSONCoder interface {
	ErrorCode() int
}

func classifyRPCMetricError(err error, panicked bool) (errorClass string, jsonrpcCodeBucket string) {
	if panicked {
		return errorClassPanic, bucketJSONRPCCode(internalErrorCode)
	}
	if err == nil {
		return "", "" // success: omit both to keep the high-volume happy path cheap
	}
	var rev *RevertError
	if errors.As(err, &rev) {
		return errorClassExecutionReverted, bucketJSONRPCCode(int64(rev.ErrorCode()))
	}
	var notSup *ErrEVMNotSupported
	if errors.As(err, &notSup) {
		return errorClassEVMNotSupported, bucketJSONRPCCode(int64(notSup.ErrorCode()))
	}
	var legacy *errSeiLegacyNotEnabled
	if errors.As(err, &legacy) {
		return errorClassSeiLegacyDisabled, bucketJSONRPCCode(int64(legacy.ErrorCode()))
	}
	var refused *errLogQueryRefused
	if errors.As(err, &refused) {
		return errorClassLogQueryRefused, bucketJSONRPCCode(int64(refused.ErrorCode()))
	}
	var assoc types.AssociationMissingErr
	if errors.As(err, &assoc) {
		return errorClassAssociationMissing, ""
	}
	var coder rpcJSONCoder
	if errors.As(err, &coder) {
		return errorClassJSONRPCError, bucketJSONRPCCode(int64(coder.ErrorCode()))
	}
	return errorClassUnknown, ""
}

// bucketJSONRPCCode maps a raw JSON-RPC error code to a low-cardinality string bucket.
// JSON-RPC 2.0 predefined range: -32700..-32600; server-defined range: -32099..-32000.
func bucketJSONRPCCode(code int64) string {
	switch {
	case code >= -32700 && code <= -32600:
		return jsonrpcCodeBucketSpec
	case code >= -32099 && code <= -32000:
		return jsonrpcCodeBucketServer
	default:
		return jsonrpcCodeBucketOther
	}
}

func recordRPCLatency(ctx context.Context, endpoint, connection string, success bool, err error, panicked bool, start time.Time) {
	seconds := time.Since(start).Seconds()
	errorClass, jsonrpcCodeBucket := classifyRPCMetricError(err, panicked)
	metrics.requestLatencySeconds.Record(ctx, seconds,
		metric.WithAttributes(
			attribute.String(endpointKey, endpoint),
			attribute.String(connectionKey, connection),
			attribute.Bool(successKey, success),
			attribute.String(errorClassKey, errorClass),
			attribute.String(jsonrpcCodeKey, jsonrpcCodeBucket),
		),
	)
}

func recordWebsocketConnect(ctx context.Context) {
	metrics.wsConnectionCount.Add(ctx, 1)
	metrics.wsActiveConnectionCount.Add(ctx, 1)
}

func recordWebsocketDisconnect(ctx context.Context) {
	metrics.wsActiveConnectionCount.Add(ctx, -1)
}

func recordHistoricalDebugTraceAttempt(ctx context.Context, endpoint, connection string) {
	metrics.historicalDebugTraceAttemptCount.Add(ctx, 1,
		metric.WithAttributes(
			attribute.String(endpointKey, endpoint),
			attribute.String(connectionKey, connection),
		),
	)
}

// recordRequestRejected counts an HTTP JSON-RPC request dropped by pre-decode
// admission control. reason is one of rejectReasonOversize, rejectReasonBudgetMidread,
// rejectReasonSlowBody, rejectReasonRateLimited, rejectReasonUnparseable, or rejectReasonReadError.
// No endpoint dimension is recorded: the rejection happens before the JSON-RPC
// method is decoded, so it is not yet known.
func recordRequestRejected(ctx context.Context, reason string) {
	metrics.requestRejectedCount.Add(ctx, 1,
		metric.WithAttributes(
			attribute.String(protocolKey, protocolHTTP),
			attribute.String(rejectReasonKey, reason),
		),
	)
}

// recordNewHeadsDroppedBlocks counts blocks that eth_subscribe("newHeads") sent no header for. reason is
// newHeadsDropMissed or newHeadsDropBaseFeeUnavailable.
func recordNewHeadsDroppedBlocks(ctx context.Context, count int64, reason string) {
	metrics.newHeadsDroppedBlockCount.Add(ctx, count, metric.WithAttributes(attribute.String(rejectReasonKey, reason)))
}

// recordReplayCheck records a replay check that took elapsed. err is why the block was not compared in full,
// nil if it was.
func recordReplayCheck(ctx context.Context, elapsed time.Duration, mismatches []replayMismatch, err error) {
	metrics.replayCheckSeconds.Record(ctx, elapsed.Seconds())
	if reason := replaySkipReason(err); reason != "" {
		metrics.replayCheckSkippedBlockCount.Add(ctx, 1, metric.WithAttributes(attribute.String(rejectReasonKey, reason)))
	} else {
		metrics.replayCheckBlockCount.Add(ctx, 1)
	}
	for _, kind := range []string{replayMismatchBalance, replayMismatchReceipt} {
		if slices.ContainsFunc(mismatches, func(m replayMismatch) bool { return m.kind == kind }) {
			metrics.replayCheckMismatchedBlockCount.Add(ctx, 1, metric.WithAttributes(attribute.String(mismatchKindKey, kind)))
		}
	}
}

// mapWSAdmissionRejectReason normalizes sei go-ethereum WS admission-hook reasons
// to the same oversize/busy vocabulary HTTP uses on evmrpc_requests_rejected_total.
func mapWSAdmissionRejectReason(reason string) string {
	switch reason {
	case rpc.WSAdmissionReasonOversizeFrame:
		return rejectReasonOversize
	case rpc.WSAdmissionReasonBudgetWaitTimeout, rpc.WSAdmissionReasonFrameAdmissionTimeout:
		return rejectReasonBusy
	default:
		return reason
	}
}

func recordWSAdmissionRejected(ctx context.Context, reason string) {
	metrics.requestRejectedCount.Add(ctx, 1,
		metric.WithAttributes(
			attribute.String(protocolKey, protocolWS),
			attribute.String(rejectReasonKey, mapWSAdmissionRejectReason(reason)),
		),
	)
}
