package evmrpc

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math/big"
	"sync"
	"sync/atomic"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/tracing"
	ethtypes "github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/core/vm"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/ethereum/go-ethereum/eth/tracers"
)

// errTraceTimeout is the result of a transaction whose trace ran past its timeout.
var errTraceTimeout = errors.New("execution timeout")

// txObserver shows one transaction's execution to a tracer. The tracer only watches: once it panics
// or times out it is shown nothing more, and the transaction finishes executing without it.
type txObserver struct {
	tracer *tracers.Tracer
	tx     *ethtypes.Transaction

	// state is what the tracer reads state through: the state before the transaction until the EVM
	// starts, the EVM's own state while it runs, and the state after the transaction from then on.
	state observedState
	// entered is whether the EVM reached the transaction's top-level call.
	entered bool
	// evmStarted is when the EVM was ready to run the transaction, zero if it never was.
	evmStarted time.Time

	// failure is why the tracer is no longer shown the execution, nil while it is.
	failure atomic.Pointer[error]
	// stopMu keeps a timeout from stopping the tracer while it builds its result.
	stopMu sync.Mutex
}

// observedState is a tracing.StateDB whose underlying state can be swapped.
type observedState struct{ tracing.StateDB }

func newTxObserver(tracer *tracers.Tracer, tx *ethtypes.Transaction, before tracing.StateDB) *txObserver {
	return &txObserver{tracer: tracer, tx: tx, state: observedState{before}}
}

// stopAfter fails the trace with errTraceTimeout once timeout passes or ctx's own deadline does. The
// returned function releases the timer.
func (o *txObserver) stopAfter(ctx context.Context, timeout time.Duration) func() {
	deadline, cancel := context.WithTimeout(ctx, timeout)
	context.AfterFunc(deadline, func() {
		if !errors.Is(deadline.Err(), context.DeadlineExceeded) {
			return
		}
		o.fail(errTraceTimeout)
		o.stopMu.Lock()
		defer o.stopMu.Unlock()
		// A tracer can be stuck in a hook of its own, so it has to be told as well.
		o.tracer.Stop(errTraceTimeout)
	})
	return cancel
}

// fail stops showing the execution to the tracer. The first failure is the one reported.
func (o *txObserver) fail(err error) {
	o.failure.CompareAndSwap(nil, &err)
}

// failed returns why the tracer is no longer shown the execution, nil while it is.
func (o *txObserver) failed() error {
	if failure := o.failure.Load(); failure != nil {
		return *failure
	}
	return nil
}

// show runs one call into the tracer, turning a panic into a failure of the trace.
func (o *txObserver) show(call func()) {
	if o.failed() != nil {
		return
	}
	defer func() {
		if r := recover(); r != nil {
			o.fail(fmt.Errorf("tracing failed: tracer panicked: %v", r))
		}
	}()
	call()
}

// finish tells the tracer the transaction ended with receipt, leaving the state after, and returns
// the trace.
func (o *txObserver) finish(after tracing.StateDB, receipt *ethtypes.Receipt) (result json.RawMessage, err error) {
	o.state.StateDB = after
	if o.tracer.OnTxEnd != nil {
		o.show(func() { o.tracer.OnTxEnd(receipt, nil) })
	}
	o.stopMu.Lock()
	defer o.stopMu.Unlock()
	o.show(func() { result, err = o.tracer.GetResult() })
	if failure := o.failed(); failure != nil {
		return nil, failure
	}
	return result, err
}

// showFailedCall shows the tracer a transaction, sent by from, whose top-level call failed with err and
// used gasUsed without running. env is what the EVM would have run it with.
func (o *txObserver) showFailedCall(env *tracing.VMContext, from common.Address, err error, gasUsed uint64) {
	typ, to := vm.CREATE, crypto.CreateAddress(from, o.tx.Nonce())
	if o.tx.To() != nil {
		typ, to = vm.CALL, *o.tx.To()
	}
	gas, gasLeft := tracing.Gas{Execution: o.tx.Gas()}, tracing.Gas{Execution: o.tx.Gas() - gasUsed}
	hooks := o.hooks()
	hooks.OnTxStart(env, o.tx, from)
	hooks.EmitEnter(0, byte(typ), from, to, o.tx.Data(), gas, o.tx.Value())
	hooks.EmitExit(0, nil, gas, gasLeft, err, true)
}

// hooks returns the hooks to execute the transaction with. They cover everything a transaction can
// trigger; hooks for whole blocks have no counterpart here.
func (o *txObserver) hooks() *tracing.Hooks {
	h := o.tracer.Hooks
	observed := &tracing.Hooks{
		OnTxStart: func(env *tracing.VMContext, _ *ethtypes.Transaction, from common.Address) {
			o.evmStarted = time.Now()
			running := env.StateDB
			env.StateDB = &o.state
			if h.OnTxStart != nil {
				o.show(func() { h.OnTxStart(env, o.tx, from) })
			}
			o.state.StateDB = running
		},
		OnEnter: func(depth int, typ byte, from, to common.Address, input []byte, gas uint64, value *big.Int) {
			o.entered = true
			if h.OnEnter != nil {
				o.show(func() { h.OnEnter(depth, typ, from, to, input, gas, value) })
			}
		},
	}
	if h.OnEnterV2 != nil {
		observed.OnEnterV2 = func(depth int, typ byte, from, to common.Address, input []byte, gas tracing.Gas, value *big.Int) {
			o.entered = true
			o.show(func() { h.OnEnterV2(depth, typ, from, to, input, gas, value) })
		}
	}
	if h.OnExit != nil {
		observed.OnExit = func(depth int, output []byte, gasUsed uint64, err error, reverted bool) {
			o.show(func() { h.OnExit(depth, output, gasUsed, err, reverted) })
		}
	}
	if h.OnExitV2 != nil {
		observed.OnExitV2 = func(depth int, output []byte, gasLeft tracing.Gas, err error, reverted bool) {
			o.show(func() { h.OnExitV2(depth, output, gasLeft, err, reverted) })
		}
	}
	if h.OnOpcode != nil {
		observed.OnOpcode = func(pc uint64, op byte, gas, cost uint64, scope tracing.OpContext, rData []byte, depth int, err error) {
			o.show(func() { h.OnOpcode(pc, op, gas, cost, scope, rData, depth, err) })
		}
	}
	if h.OnOpcodeV2 != nil {
		observed.OnOpcodeV2 = func(pc uint64, op byte, gas, cost tracing.Gas, scope tracing.OpContext, rData []byte, depth int, err error) {
			o.show(func() { h.OnOpcodeV2(pc, op, gas, cost, scope, rData, depth, err) })
		}
	}
	if h.OnFault != nil {
		observed.OnFault = func(pc uint64, op byte, gas, cost uint64, scope tracing.OpContext, depth int, err error) {
			o.show(func() { h.OnFault(pc, op, gas, cost, scope, depth, err) })
		}
	}
	if h.OnFaultV2 != nil {
		observed.OnFaultV2 = func(pc uint64, op byte, gas, cost tracing.Gas, scope tracing.OpContext, depth int, err error) {
			o.show(func() { h.OnFaultV2(pc, op, gas, cost, scope, depth, err) })
		}
	}
	if h.OnGasChange != nil {
		observed.OnGasChange = func(before, after uint64, reason tracing.GasChangeReason) {
			o.show(func() { h.OnGasChange(before, after, reason) })
		}
	}
	if h.OnGasChangeV2 != nil {
		observed.OnGasChangeV2 = func(before, after tracing.Gas, reason tracing.GasChangeReason) {
			o.show(func() { h.OnGasChangeV2(before, after, reason) })
		}
	}
	if h.OnBalanceChange != nil {
		observed.OnBalanceChange = func(addr common.Address, before, after *big.Int, reason tracing.BalanceChangeReason) {
			o.show(func() { h.OnBalanceChange(addr, before, after, reason) })
		}
	}
	if h.OnNonceChange != nil {
		observed.OnNonceChange = func(addr common.Address, before, after uint64) {
			o.show(func() { h.OnNonceChange(addr, before, after) })
		}
	}
	if h.OnNonceChangeV2 != nil {
		observed.OnNonceChangeV2 = func(addr common.Address, before, after uint64, reason tracing.NonceChangeReason) {
			o.show(func() { h.OnNonceChangeV2(addr, before, after, reason) })
		}
	}
	if h.OnCodeChange != nil {
		observed.OnCodeChange = func(addr common.Address, prevCodeHash common.Hash, prevCode []byte, codeHash common.Hash, code []byte) {
			o.show(func() { h.OnCodeChange(addr, prevCodeHash, prevCode, codeHash, code) })
		}
	}
	if h.OnCodeChangeV2 != nil {
		observed.OnCodeChangeV2 = func(addr common.Address, prevCodeHash common.Hash, prevCode []byte, codeHash common.Hash, code []byte, reason tracing.CodeChangeReason) {
			o.show(func() { h.OnCodeChangeV2(addr, prevCodeHash, prevCode, codeHash, code, reason) })
		}
	}
	if h.OnStorageChange != nil {
		observed.OnStorageChange = func(addr common.Address, slot, before, after common.Hash) {
			o.show(func() { h.OnStorageChange(addr, slot, before, after) })
		}
	}
	if h.OnLog != nil {
		observed.OnLog = func(log *ethtypes.Log) {
			o.show(func() { h.OnLog(log) })
		}
	}
	if h.OnBlockHashRead != nil {
		observed.OnBlockHashRead = func(number uint64, hash common.Hash) {
			o.show(func() { h.OnBlockHashRead(number, hash) })
		}
	}
	return observed
}
