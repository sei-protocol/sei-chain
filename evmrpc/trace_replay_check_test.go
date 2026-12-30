package evmrpc_test

import (
	"bytes"
	"context"
	"log/slog"
	"strings"
	"sync"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/sei-protocol/sei-chain/app"
	"github.com/sei-protocol/sei-chain/evmrpc"
	"github.com/sei-protocol/sei-chain/sei-cosmos/client"
	sdk "github.com/sei-protocol/sei-chain/sei-cosmos/types"
	banktypes "github.com/sei-protocol/sei-chain/sei-cosmos/x/bank/types"
	abci "github.com/sei-protocol/sei-chain/sei-tendermint/abci/types"
	"github.com/sei-protocol/sei-chain/sei-tendermint/rpc/coretypes"
	tmtypes "github.com/sei-protocol/sei-chain/sei-tendermint/types"
	testkeeper "github.com/sei-protocol/sei-chain/testutil/keeper"
)

// payingExecutor is a TxExecutor for which every transaction adds one usei to an account.
type payingExecutor struct {
	app      *app.App
	payee    sdk.AccAddress
	t        *testing.T
	executed int
}

func (e *payingExecutor) DeliverTxWithResult(ctx sdk.Context, _ []byte, _ sdk.Tx) *abci.ExecTxResult {
	require.NoError(e.t, e.app.BankKeeper.AddCoins(ctx, e.payee, sdk.NewCoins(sdk.NewCoin("usei", sdk.OneInt())), true))
	e.executed++
	return &abci.ExecTxResult{}
}

// TestCheckedTraceOfDifferingReplay ensures a replay that ends in another balance than committed state
// holds is logged, while the caller gets its trace, also when the request ends during the check.
func TestCheckedTraceOfDifferingReplay(t *testing.T) {
	const height = int64(42)
	testApp := app.Setup(t, false, false, false)
	payee, _ := testkeeper.MockAddressPair()
	txBuilder := TxConfig.NewTxBuilder()
	require.NoError(t, txBuilder.SetMsgs(banktypes.NewMsgSend(payee, payee, sdk.NewCoins(sdk.NewCoin("usei", sdk.OneInt())))))
	rawTx, err := Encoder(txBuilder.GetTx())
	require.NoError(t, err)
	tmClient := &fixedBlockClient{block: &coretypes.ResultBlock{Block: &tmtypes.Block{
		Header: mockBlockHeader(height), Data: tmtypes.Data{Txs: []tmtypes.Tx{rawTx, rawTx}}, LastCommit: &tmtypes.Commit{Height: height},
	}}}
	committed := testApp.GetContextForDeliverTx([]byte{}).WithBlockHeight(height)
	primeReceiptStore(t, testApp.EvmKeeper.ReceiptStore(), height)

	trace := func(ctx context.Context, checked bool, duringCheck func()) (any, string) {
		var logs bytes.Buffer
		defer evmrpc.SetReplayCheckLoggerForTest(slog.New(slog.NewTextHandler(&logs, &slog.HandlerOptions{Level: slog.LevelDebug})))()
		executor := &payingExecutor{app: testApp, payee: payee, t: t}
		ctxProvider := func(h int64) sdk.Context {
			if executor.executed == 2 {
				duringCheck()
			}
			branch, _ := committed.CacheContext()
			if h != evmrpc.LatestCtxHeight {
				branch = branch.WithBlockHeight(h)
			}
			return branch
		}
		backend := evmrpc.NewBackend(
			ctxProvider, &testApp.EvmKeeper, testApp.BeginBlockKeepers, func(int64) client.TxConfig { return TxConfig },
			tmClient, &SConfig, executor, evmrpc.NewBlockCache(3000), &sync.Mutex{},
			evmrpc.NewWatermarkManager(tmClient, ctxProvider, nil, testApp.EvmKeeper.ReceiptStore()),
		)
		results, err := evmrpc.CheckedTraceBlockForTest(ctx, backend, 42, checked)
		require.NoError(t, err)
		return results, logs.String()
	}

	unchecked, logs := trace(t.Context(), false, func() {})
	require.Empty(t, logs)

	checked, logs := trace(t.Context(), true, func() {})
	require.Equal(t, unchecked, checked)
	require.Equal(t, 1, strings.Count(logs, "\n"), logs)
	require.Contains(t, logs, "level=WARN")
	require.Contains(t, logs, "height=42")
	require.Contains(t, logs, "omitted=0")
	require.Contains(t, logs, "balance of "+payee.String()+", tx 1: replayed 2000000000000wei, committed 0wei")

	ctx, cancel := context.WithCancel(t.Context())
	cancelled, logs := trace(ctx, true, cancel)
	require.Error(t, ctx.Err())
	require.Equal(t, unchecked, cancelled)
	require.Contains(t, logs, "level=DEBUG")
	require.Contains(t, logs, "reason=cancelled")
	require.NotContains(t, logs, "level=WARN")
}
