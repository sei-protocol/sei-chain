package evmrpc

// bench_tx.go — debug_benchTx: measurement-only delivery-path timing of ONE
// signed EVM transaction on a disposable overlay (gas-repricing,
// cross-cutting/supplementary experiments/transaction-initialization).
//
// The endpoint hands the decoded transaction to the follower's real block
// delivery path (the giga executor: app.executeEVMTxWithGigaExecutor, preceded
// by appante.EvmStatelessChecks exactly as makeGigaDeliverTx does) on a fresh
// cache branch of a request-level overlay built from the last committed state.
// Nothing is ever written back. The application registers the runner
// (BenchTxRunner) because the giga executor lives in package app.
//
// Outer clock: from just before EvmStatelessChecks to the ExecTxResult.
// Instrumented runs add in-process marks (time since the outer t0) at the
// giga-executor boundaries and, through a thin vm.StateDB wrapper handed to
// the EVM, at Prepare / Snapshot / SetNonce / Sub- / AddBalance / GetCode.
// Uninstrumented runs carry only the outer clock (timer-overhead control).

import (
	"context"
	"errors"
	"fmt"
	"runtime"

	"github.com/sei-protocol/sei-chain/sei-cosmos/version"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
)

type BenchTxFixture struct {
	Address common.Address `json:"address"`
	Code    *hexutil.Bytes `json:"code,omitempty"`    // runtime code installed in the overlay (nil = untouched)
	AddUsei *hexutil.Big   `json:"addUsei,omitempty"` // usei credited to the address in the overlay
}

type BenchTxRequest struct {
	TxA          hexutil.Bytes    `json:"txA"` // signed, RLP/typed-encoded transactions (same sender)
	TxB          hexutil.Bytes    `json:"txB"`
	Fixtures     []BenchTxFixture `json:"fixtures,omitempty"`
	FundSender   *hexutil.Big     `json:"fundSender,omitempty"` // usei credited to the recovered sender in the overlay
	Associate    bool             `json:"associate"`            // associate the sender's sei<->evm address in the overlay if it is not
	Pairs        int              `json:"pairs"`
	Order        []string         `json:"order,omitempty"` // per pair "AB" | "BA"; empty = alternate from AB
	Warmup       int              `json:"warmup"`          // untimed executions before the checks and pairs (alternating arms)
	Instrumented bool             `json:"instrumented"`
	Diag         bool             `json:"diag"`  // allocated bytes and minor faults per execution
	Trace        bool             `json:"trace"` // the untimed check runs record the opcodes executed
	PinCPU       int              `json:"pinCPU"`
	TxIndex      int              `json:"txIndex"`
}

type BenchTxMark struct {
	Name string `json:"name"`
	Ns   int64  `json:"ns"` // since the outer t0
}

type BenchTxExec struct {
	Seq     int           `json:"seq"`
	Pair    int           `json:"pair"`
	Slot    int           `json:"slot"` // 0 = first of the pair, 1 = second
	Arm     string        `json:"arm"`
	Kind    string        `json:"kind"` // warmup | check | timed
	OuterNs int64         `json:"outerNs"`
	Marks   []BenchTxMark `json:"marks,omitempty"`
	// result
	Code      uint32 `json:"code"`
	GasWanted int64  `json:"gasWanted"`
	GasUsed   int64  `json:"gasUsed"`
	VmError   string `json:"vmError,omitempty"`
	Log       string `json:"log,omitempty"`
	Err       string `json:"err,omitempty"` // runner error (fallback sentinel etc.)
	// state checks on the per-execution branch (never written back)
	NonceBefore           uint64        `json:"nonceBefore"`
	NonceAfter            uint64        `json:"nonceAfter"`
	SenderUseiBefore      string        `json:"senderUseiBefore"`
	SenderUseiAfter       string        `json:"senderUseiAfter"`
	SenderWeiBefore       string        `json:"senderWeiBefore"`
	SenderWeiAfter        string        `json:"senderWeiAfter"`
	RecipientUseiBefore   string        `json:"recipientUseiBefore"`
	RecipientUseiAfter    string        `json:"recipientUseiAfter"`
	RecipientWeiBefore    string        `json:"recipientWeiBefore"`
	RecipientWeiAfter     string        `json:"recipientWeiAfter"`
	CoinbaseUseiAfter     string        `json:"coinbaseUseiAfter"` // per-tx coinbase account (txIndex)
	CoinbaseWeiAfter      string        `json:"coinbaseWeiAfter"`
	RecipientCodeAfter    hexutil.Bytes `json:"recipientCodeAfter"`
	ReceiptGasUsed        uint64        `json:"receiptGasUsed"`
	ReceiptStatus         uint32        `json:"receiptStatus"`
	ReceiptEffectivePrice uint64        `json:"receiptEffectivePrice"`
	Opcodes               []string      `json:"opcodes,omitempty"`
	AllocBytes            int64         `json:"allocBytes,omitempty"`
	MinFlt                int64         `json:"minFlt,omitempty"`
}

type BenchTxResponse struct {
	Height           int64          `json:"height"`
	ChainID          string         `json:"chainId"`
	BaseFee          string         `json:"baseFee"` // next base fee used by the delivery path
	Sender           common.Address `json:"sender"`
	SenderSei        string         `json:"senderSei"`
	AssociatedBefore bool           `json:"associatedBefore"`
	ToA              common.Address `json:"toA"`
	ToB              common.Address `json:"toB"`
	CodeLenA         int            `json:"codeLenA"` // after fixtures
	CodeLenB         int            `json:"codeLenB"`
	Execs            []BenchTxExec  `json:"execs"`
	Before           BenchRuntime   `json:"before"`
	After            BenchRuntime   `json:"after"`
	Pinned           bool           `json:"pinned"`
	BuildCommit      string         `json:"buildCommit"`
	BuildVersion     string         `json:"buildVersion"`
	GoVersion        string         `json:"goVersion"`
	Note             string         `json:"note,omitempty"`
}

// BenchTxRunner is installed by the application (package app) when the bench
// API is enabled; evmrpc cannot import app.
var BenchTxRunner func(req *BenchTxRequest) (*BenchTxResponse, error)

// BenchRuntimeNow / BenchDiagNow expose the bench runtime samplers to package app.
func BenchRuntimeNow() BenchRuntime { return benchRuntime() }
func BenchDiagNow() (alloc uint64, minflt int64) {
	a := benchAllocBytes()
	mn, _ := benchFaults()
	return a, mn
}

func (api *BenchAPI) BenchTx(ctx context.Context, req BenchTxRequest) (*BenchTxResponse, error) {
	select {
	case api.sem <- struct{}{}:
		defer func() { <-api.sem }()
	default:
		return nil, errors.New("bench busy")
	}
	if BenchTxRunner == nil {
		return nil, errors.New("benchTx runner not installed")
	}
	if len(req.TxA) == 0 || len(req.TxB) == 0 || req.Pairs < 0 || req.Pairs > 1<<14 || req.Warmup < 0 || req.Warmup > 1<<12 {
		return nil, errors.New("benchTx: txA/txB required; pairs 0..16384; warmup 0..4096")
	}
	pinned := false
	if req.PinCPU >= 0 {
		runtime.LockOSThread()
		restore, err := benchPin(req.PinCPU)
		if err != nil {
			runtime.UnlockOSThread()
			return nil, fmt.Errorf("pin: %w", err)
		}
		defer func() {
			restore()
			runtime.UnlockOSThread()
		}()
		pinned = true
	}
	resp, err := BenchTxRunner(&req)
	if resp != nil {
		resp.Pinned = pinned
		resp.GoVersion = runtime.Version()
		resp.BuildVersion = version.Version
		resp.BuildCommit = version.Commit
	}
	return resp, err
}
