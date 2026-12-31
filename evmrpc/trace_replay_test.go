package evmrpc

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ethereum/go-ethereum/eth/tracers"
	"github.com/stretchr/testify/require"

	"github.com/sei-protocol/sei-chain/sei-cosmos/testutil"
	sdk "github.com/sei-protocol/sei-chain/sei-cosmos/types"
	abci "github.com/sei-protocol/sei-chain/sei-tendermint/abci/types"
)

// executorFunc is a TxExecutor that calls itself.
type executorFunc func(ctx sdk.Context, tx []byte) *abci.ExecTxResult

func (f executorFunc) DeliverTxWithResult(ctx sdk.Context, tx []byte, _ sdk.Tx) *abci.ExecTxResult {
	return f(ctx, tx)
}

func TestRunTraceJobsStopsOnceContextEnds(t *testing.T) {
	for _, tc := range []struct {
		name string
		run  func(*Backend, context.Context, []blockTraceJob) error
	}{
		{
			name: "sequential",
			run: func(b *Backend, ctx context.Context, jobs []blockTraceJob) error {
				return b.runTraceJobs(ctx, sdk.Context{}, jobs, traceSpec{}, nil)
			},
		},
		{
			name: "parallel",
			run: func(b *Backend, ctx context.Context, jobs []blockTraceJob) error {
				return b.runTraceJobsParallel(ctx, sdk.Context{}, jobs, traceSpec{}, 2)
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			var executed []string
			backend := &Backend{app: executorFunc(func(_ sdk.Context, tx []byte) *abci.ExecTxResult {
				executed = append(executed, string(tx))
				cancel()
				return &abci.ExecTxResult{}
			})}

			err := tc.run(backend, ctx, []blockTraceJob{
				{tx: replayedTx{index: 0, bytes: []byte("first")}},
				{tx: replayedTx{index: 1, bytes: []byte("second")}},
			})
			require.ErrorIs(t, err, context.Canceled)
			require.Equal(t, []string{"first"}, executed)
		})
	}
}

func TestRunTraceJobsParallelWaitsForWorkersWhenExecutionPanics(t *testing.T) {
	executing := make(chan struct{})
	backend := &Backend{app: executorFunc(func(sdk.Context, []byte) *abci.ExecTxResult {
		close(executing)
		panic("execution panicked")
	})}
	var workerReturned atomic.Bool
	spec := traceSpec{decode: func([]byte) (sdk.Tx, error) {
		<-executing
		time.Sleep(50 * time.Millisecond)
		workerReturned.Store(true)
		return nil, errors.New("nothing to trace")
	}}
	ctx := testutil.DefaultContext(sdk.NewKVStoreKey("store"), sdk.NewTransientStoreKey("transient"))

	require.PanicsWithValue(t, "execution panicked", func() {
		_ = backend.runTraceJobsParallel(t.Context(), ctx, []blockTraceJob{{result: &tracers.TxTraceResult{}}}, spec, 2)
	})
	require.True(t, workerReturned.Load(), "a worker outlived the replay whose state it reads")
}
