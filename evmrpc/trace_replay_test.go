package evmrpc

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"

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
				return b.runTraceJobs(ctx, sdk.Context{}, jobs, traceSpec{})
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
