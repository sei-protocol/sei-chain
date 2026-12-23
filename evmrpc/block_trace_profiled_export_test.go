package evmrpc_test

import (
	"context"
	"math/big"
	"sync"
	"testing"

	"github.com/ethereum/go-ethereum/common"
	gethtypes "github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/core/vm"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/ethereum/go-ethereum/eth/tracers"
	"github.com/ethereum/go-ethereum/eth/tracers/tracersutils"
	"github.com/ethereum/go-ethereum/trie"
	"github.com/sei-protocol/sei-chain/app"
	"github.com/sei-protocol/sei-chain/app/legacyabci"
	"github.com/sei-protocol/sei-chain/evmrpc"
	"github.com/sei-protocol/sei-chain/sei-cosmos/client"
	sdk "github.com/sei-protocol/sei-chain/sei-cosmos/types"
	"github.com/sei-protocol/sei-chain/x/evm/state"
	"github.com/sei-protocol/sei-chain/x/evm/types"
	"github.com/stretchr/testify/require"
)

func TestProfiledTraceBlockParallelMetadataLoopRespectsContext(t *testing.T) {
	t.Parallel()

	header := &gethtypes.Header{Number: big.NewInt(1)}
	block := gethtypes.NewBlock(header, &gethtypes.Body{}, nil, trie.NewStackTrie(nil))
	blockHash := block.Hash()
	signer := gethtypes.LatestSignerForChainID(big.NewInt(1))

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()

	var secondRunnableCalls int
	metadata := []tracersutils.TraceBlockMetadata{
		{
			TraceRunnable: func(vm.StateDB) { cancel() },
		},
		{
			TraceRunnable: func(vm.StateDB) { secondRunnableCalls++ },
		},
	}

	stateDB := state.NewDBImpl(Ctx, EVMKeeper, false)
	api := evmrpc.NewDebugAPIForTest(evmrpc.NewTraceBackendForTest(EVMKeeper, func(int64) sdk.Context { return Ctx }))
	got, err := evmrpc.ProfiledTraceBlockParallelForTest(
		api,
		ctx,
		block,
		metadata,
		nil,
		stateDB,
		signer,
		blockHash,
		nil,
		2,
	)
	require.ErrorIs(t, err, context.Canceled)
	require.Nil(t, got)
	require.Zero(t, secondRunnableCalls)
}

// TestProfiledTraceBlockSequentialStopsAtUnknownState traces a block whose first
// transaction the replay does not bring to the end it had on the chain: its execution runs
// out of time, or its trace does not start. The next transaction reports that, rather than
// a trace of a state the chain never had.
func TestProfiledTraceBlockSequentialStopsAtUnknownState(t *testing.T) {
	testApp := app.Setup(t, false, false, false)
	k := &testApp.EvmKeeper
	ctx := testApp.GetContextForDeliverTx([]byte{}).WithBlockHeight(8).WithIsEVM(true)
	key, err := crypto.GenerateKey()
	require.NoError(t, err)
	sender := crypto.PubkeyToAddress(key.PublicKey)
	funds := sdk.NewCoins(sdk.NewCoin("usei", sdk.NewInt(100_000_000)))
	require.NoError(t, testApp.BankKeeper.MintCoins(ctx, types.ModuleName, funds))
	require.NoError(t, testApp.BankKeeper.SendCoinsFromModuleToAccount(ctx, types.ModuleName, sender[:], funds))
	loop := common.HexToAddress("0x00000000000000000000000000000000000b0002")
	k.SetCode(ctx, loop, common.FromHex("0x5b600056")) // JUMPDEST PUSH1 0 JUMP

	backend := evmrpc.NewBackend(func(int64) sdk.Context { return ctx }, k, legacyabci.BeginBlockKeepers{}, func(int64) client.TxConfig { return TxConfig }, nil, &SConfig, testApp.BaseApp, testApp.TracerAnteHandler, evmrpc.NewBlockCache(3000), &sync.Mutex{}, nil)
	blockCtx, err := k.GetVMBlockContext(ctx, k.GetGasPool())
	require.NoError(t, err)
	signer := gethtypes.LatestSignerForChainID(k.ChainID(ctx))
	var txs []*gethtypes.Transaction
	for nonce, to := range []common.Address{loop, sender} {
		txs = append(txs, gethtypes.MustSignNewTx(key, signer, &gethtypes.DynamicFeeTx{
			ChainID: k.ChainID(ctx), Nonce: uint64(nonce), GasFeeCap: blockCtx.BaseFee, Gas: 10_000_000, To: &to, //nolint:gosec
		}))
	}
	header := &gethtypes.Header{Number: big.NewInt(ctx.BlockHeight()), BaseFee: blockCtx.BaseFee}
	block := gethtypes.NewBlock(header, &gethtypes.Body{Transactions: txs}, nil, trie.NewStackTrie(nil))

	for _, tc := range []struct{ name, timeout, want string }{
		{name: "execution runs out of time", timeout: "10ms", want: "execution timeout"},
		{name: "trace does not start", timeout: "soon", want: "invalid duration"},
	} {
		for name, metadata := range map[string][]tracersutils.TraceBlockMetadata{
			"without metadata": nil,
			"with metadata":    {{ShouldIncludeInTraceResult: true}, {ShouldIncludeInTraceResult: true, IdxInEthBlock: 1}},
		} {
			t.Run(tc.name+" "+name, func(t *testing.T) {
				cacheCtx, _ := ctx.CacheContext()
				results, err := evmrpc.ProfiledTraceBlockSequentialForTest(evmrpc.NewDebugAPIForTest(backend), t.Context(), block, metadata,
					&tracers.TraceConfig{Timeout: &tc.timeout}, state.NewDBImpl(cacheCtx, k, true), *blockCtx, signer, make([]*tracers.TxTraceResult, len(txs)))
				require.NoError(t, err)
				require.Len(t, results, len(txs))
				require.Contains(t, results[0].Error, tc.want)
				require.Nil(t, results[1].Result)
				require.Equal(t, txs[1].Hash(), results[1].TxHash)
				require.Equal(t, "state advancement failed at prior tx: "+results[0].Error, results[1].Error)
			})
		}
	}

	// With enough time, the second transaction is traced on top of the first.
	single := gethtypes.NewBlock(header, &gethtypes.Body{Transactions: []*gethtypes.Transaction{
		gethtypes.MustSignNewTx(key, signer, &gethtypes.DynamicFeeTx{ChainID: k.ChainID(ctx), GasFeeCap: blockCtx.BaseFee, Gas: 21000, To: &sender}),
		txs[1],
	}}, nil, trie.NewStackTrie(nil))
	cacheCtx, _ := ctx.CacheContext()
	results, err := evmrpc.ProfiledTraceBlockSequentialForTest(evmrpc.NewDebugAPIForTest(backend), t.Context(), single, nil,
		&tracers.TraceConfig{}, state.NewDBImpl(cacheCtx, k, true), *blockCtx, signer, make([]*tracers.TxTraceResult, len(txs)))
	require.NoError(t, err)
	for _, result := range results {
		require.Empty(t, result.Error)
		require.NotNil(t, result.Result)
	}
}
