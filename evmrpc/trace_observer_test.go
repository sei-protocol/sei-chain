package evmrpc

import (
	"encoding/json"
	"errors"
	"reflect"
	"testing"
	"time"

	"github.com/ethereum/go-ethereum/core/tracing"
	ethtypes "github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/eth/tracers"
	"github.com/stretchr/testify/require"
)

// hooksOutsideExecution are the hooks that executing a transaction never triggers.
var hooksOutsideExecution = map[string]string{
	"OnTxEnd":             "txObserver.finish calls it once the transaction's effects are final",
	"OnBlockchainInit":    "blocks",
	"OnClose":             "blocks",
	"OnBlockStart":        "blocks",
	"OnBlockEnd":          "blocks",
	"OnSkippedBlock":      "blocks",
	"OnGenesisBlock":      "blocks",
	"OnSystemCallStart":   "system calls",
	"OnSystemCallStartV2": "system calls",
	"OnSystemCallEnd":     "system calls",
	"OnStateUpdate":       "blocks",
}

// tracerCallingBack returns a tracer that implements every hook by calling back with the hook's name.
func tracerCallingBack(called func(hook string)) *tracers.Tracer {
	hooks := &tracing.Hooks{}
	v := reflect.ValueOf(hooks).Elem()
	for i := range v.NumField() {
		name := v.Type().Field(i).Name
		v.Field(i).Set(reflect.MakeFunc(v.Field(i).Type(), func([]reflect.Value) []reflect.Value {
			called(name)
			return nil
		}))
	}
	return &tracers.Tracer{
		Hooks:     hooks,
		GetResult: func() (json.RawMessage, error) { return json.RawMessage(`"traced"`), nil },
		Stop:      func(error) {},
	}
}

// callHook calls the named hook with zero arguments, except for the VM context OnTxStart needs.
func callHook(hooks *tracing.Hooks, name string) {
	hook := reflect.ValueOf(hooks).Elem().FieldByName(name)
	args := make([]reflect.Value, hook.Type().NumIn())
	for i := range args {
		args[i] = reflect.Zero(hook.Type().In(i))
	}
	if name == "OnTxStart" {
		args[0] = reflect.ValueOf(&tracing.VMContext{})
	}
	hook.Call(args)
}

func TestTxObserverForwardsEveryHook(t *testing.T) {
	var called []string
	hooks := newTxObserver(tracerCallingBack(func(hook string) { called = append(called, hook) }), nil, nil).hooks()

	fields := reflect.TypeFor[tracing.Hooks]()
	for i := range fields.NumField() {
		name := fields.Field(i).Name
		if _, ok := hooksOutsideExecution[name]; ok {
			continue
		}
		t.Run(name, func(t *testing.T) {
			require.False(t, reflect.ValueOf(hooks).Elem().FieldByName(name).IsNil(), "tracers would never see %s", name)
			called = nil
			callHook(hooks, name)
			require.Equal(t, []string{name}, called)
		})
	}
}

func TestTxObserverLeavesOutHooksTheTracerLacks(t *testing.T) {
	hooks := newTxObserver(&tracers.Tracer{Hooks: &tracing.Hooks{}}, nil, nil).hooks()
	v := reflect.ValueOf(hooks).Elem()
	for i := range v.NumField() {
		name := v.Type().Field(i).Name
		observed := name == "OnTxStart" || name == "OnEnter" // the observer needs these itself
		require.Equal(t, observed, !v.Field(i).IsNil(), name)
	}
	callHook(hooks, "OnTxStart")
	callHook(hooks, "OnEnter")
}

func TestTxObserverContainsTracerPanic(t *testing.T) {
	var called []string
	observer := newTxObserver(tracerCallingBack(func(hook string) {
		called = append(called, hook)
		if hook == "OnOpcode" {
			panic("tracer bug")
		}
	}), nil, nil)
	hooks := observer.hooks()

	callHook(hooks, "OnEnter")
	require.NotPanics(t, func() { callHook(hooks, "OnOpcode") })
	callHook(hooks, "OnExit")
	require.Equal(t, []string{"OnEnter", "OnOpcode"}, called, "a tracer that panicked must not be called again")

	result, err := observer.finish(nil, &ethtypes.Receipt{})
	require.ErrorContains(t, err, "tracer bug")
	require.Nil(t, result)
}

func TestTxObserverTimeout(t *testing.T) {
	stopped := make(chan error, 1)
	var called []string
	tracer := tracerCallingBack(func(hook string) { called = append(called, hook) })
	tracer.Stop = func(err error) { stopped <- err }
	observer := newTxObserver(tracer, nil, nil)
	defer observer.stopAfter(t.Context(), time.Millisecond)()

	require.ErrorIs(t, <-stopped, errTraceTimeout)
	callHook(observer.hooks(), "OnOpcode")
	require.Empty(t, called, "a tracer that timed out must not be called again")

	result, err := observer.finish(nil, &ethtypes.Receipt{})
	require.ErrorIs(t, err, errTraceTimeout)
	require.Nil(t, result)
}

func TestTxObserverReportsTracerError(t *testing.T) {
	tracer := tracerCallingBack(func(string) {})
	errTracer := errors.New("no result")
	tracer.GetResult = func() (json.RawMessage, error) { return nil, errTracer }

	_, err := newTxObserver(tracer, nil, nil).finish(nil, &ethtypes.Receipt{})
	require.ErrorIs(t, err, errTracer)
}
