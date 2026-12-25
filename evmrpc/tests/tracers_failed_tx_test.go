package tests

import (
	"bytes"
	"math/big"
	"strings"
	"testing"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
	ethtypes "github.com/ethereum/go-ethereum/core/types"
	"github.com/sei-protocol/sei-chain/app"
	evmrpcconfig "github.com/sei-protocol/sei-chain/evmrpc/config"
	sdk "github.com/sei-protocol/sei-chain/sei-cosmos/types"
	sdkerrors "github.com/sei-protocol/sei-chain/sei-cosmos/types/errors"
	evmtypes "github.com/sei-protocol/sei-chain/x/evm/types"
	"github.com/stretchr/testify/require"
)

// failedTxTracers are the tracer configurations a block transaction that fails before
// execution is traced with.
var failedTxTracers = map[string]map[string]interface{}{
	"structLogger":            {},
	"callTracer":              {"tracer": "callTracer"},
	"flatCallTracer":          {"tracer": "flatCallTracer"},
	"prestateTracer":          {"tracer": "prestateTracer"},
	"prestateTracer diffMode": {"tracer": "prestateTracer", "tracerConfig": map[string]interface{}{"diffMode": true}},
	"4byteTracer":             {"tracer": "4byteTracer"},
	"noopTracer":              {"tracer": "noopTracer"},
	"muxTracer": {"tracer": "muxTracer", "tracerConfig": map[string]interface{}{
		"callTracer":     map[string]interface{}{},
		"prestateTracer": map[string]interface{}{"diffMode": true},
		"4byteTracer":    map[string]interface{}{},
	}},
}

// jsTracer is a JS tracer configuration that reports the top-level call of a
// transaction, with the nonce and balance of its sender after it.
var jsTracer = map[string]interface{}{
	"tracer": `{result: function(ctx, db) { return {type: ctx.type, error: ctx.error, gasUsed: ctx.gasUsed, nonce: db.getNonce(ctx.from), balance: db.getBalance(ctx.from).toString()}; }, fault: function() {}}`,
}

// failingJSTracer is a JS tracer configuration that fails to return the result of a
// transaction that failed, and reports the nonce and balance of the sender after any
// other transaction.
var failingJSTracer = map[string]interface{}{
	"tracer": `{result: function(ctx, db) { if (ctx.error) { throw new Error('no result'); } return {nonce: db.getNonce(ctx.from), balance: db.getBalance(ctx.from).toString()}; }, fault: function() {}}`,
}

// firstTxFailingJSTracer is a JS tracer configuration that fails to return the result
// of the first transaction of a block, and reports the nonce and balance of the sender
// after any other transaction.
var firstTxFailingJSTracer = map[string]interface{}{
	"tracer": `{result: function(ctx, db) { if (ctx.txIndex == 0) { throw new Error('no result'); } return {nonce: db.getNonce(ctx.from), balance: db.getBalance(ctx.from).toString()}; }, fault: function() {}}`,
}

// feeCheckingTracerAnteHandler has the tracer's ante handler repeat the check of the fee cap
// against the base fee, after it associated the sender.
func feeCheckingTracerAnteHandler(_ sdk.Context, a *app.App) {
	anteHandler := a.TracerAnteHandler
	a.TracerAnteHandler = func(ctx sdk.Context, tx sdk.Tx) (sdk.Context, error) {
		newCtx, err := anteHandler(ctx, tx)
		if err != nil {
			return newCtx, err
		}
		ethTx, _ := evmtypes.MustGetEVMTransactionMessage(tx).AsTransaction()
		if ethTx.GasFeeCap().Cmp(a.EvmKeeper.GetNextBaseFeePerGas(ctx).TruncateInt().BigInt()) < 0 {
			return ctx, sdkerrors.ErrInsufficientFee
		}
		return newCtx, nil
	}
}

// TestTraceTxFailingBeforeExecution traces a block whose first transaction fails before
// execution, followed by a transaction of the same sender. The chain keeps the failed
// transaction with its sender's nonce bumped, so every tracer has to report it as a
// failed transaction and trace the next one on top of the bumped nonce.
func TestTraceTxFailingBeforeExecution(t *testing.T) {
	sender := getAddrWithMnemonic(mnemonic1)
	recipient := common.HexToAddress("0x00000000000000000000000000000000000a0001")
	for _, tc := range []struct {
		name         string
		failed       *ethtypes.DynamicFeeTx
		initializers []func(sdk.Context, *app.App)
		txErr        string
		gasUsed      uint64
	}{
		{
			// Fails in the ante handler, which charges nothing.
			name:   "fee cap below base fee",
			failed: &ethtypes.DynamicFeeTx{Nonce: 0, GasFeeCap: big.NewInt(999999999), Gas: 21000, To: &recipient, Value: big.NewInt(2000), ChainID: chainId},
			txErr:  "max fee per gas less than block base fee",
		},
		{
			// Fails in the ante handler as well, and the tracer's ante handler repeats the
			// check, so that the replay does not reach the state transition.
			name:         "fee cap below base fee, checked by the tracer ante handler",
			failed:       &ethtypes.DynamicFeeTx{Nonce: 0, GasFeeCap: big.NewInt(999999999), Gas: 21000, To: &recipient, Value: big.NewInt(2000), ChainID: chainId},
			initializers: []func(sdk.Context, *app.App){feeCheckingTracerAnteHandler},
			txErr:        "insufficient fee",
		},
		{
			// Fails after the ante handler charged the gas limit: 100 non-zero bytes of
			// calldata cost 22600 gas of intrinsic gas, but 25000 gas of EIP-7623 floor.
			name:    "gas limit below floor data gas",
			failed:  &ethtypes.DynamicFeeTx{Nonce: 0, GasFeeCap: big.NewInt(1000000000), Gas: 22600, To: &recipient, Value: big.NewInt(2000), Data: bytes.Repeat([]byte{1}, 100), ChainID: chainId},
			txErr:   "insufficient gas for floor data gas cost: have 22600, want 25000",
			gasUsed: 22600,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			next := &ethtypes.DynamicFeeTx{Nonce: 1, GasFeeCap: big.NewInt(1000000000), Gas: 21000, To: &recipient, Value: big.NewInt(2000), ChainID: chainId}
			failedTx := signTxWithMnemonic(tc.failed, mnemonic1)
			nextTx := signTxWithMnemonic(next, mnemonic1)
			blocks := [][][]byte{{encodeEvmTx(tc.failed, failedTx), encodeEvmTx(next, nextTx)}}
			initializers := append([]func(sdk.Context, *app.App){mnemonicInitializer(mnemonic1)}, tc.initializers...)
			SetupTestServer(t, blocks, initializers...).Run(func(port int) {
				receipt := sendRequestWithNamespace("eth", port, "getTransactionReceipt", failedTx.Hash().Hex())["result"].(map[string]interface{})
				require.Equal(t, "0x0", receipt["status"])
				require.Equal(t, hexutil.Uint64(tc.gasUsed).String(), receipt["gasUsed"])
				nextReceipt := sendRequestWithNamespace("eth", port, "getTransactionReceipt", nextTx.Hash().Hex())["result"].(map[string]interface{})
				require.Equal(t, "0x1", nextReceipt["status"])
				require.Equal(t, "0x2", sendRequestWithNamespace("eth", port, "getTransactionCount", sender.Hex(), "0x2")["result"])

				for name, config := range failedTxTracers {
					requireBlockTraceMatchesTxTraces(t, port, name, config, failedTx, nextTx)
				}

				trace := func(config map[string]interface{}) map[string]interface{} {
					return sendRequestWithNamespace("debug", port, "traceTransaction", failedTx.Hash().Hex(), config)["result"].(map[string]interface{})
				}
				structLog := trace(failedTxTracers["structLogger"])
				require.Equal(t, true, structLog["failed"])
				require.Equal(t, float64(tc.gasUsed), structLog["gas"])
				call := trace(failedTxTracers["callTracer"])
				require.Equal(t, hexutil.Uint64(tc.gasUsed).String(), call["gasUsed"])
				require.Contains(t, call["error"], tc.txErr)

				// The diff matches what the chain did to the sender: the nonce is bumped,
				// and the balance drops by the gas the receipt charges.
				diff := trace(failedTxTracers["prestateTracer diffMode"])
				senderKey := strings.ToLower(sender.Hex())
				pre := diff["pre"].(map[string]interface{})[senderKey].(map[string]interface{})
				post := diff["post"].(map[string]interface{})[senderKey].(map[string]interface{})
				require.Nil(t, pre["nonce"])
				require.Equal(t, float64(1), post["nonce"])
				price, err := hexutil.DecodeBig(receipt["effectiveGasPrice"].(string))
				require.NoError(t, err)
				charged := new(big.Int).Mul(new(big.Int).SetUint64(tc.gasUsed), price)
				if charged.Sign() == 0 {
					require.Nil(t, post["balance"])
				} else {
					preBalance, err := hexutil.DecodeBig(pre["balance"].(string))
					require.NoError(t, err)
					postBalance, err := hexutil.DecodeBig(post["balance"].(string))
					require.NoError(t, err)
					require.Equal(t, charged, new(big.Int).Sub(preBalance, postBalance))
				}
			})

			parallelized := func(cfg *evmrpcconfig.Config) { cfg.EnableParallelizedBlockTrace = true }
			SetupTestServerWithConfig(t, parallelized, blocks, initializers...).Run(func(port int) {
				requireBlockTraceMatchesTxTraces(t, port, "parallelized structLogger", failedTxTracers["structLogger"], failedTx, nextTx)
			})

			allowJS := func(cfg *evmrpcconfig.Config) { cfg.TraceAllowJSTracers = true }
			SetupTestServerWithConfig(t, allowJS, blocks, initializers...).Run(func(port int) {
				requireBlockTraceMatchesTxTraces(t, port, "js", jsTracer, failedTx, nextTx)

				// The failed transaction keeps its nonce bump when its result fails.
				res := sendRequestWithNamespace("debug", port, "traceBlockByNumber", "0x2", failingJSTracer)
				require.Nil(t, res["error"])
				results := res["result"].([]interface{})
				require.Len(t, results, 2)
				require.Contains(t, results[0].(map[string]interface{})["error"], "no result")
				nextResult := results[1].(map[string]interface{})
				require.Nil(t, nextResult["error"])
				single := sendRequestWithNamespace("debug", port, "traceTransaction", nextTx.Hash().Hex(), failingJSTracer)
				require.Equal(t, single["result"], nextResult["result"])
			})
		})
	}
}

// unassociatedMnemonic is the mnemonic of an account whose EVM address is not associated
// with its Sei address.
var unassociatedMnemonic = "test test test test test test test test test test test junk"

// balanceReaderAddr holds code that stores the balance of the account of
// unassociatedMnemonic.
var balanceReaderAddr = common.HexToAddress("0x00000000000000000000000000000000000b0001")

// unassociatedInitializer funds the account of mnemonic at both of its Sei addresses and
// leaves its EVM address unassociated: at the one derived from its public key, and at
// the one cast from its EVM address, whose funds associating the account moves to the
// former. It deploys code at balanceReaderAddr that stores the balance of the account.
func unassociatedInitializer(mnemonic string) func(ctx sdk.Context, a *app.App) {
	return func(ctx sdk.Context, a *app.App) {
		evmAddr := getAddrWithMnemonic(mnemonic)
		fundSeiAddr(ctx, a, getSeiAddrWithMnemonic(mnemonic))
		fundSeiAddr(ctx, a, sdk.AccAddress(evmAddr[:]))
		// PUSH20 evmAddr BALANCE PUSH1 0 SSTORE STOP
		code := append(append([]byte{0x73}, evmAddr.Bytes()...), 0x31, 0x60, 0x00, 0x55, 0x00)
		a.EvmKeeper.SetCode(ctx, balanceReaderAddr, code)
	}
}

// TestTraceFailedFeeCheckOfUnassociatedSender traces a block whose first transaction, the
// first of a sender whose EVM address is not associated, fails its fee check, and whose
// next transaction reads the balance of that sender. The ante handler associates the
// sender before it checks the fee, which moves the funds of its cast address to its Sei
// address, but the chain discards the association along with the failed fee check and
// only bumps the nonce. So does every trace: the failed transaction leaves the balance of
// its sender as it was, and the next transaction reads the balance of the unassociated
// sender.
func TestTraceFailedFeeCheckOfUnassociatedSender(t *testing.T) {
	for name, feeCap := range map[string]*big.Int{
		"fee cap below base fee": big.NewInt(999999999),
		"no fee":                 new(big.Int),
	} {
		t.Run(name, func(t *testing.T) { testTraceFailedFeeCheckOfUnassociatedSender(t, feeCap) })
	}
}

func testTraceFailedFeeCheckOfUnassociatedSender(t *testing.T, feeCap *big.Int) {
	sender := getAddrWithMnemonic(unassociatedMnemonic)
	recipient := common.HexToAddress("0x00000000000000000000000000000000000a0001")
	failed := &ethtypes.DynamicFeeTx{Nonce: 0, GasFeeCap: feeCap, Gas: 21000, To: &recipient, Value: big.NewInt(2000), ChainID: chainId}
	read := &ethtypes.DynamicFeeTx{Nonce: 0, GasFeeCap: big.NewInt(1000000000), Gas: 100000, To: &balanceReaderAddr, ChainID: chainId}
	failedTx := signTxWithMnemonic(failed, unassociatedMnemonic)
	readTx := signTxWithMnemonic(read, mnemonic1)
	blocks := [][][]byte{{encodeEvmTx(failed, failedTx), encodeEvmTx(read, readTx)}}
	initializers := []func(sdk.Context, *app.App){mnemonicInitializer(mnemonic1), unassociatedInitializer(unassociatedMnemonic)}

	SetupTestServer(t, blocks, initializers...).Run(func(port int) {
		receipt := sendRequestWithNamespace("eth", port, "getTransactionReceipt", failedTx.Hash().Hex())["result"].(map[string]interface{})
		require.Equal(t, "0x0", receipt["status"])
		require.Equal(t, "0x0", receipt["gasUsed"])
		readReceipt := sendRequestWithNamespace("eth", port, "getTransactionReceipt", readTx.Hash().Hex())["result"].(map[string]interface{})
		require.Equal(t, "0x1", readReceipt["status"])

		// The next transaction read the balance the sender had before the block.
		balance := sendRequestWithNamespace("eth", port, "getBalance", sender.Hex(), "0x1")["result"].(string)
		stored := sendRequestWithNamespace("eth", port, "getStorageAt", balanceReaderAddr.Hex(), "0x0", "0x2")["result"].(string)
		require.Equal(t, hexutil.MustDecodeBig(balance), new(big.Int).SetBytes(common.FromHex(stored)))

		for name, config := range failedTxTracers {
			requireBlockTraceMatchesTxTraces(t, port, name, config, failedTx, readTx)
		}

		config := failedTxTracers["prestateTracer diffMode"]
		diff := sendRequestWithNamespace("debug", port, "traceTransaction", failedTx.Hash().Hex(), config)["result"].(map[string]interface{})
		senderKey := strings.ToLower(sender.Hex())
		pre := diff["pre"].(map[string]interface{})[senderKey].(map[string]interface{})
		post := diff["post"].(map[string]interface{})[senderKey].(map[string]interface{})
		require.Equal(t, balance, pre["balance"])
		require.Nil(t, post["balance"])
		require.Equal(t, float64(1), post["nonce"])
		profile := sendRequestWithNamespace("debug", port, "traceTransactionProfile", failedTx.Hash().Hex(), config)["result"].(map[string]interface{})
		require.Equal(t, diff, profile["trace"])
	})

	parallelized := func(cfg *evmrpcconfig.Config) { cfg.EnableParallelizedBlockTrace = true }
	SetupTestServerWithConfig(t, parallelized, blocks, initializers...).Run(func(port int) {
		requireBlockTraceMatchesTxTraces(t, port, "parallelized structLogger", failedTxTracers["structLogger"], failedTx, readTx)
	})
}

// TestTraceBlockTxResultFails traces a block of two transactions of one sender with a
// tracer that fails to return the result of the first. The chain executed the first
// transaction, so the second has to be traced on top of it.
func TestTraceBlockTxResultFails(t *testing.T) {
	recipient := common.HexToAddress("0x00000000000000000000000000000000000a0001")
	first := &ethtypes.DynamicFeeTx{Nonce: 0, GasFeeCap: big.NewInt(1000000000), Gas: 21000, To: &recipient, Value: big.NewInt(2000), ChainID: chainId}
	next := &ethtypes.DynamicFeeTx{Nonce: 1, GasFeeCap: big.NewInt(1000000000), Gas: 21000, To: &recipient, Value: big.NewInt(2000), ChainID: chainId}
	firstTx := signTxWithMnemonic(first, mnemonic1)
	nextTx := signTxWithMnemonic(next, mnemonic1)
	blocks := [][][]byte{{encodeEvmTx(first, firstTx), encodeEvmTx(next, nextTx)}}
	allowJS := func(cfg *evmrpcconfig.Config) { cfg.TraceAllowJSTracers = true }
	SetupTestServerWithConfig(t, allowJS, blocks, mnemonicInitializer(mnemonic1)).Run(func(port int) {
		for _, tx := range []*ethtypes.Transaction{firstTx, nextTx} {
			receipt := sendRequestWithNamespace("eth", port, "getTransactionReceipt", tx.Hash().Hex())["result"].(map[string]interface{})
			require.Equal(t, "0x1", receipt["status"])
		}

		res := sendRequestWithNamespace("debug", port, "traceBlockByNumber", "0x2", firstTxFailingJSTracer)
		require.Nil(t, res["error"])
		results := res["result"].([]interface{})
		require.Len(t, results, 2)
		require.Contains(t, results[0].(map[string]interface{})["error"], "no result")
		nextResult := results[1].(map[string]interface{})
		require.Nil(t, nextResult["error"])
		single := sendRequestWithNamespace("debug", port, "traceTransaction", nextTx.Hash().Hex(), firstTxFailingJSTracer)
		require.Nil(t, single["error"])
		require.Equal(t, single["result"], nextResult["result"])
	})
}

// requireBlockTraceMatchesTxTraces requires the trace of block 2, which holds txs, to
// trace every transaction without error and as tracing it alone does.
func requireBlockTraceMatchesTxTraces(t *testing.T, port int, name string, config map[string]interface{}, txs ...*ethtypes.Transaction) {
	t.Helper()
	res := sendRequestWithNamespace("debug", port, "traceBlockByNumber", "0x2", config)
	require.Nil(t, res["error"], name)
	results := res["result"].([]interface{})
	require.Len(t, results, len(txs), name)
	for i, tx := range txs {
		blockResult := results[i].(map[string]interface{})
		require.Equal(t, tx.Hash().Hex(), blockResult["txHash"], name)
		require.Nil(t, blockResult["error"], "%s: transaction %d", name, i)
		single := sendRequestWithNamespace("debug", port, "traceTransaction", tx.Hash().Hex(), config)
		require.Nil(t, single["error"], "%s: transaction %d", name, i)
		require.Equal(t, single["result"], blockResult["result"], "%s: transaction %d", name, i)
	}
}
