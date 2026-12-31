package tests

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"math"
	"math/big"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ethereum/go-ethereum/common"
	ethtypes "github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/ethereum/go-ethereum/eth/tracers"
	"github.com/ethereum/go-ethereum/rpc"
	"github.com/prometheus/client_golang/prometheus"
	dto "github.com/prometheus/client_model/go"
	"github.com/stretchr/testify/require"

	"github.com/sei-protocol/sei-chain/app"
	"github.com/sei-protocol/sei-chain/evmrpc"
	evmrpcconfig "github.com/sei-protocol/sei-chain/evmrpc/config"
	"github.com/sei-protocol/sei-chain/sei-cosmos/client"
	sdk "github.com/sei-protocol/sei-chain/sei-cosmos/types"
	authtypes "github.com/sei-protocol/sei-chain/sei-cosmos/x/auth/types"
	banktypes "github.com/sei-protocol/sei-chain/sei-cosmos/x/bank/types"
	stakingtypes "github.com/sei-protocol/sei-chain/sei-cosmos/x/staking/types"
	abci "github.com/sei-protocol/sei-chain/sei-tendermint/abci/types"
	"github.com/sei-protocol/sei-chain/sei-tendermint/rpc/coretypes"
	"github.com/sei-protocol/sei-chain/x/evm/keeper"
	evmtypes "github.com/sei-protocol/sei-chain/x/evm/types"
)

// replayCheckCounts is what the replay check has counted, as a node exports it.
type replayCheckCounts struct {
	checked    float64
	mismatched map[string]float64 // by kind
	skipped    map[string]float64 // by reason
	timed      uint64
}

func readReplayCheckCounts(t testing.TB) replayCheckCounts {
	t.Helper()
	// Every app of this binary registers an exporter, so gathering reports duplicates of what they share.
	families, _ := prometheus.DefaultGatherer.Gather()
	require.NotEmpty(t, families)
	counts := replayCheckCounts{mismatched: map[string]float64{}, skipped: map[string]float64{}}
	labels := func(m *dto.Metric) map[string]string {
		found := map[string]string{}
		for _, label := range m.GetLabel() {
			if name := label.GetName(); name != "chain_id" && !strings.HasPrefix(name, "otel_scope_") {
				found[name] = label.GetValue()
			}
		}
		return found
	}
	for _, family := range families {
		for _, m := range family.GetMetric() {
			switch family.GetName() {
			case "sei_chain_evmrpc_trace_replay_check_blocks_total":
				require.Empty(t, labels(m))
				counts.checked = m.GetCounter().GetValue()
			case "sei_chain_evmrpc_trace_replay_check_mismatched_blocks_total":
				require.Len(t, labels(m), 1)
				counts.mismatched[labels(m)["kind"]] = m.GetCounter().GetValue()
			case "sei_chain_evmrpc_trace_replay_check_skipped_blocks_total":
				require.Len(t, labels(m), 1)
				counts.skipped[labels(m)["reason"]] = m.GetCounter().GetValue()
			case "sei_chain_evmrpc_trace_replay_check_seconds":
				require.Empty(t, labels(m))
				counts.timed = m.GetHistogram().GetSampleCount()
			}
		}
	}
	return counts
}

// replayCheckOutcome is what one checked trace counted.
type replayCheckOutcome struct {
	checked    bool
	mismatched []string
	skipped    []string
}

var quiet = replayCheckOutcome{checked: true}

func skippedFor(reason string) replayCheckOutcome {
	return replayCheckOutcome{skipped: []string{reason}}
}

// outcomeSince returns what a single trace added to before.
func outcomeSince(t testing.TB, before replayCheckCounts) replayCheckOutcome {
	t.Helper()
	after := readReplayCheckCounts(t)
	require.Equal(t, before.timed+1, after.timed)
	added := func(before, after map[string]float64) (labels []string) {
		for _, label := range slices.Sorted(maps.Keys(after)) {
			if n := after[label] - before[label]; n != 0 {
				require.EqualValues(t, 1, n, label)
				labels = append(labels, label)
			}
		}
		return labels
	}
	return replayCheckOutcome{
		checked:    after.checked != before.checked,
		mismatched: added(before.mismatched, after.mismatched),
		skipped:    added(before.skipped, after.skipped),
	}
}

// checkSetup is how to trace the blocks of a chain. Fields left out are the chain's own.
type checkSetup struct {
	executor    evmrpc.TxExecutor
	ctxProvider func(int64) sdk.Context
	client      client.LocalClient
	configure   func(*evmrpcconfig.Config)
	// reset is called before each trace.
	reset func()
}

// newTracingAPI returns an API that traces ts's blocks in process, checking them if check is set.
func newTracingAPI(ts TestServer, check bool, setup checkSetup) *evmrpc.DebugAPI {
	a := ts.app
	if setup.executor == nil {
		setup.executor = a
	}
	if setup.ctxProvider == nil {
		setup.ctxProvider = ts.ctxProvider
	}
	if setup.client == nil {
		setup.client = ts.mockClient
	}
	cfg := evmrpcconfig.DefaultConfig
	cfg.TraceReplayCheckEnabled = check
	if setup.configure != nil {
		setup.configure(&cfg)
	}
	return evmrpc.NewDebugAPI(
		setup.client, &a.EvmKeeper, a.BeginBlockKeepers, setup.ctxProvider,
		func(int64) client.TxConfig { return a.GetTxConfig() },
		&evmrpc.SimulateConfig{GasCap: cfg.SimulationGasLimit, EVMTimeout: cfg.SimulationEVMTimeout},
		setup.executor, evmrpc.ConnectionTypeHTTP, cfg, evmrpc.NewBlockCache(3000), &sync.Mutex{},
		evmrpc.NewWatermarkManager(setup.client, setup.ctxProvider, a.GetStateStore(), a.EvmKeeper.ReceiptStore()),
	)
}

// checkedTrace traces the block at height with setup and returns what the check counted. It fails the
// test if the caller gets anything else than without the check.
func checkedTrace(t *testing.T, ts TestServer, height int64, config map[string]any, setup checkSetup) replayCheckOutcome {
	t.Helper()
	trace := func(check bool) string {
		if setup.reset != nil {
			setup.reset()
		}
		result, err := newTracingAPI(ts, check, setup).TraceBlockByNumber(context.Background(), rpc.BlockNumber(height), traceConfig(t, config))
		require.NoError(t, err)
		raw, err := json.Marshal(result)
		require.NoError(t, err)
		return string(raw)
	}
	before := readReplayCheckCounts(t)
	unchecked := trace(false)
	require.Equal(t, before, readReplayCheckCounts(t), "a trace was checked although the check is off")
	checked := trace(true)
	outcome := outcomeSince(t, before)
	require.Equal(t, unchecked, checked)
	return outcome
}

func traceConfig(t *testing.T, fields map[string]any) *tracers.TraceConfig {
	t.Helper()
	raw, err := json.Marshal(fields)
	require.NoError(t, err)
	config := &tracers.TraceConfig{}
	require.NoError(t, json.Unmarshal(raw, config))
	return config
}

var callTracer = map[string]any{"tracer": "callTracer"}

// hookedExecutor executes blocks as the app does, and calls the hooks of a transaction around it.
type hookedExecutor struct {
	evmrpc.TxExecutor
	before, after map[string]func(sdk.Context)
}

func (e hookedExecutor) DeliverTxWithResult(ctx sdk.Context, tx []byte, typedTx sdk.Tx) *abci.ExecTxResult {
	if hook, ok := e.before[string(tx)]; ok {
		hook(ctx)
	}
	res := e.TxExecutor.DeliverTxWithResult(ctx, tx, typedTx)
	if hook, ok := e.after[string(tx)]; ok {
		hook(ctx)
	}
	return res
}

func executorWithHookBefore(ts TestServer, tx []byte, hook func(sdk.Context)) evmrpc.TxExecutor {
	return hookedExecutor{TxExecutor: ts.app, before: map[string]func(sdk.Context){string(tx): hook}}
}

var (
	checkFactoryAddr  = common.HexToAddress("0x00000000000000000000000000000000000d0001")
	checkBrancherAddr = common.HexToAddress("0x00000000000000000000000000000000000d0002")
	checkReaderAddr   = common.HexToAddress("0x00000000000000000000000000000000000d0003")
	checkLoggerAddr   = common.HexToAddress("0x00000000000000000000000000000000000d0004")
	checkChildAddr    = crypto.CreateAddress(checkFactoryAddr, 0)
	checkPayeeBase    = common.HexToAddress("0x00000000000000000000000000000000000c0000")
	checkSlotPayees   = common.HexToAddress("0x00000000000000000000000000000000000c1000")
)

// checkContracts deploys contracts whose effects depend on state.
func checkContracts(t *testing.T) func(sdk.Context, *app.App) {
	oneSei := "670de0b6b3a7640000"
	// Pays 1 SEI to checkPayeeBase if checkChildAddr has code and to the next address if it does not.
	payByCode := common.FromHex("5f5f5f5f" + oneSei + "73" + checkChildAddr.Hex()[2:] + "3b1573" + checkPayeeBase.Hex()[2:] + "015af100")
	// Pays 1 SEI to checkSlotPayees plus the value of slot 0.
	payBySlot := common.FromHex("5f5f5f5f" + oneSei + "5f5473" + checkSlotPayees.Hex()[2:] + "015af100")
	// Copies slot 0 to slot 5 and emits it as the topic of a log.
	logSlot := common.FromHex("60055f54555f545f5fa100")
	return func(ctx sdk.Context, a *app.App) {
		a.EvmKeeper.SetCode(ctx, checkFactoryAddr, createAndSelfDestructFactoryCode())
		a.EvmKeeper.SetCode(ctx, checkBrancherAddr, payByCode)
		a.EvmKeeper.SetCode(ctx, checkReaderAddr, payBySlot)
		a.EvmKeeper.SetCode(ctx, checkLoggerAddr, logSlot)
		a.EvmKeeper.SetState(ctx, checkReaderAddr, common.Hash{}, common.BigToHash(common.Big1))
		a.EvmKeeper.SetState(ctx, checkLoggerAddr, common.Hash{}, common.BigToHash(common.Big1))
		fundAddr(t, ctx, a, checkBrancherAddr, 10_000_000)
		fundAddr(t, ctx, a, checkReaderAddr, 10_000_000)
	}
}

// fundAddr gives the EVM address addr usei.
func fundAddr(t testing.TB, ctx sdk.Context, a *app.App, addr common.Address, usei int64) {
	amt := sdk.NewCoins(sdk.NewCoin("usei", sdk.NewInt(usei)))
	require.NoError(t, a.BankKeeper.MintCoins(ctx, evmtypes.ModuleName, amt))
	require.NoError(t, a.BankKeeper.SendCoinsFromModuleToAccount(ctx, evmtypes.ModuleName, a.EvmKeeper.GetSeiAddressOrDefault(ctx, addr), amt))
}

// maturingUnbonding makes the block after the genesis block return usei to delegator from its stake.
func maturingUnbonding(t *testing.T, delegator sdk.AccAddress, usei int64) func(sdk.Context, *app.App) {
	return func(ctx sdk.Context, a *app.App) {
		amt := sdk.NewCoins(sdk.NewCoin("usei", sdk.NewInt(usei)))
		require.NoError(t, a.BankKeeper.MintCoins(ctx, evmtypes.ModuleName, amt))
		require.NoError(t, a.BankKeeper.SendCoinsFromModuleToModule(ctx, evmtypes.ModuleName, stakingtypes.NotBondedPoolName, amt))
		ubd := stakingtypes.NewUnbondingDelegation(delegator, sdk.ValAddress(delegator), 1, ctx.BlockTime().Add(time.Nanosecond), sdk.NewInt(usei))
		a.StakingKeeper.SetUnbondingDelegation(ctx, ubd)
		a.StakingKeeper.InsertUBDQueue(ctx, ubd, ubd.Entries[0].CompletionTime)
	}
}

// withoutTransferLogs keeps the EVM on the rules that precede v6.9, under which a native transfer leaves
// no log in the receipt.
func withoutTransferLogs(ctx sdk.Context, a *app.App) {
	a.EvmKeeper.SetEVMForkActivationTime(ctx, evmtypes.EVMForkSeiAmsterdam, math.MaxInt64)
}

// encodedBlock signs txs with mnemonic.
func encodedBlock(mnemonic string, txs ...ethtypes.TxData) [][]byte {
	block := make([][]byte, 0, len(txs))
	for _, tx := range txs {
		block = append(block, encodeEvmTx(tx, signTxWithMnemonic(tx, mnemonic)))
	}
	return block
}

func valueTx(nonce uint64, to common.Address, wei *big.Int) *ethtypes.DynamicFeeTx {
	return &ethtypes.DynamicFeeTx{Nonce: nonce, GasFeeCap: big.NewInt(1000000000), GasTipCap: big.NewInt(1), Gas: 200000, To: &to, Value: wei, ChainID: chainId}
}

// everythingBlocks returns blocks that move funds through value transfers, fees, contract creations,
// self-destructs, precompiles, pointers and Cosmos messages, and what the genesis block needs for them.
func everythingBlocks(t *testing.T) ([][][]byte, []func(sdk.Context, *app.App)) {
	t.Helper()
	holder := getSeiAddrWithMnemonic(mnemonic1)
	pointer := crypto.CreateAddress(mnemonic1Addr, 0)
	oneAndAHalfUsei := big.NewInt(1_500_000_000_001)
	send := func(usei int64, seq uint64) []byte {
		return signAndEncodeCosmosTx(&banktypes.MsgSend{
			FromAddress: holder.String(), ToAddress: getSeiAddrWithMnemonic(behaviorMnemonic).String(),
			Amount: sdk.NewCoins(sdk.NewCoin("usei", sdk.NewInt(usei))),
		}, mnemonic1, mnemonic1AcctNum, seq)
	}
	block := slices.Concat(
		[][]byte{send(5_000_000, 0)},
		encodedBlock(mnemonic1, deployNativePointer(t, 0, "ufoo"), transferThroughPointer(t, 1, pointer)),
		encodedBlock(behaviorMnemonic, valueTx(0, behaviorRecipient, oneAndAHalfUsei)), // first transaction of an unassociated account
		encodedBlock(mnemonic1,
			valueTx(2, checkFactoryAddr, common.Big0), valueTx(3, checkBrancherAddr, common.Big0),
			sendInsufficientFunds(4), valueTx(5, replayRevertAddr, oneAndAHalfUsei)),
		[][]byte{send(1_000_000_000_000, 1)}, // more than the account has
		encodedBlock(mnemonic1, valueTx(6, behaviorAddr, oneAndAHalfUsei)),
		encodedBlock(behaviorMnemonic, valueTx(1, mnemonic1Addr, big.NewInt(7)), valueTx(2, behaviorRecipient, common.Big1)),
	)
	// The start of this block pays out the fees of the previous one from the account its first transaction pays.
	feeCollector := common.BytesToAddress(authtypes.NewModuleAddress(authtypes.FeeCollectorName))
	pay, branch := valueTx(7, feeCollector, big.NewInt(3_000_000_000_000)), valueTx(8, checkBrancherAddr, common.Big0)
	pay.GasFeeCap, branch.GasFeeCap = big.NewInt(100_000_000_000), big.NewInt(100_000_000_000) // the base fee has risen
	next := encodedBlock(mnemonic1, pay, branch)
	return [][][]byte{block, next}, []func(sdk.Context, *app.App){
		mnemonicInitializer(mnemonic1), replayInitializer, checkContracts(t), nativePointerInitializer(t, "ufoo", pointer, holder),
	}
}

func gigaExecutor(enabled bool) func(sdk.Context, *app.App) {
	return func(_ sdk.Context, a *app.App) { a.GigaExecutorEnabled = enabled }
}

// TestReplayCheckIsQuietOnFaithfulReplays ensures the check reports nothing for blocks that move funds in
// every way a block can, whichever tracer they are traced with, and leaves their traces as they are.
func TestReplayCheckIsQuietOnFaithfulReplays(t *testing.T) {
	for _, giga := range []bool{true, false} {
		blocks, initializers := everythingBlocks(t)
		// The block traced last is the latest one, whose state was just written.
		ts := SetupTestServer(t, blocks, append(initializers, gigaExecutor(giga))...)
		var succeeded int
		for _, res := range ts.mockClient.txResults[1] {
			if res.Code == 0 {
				succeeded++
			}
		}
		require.GreaterOrEqual(t, succeeded, 9)
		ts.RequireTxSucceeded(t, 3, 0)
		ts.RequireTxSucceeded(t, 3, 1)
		for name, config := range failedTxTracers {
			for height := int64(2); height <= 3; height++ {
				require.Equal(t, quiet, checkedTrace(t, ts, height, config, checkSetup{}), "giga=%v height=%d %s", giga, height, name)
			}
		}
	}
}

// TestReplayCheckIsQuietOnTokenBlocks ensures the check reports nothing for ERC-20 and CW-20 transfers,
// whose stored receipts gain logs outside the EVM.
func TestReplayCheckIsQuietOnTokenBlocks(t *testing.T) {
	const cw20 = "sei14hj2tavq8fpesdwxxcu44rty3hh90vhujrvcmstl4zr3txmfvw9sh9m79m"
	for _, giga := range []bool{true, false} {
		toTester := signAndEncodeCosmosTx(transferCW20MsgTo(mnemonic1, cw20, mixedLogTesterAddr.Bytes()), mnemonic1, 9, 0)
		block := append(
			encodedBlock(mnemonic1, mixedLogTesterTransfer(0, mnemonic1Addr), depositErc20(1), sendErc20(2)),
			signAndEncodeCosmosTx(transferCW20Msg(mnemonic1, cw20), mnemonic1, 9, 1))
		ts := SetupTestServer(t, [][][]byte{{toTester}, block}, mixedLogTesterInitializer(), erc20Initializer(),
			mnemonicInitializer(mnemonic1), cw20Initializer(mnemonic1), gigaExecutor(giga))
		for height, results := range ts.mockClient.txResults {
			for i, res := range results {
				require.Zero(t, res.Code, "giga=%v height=%d tx %d: %s", giga, height+1, i, res.Log)
			}
		}
		for height := int64(2); height <= 3; height++ {
			require.Equal(t, quiet, checkedTrace(t, ts, height, callTracer, checkSetup{}), "giga=%v height=%d", giga, height)
		}
	}
}

// TestReplayCheckIsQuietOnFailedTransactions ensures the check reports nothing for blocks with
// transactions that failed before the EVM ran them or that the block holds twice.
func TestReplayCheckIsQuietOnFailedTransactions(t *testing.T) {
	recipient := checkPayeeBase
	lowFeeCap := &ethtypes.DynamicFeeTx{GasFeeCap: big.NewInt(999999999), Gas: 21000, To: &recipient, Value: big.NewInt(2000), ChainID: chainId}
	noFee := &ethtypes.DynamicFeeTx{GasFeeCap: new(big.Int), Gas: 21000, To: &recipient, Value: big.NewInt(2000), ChainID: chainId}
	readBalance := encodedBlock(mnemonic1, valueTx(0, balanceReaderAddr, common.Big0))
	first := valueTx(0, recipient, big.NewInt(2000))
	for name, block := range map[string][][]byte{
		"fee cap below base fee": encodedBlock(mnemonic1, lowFeeCap, valueTx(1, recipient, common.Big1)),
		"creation with fee cap below base fee": encodedBlock(mnemonic1,
			&ethtypes.DynamicFeeTx{GasFeeCap: big.NewInt(999999999), Gas: 100000, Value: big.NewInt(2000), Data: []byte{0}, ChainID: chainId},
			valueTx(1, recipient, common.Big1)),
		"value above balance": encodedBlock(mnemonic1,
			valueTx(0, recipient, new(big.Int).Exp(big.NewInt(10), big.NewInt(40), nil)), valueTx(1, recipient, common.Big1)),
		"gas limit below floor data gas": encodedBlock(mnemonic1,
			&ethtypes.DynamicFeeTx{GasFeeCap: big.NewInt(1000000000), Gas: 22600, To: &recipient, Value: big.NewInt(2000), Data: slices.Repeat([]byte{1}, 100), ChainID: chainId},
			valueTx(1, recipient, common.Big1)),
		"fee cap below base fee, unassociated sender": append(encodedBlock(unassociatedMnemonic, lowFeeCap), readBalance...),
		"no fee, unassociated sender":                 append(encodedBlock(unassociatedMnemonic, noFee), readBalance...),
		"same transaction twice":                      encodedBlock(mnemonic1, first, first),
	} {
		t.Run(name, func(t *testing.T) {
			ts := SetupTestServer(t, [][][]byte{block}, mnemonicInitializer(mnemonic1), unassociatedInitializer(unassociatedMnemonic))
			for tracer, config := range failedTxTracers {
				require.Equal(t, quiet, checkedTrace(t, ts, 2, config, checkSetup{}), tracer)
			}
		})
	}
}

// TestReplayCheckOnDiscardedExecution ensures the check reports a replay that discards a transaction
// only if the chain kept it.
func TestReplayCheckOnDiscardedExecution(t *testing.T) {
	transfer := valueTx(0, behaviorRecipient, big.NewInt(2000))
	tx := signTxWithMnemonic(transfer, mnemonic1)
	bz := encodeEvmTx(transfer, tx)

	kept := SetupTestServer(t, [][][]byte{{bz}}, mnemonicInitializer(mnemonic1))
	kept.RequireTxSucceeded(t, 2, 0)
	for tracer, config := range failedTxTracers {
		outcome := checkedTrace(t, kept, 2, config, checkSetup{executor: discardingExecutor{App: kept.app, tx: bz}})
		require.Equal(t, replayCheckOutcome{checked: true, mismatched: []string{"receipt"}}, outcome, tracer)
	}

	// This chain committed the block without any effect of the transaction, and an empty receipt for it.
	discarded := SetupTestServer(t, [][][]byte{{}}, mnemonicInitializer(mnemonic1))
	discarded.mockClient.blocks[1] = [][]byte{bz}
	discarded.mockClient.txResults[1] = []*abci.ExecTxResult{{Code: 1, Codespace: "test", Log: "state could not be written"}}
	require.NoError(t, discarded.app.EvmKeeper.MockReceipt(discarded.ctxProvider(2), tx.Hash(), &evmtypes.Receipt{
		TxHashHex: tx.Hash().Hex(), BlockNumber: 2, VmError: "state could not be written",
	}))
	for tracer, config := range failedTxTracers {
		outcome := checkedTrace(t, discarded, 2, config, checkSetup{executor: discardingExecutor{App: discarded.app, tx: bz}})
		require.Equal(t, quiet, outcome, tracer)
	}
}

// TestReplayCheckReportsDifferences replays blocks so that they end differently than on the chain, and
// ensures the check reports what kind of difference there is.
func TestReplayCheckReportsDifferences(t *testing.T) {
	block := encodedBlock(mnemonic1,
		valueTx(0, checkBrancherAddr, common.Big0), valueTx(1, checkReaderAddr, common.Big0),
		valueTx(2, checkLoggerAddr, common.Big0), valueTx(3, behaviorRecipient, big.NewInt(1_000_000_000_000)))
	for _, rules := range []struct {
		name        string
		initializer func(sdk.Context, *app.App)
		// transfer is the kinds of mismatch that a native transfer to another account causes.
		transfer []string
	}{
		{"before v6.9", withoutTransferLogs, []string{"balance"}},
		{"v6.9", func(sdk.Context, *app.App) {}, []string{"balance", "receipt"}},
	} {
		t.Run(rules.name, func(t *testing.T) {
			ts := SetupTestServer(t, [][][]byte{block}, mnemonicInitializer(mnemonic1), checkContracts(t), rules.initializer)
			for i := range block {
				ts.RequireTxSucceeded(t, 2, i)
			}
			k := &ts.app.EvmKeeper
			slotAtStart := func(contract common.Address) func(int64) sdk.Context {
				return func(height int64) sdk.Context {
					ctx := ts.ctxProvider(height)
					if height == 1 {
						k.SetState(ctx, contract, common.Hash{}, common.BigToHash(common.Big2))
					}
					return ctx
				}
			}
			for name, tc := range map[string]struct {
				setup checkSetup
				kinds []string
			}{
				"none": {},
				"another recipient, first transaction": {checkSetup{executor: executorWithHookBefore(ts, block[0], func(ctx sdk.Context) {
					k.SetCode(ctx, checkChildAddr, common.FromHex("33ff"))
				})}, rules.transfer},
				"another recipient, second transaction": {checkSetup{ctxProvider: slotAtStart(checkReaderAddr)}, rules.transfer},
				"another log":                           {checkSetup{ctxProvider: slotAtStart(checkLoggerAddr)}, []string{"receipt"}},
				"rejected transfer": {checkSetup{executor: executorWithHookBefore(ts, block[3], func(ctx sdk.Context) {
					k.SetNonce(ctx, mnemonic1Addr, 4)
				})}, []string{"balance", "receipt"}},
			} {
				t.Run(name, func(t *testing.T) {
					require.Equal(t, replayCheckOutcome{checked: true, mismatched: tc.kinds}, checkedTrace(t, ts, 2, callTracer, tc.setup))
				})
			}
		})
	}
}

// TestReplayCheckExplainsBlockEndMovements ensures what the end of a block pays an account is not
// reported, and does not hide a difference in the same account.
func TestReplayCheckExplainsBlockEndMovements(t *testing.T) {
	block := encodedBlock(mnemonic1, valueTx(0, checkBrancherAddr, common.Big0), valueTx(1, checkPayeeBase, big.NewInt(1_000_000_000_001)))
	ts := SetupTestServer(t, [][][]byte{block}, mnemonicInitializer(mnemonic1), checkContracts(t), withoutTransferLogs,
		maturingUnbonding(t, checkPayeeBase.Bytes(), 1_234_567))
	k := &ts.app.EvmKeeper
	require.Equal(t, "1234568000000000001", k.GetBalance(ts.ctxProvider(2), checkPayeeBase.Bytes()).String())
	require.Equal(t, quiet, checkedTrace(t, ts, 2, callTracer, checkSetup{}))

	paysAnother := executorWithHookBefore(ts, block[0], func(ctx sdk.Context) {
		k.SetCode(ctx, checkChildAddr, common.FromHex("33ff"))
	})
	require.Equal(t, replayCheckOutcome{checked: true, mismatched: []string{"balance"}},
		checkedTrace(t, ts, 2, callTracer, checkSetup{executor: paysAnother}))
}

// blockResultsClient is a client without block results once unavailable returns true.
type blockResultsClient struct {
	*MockClient
	unavailable func() bool
}

func (c blockResultsClient) BlockResults(ctx context.Context, height *int64) (*coretypes.ResultBlockResults, error) {
	if c.unavailable() {
		return nil, errors.New("block results are not available")
	}
	return c.MockClient.BlockResults(ctx, height)
}

// TestReplayCheckThatCannotBeMade ensures a block that cannot be checked is counted as skipped, by reason,
// and traced as without the check.
func TestReplayCheckThatCannotBeMade(t *testing.T) {
	block := encodedBlock(mnemonic1, valueTx(0, checkReaderAddr, common.Big0), valueTx(1, behaviorRecipient, common.Big1))
	ts := SetupTestServer(t, [][][]byte{block}, mnemonicInitializer(mnemonic1), checkContracts(t))
	differing := func(height int64) sdk.Context {
		ctx := ts.ctxProvider(height)
		if height == 1 {
			ts.app.EvmKeeper.SetState(ctx, checkReaderAddr, common.Hash{}, common.BigToHash(common.Big2))
		}
		return ctx
	}
	// afterReplay returns a setup in which reading the block's state calls hook once its transactions executed.
	afterReplay := func(hook func()) checkSetup {
		var executed bool
		return checkSetup{
			reset: func() { executed = false },
			executor: hookedExecutor{TxExecutor: ts.app, after: map[string]func(sdk.Context){
				string(block[1]): func(sdk.Context) { executed = true },
			}},
			ctxProvider: func(height int64) sdk.Context {
				if executed && height == 2 {
					executed = false
					hook()
				}
				return ts.ctxProvider(height)
			},
		}
	}

	t.Run("parallel", func(t *testing.T) {
		parallel := checkSetup{ctxProvider: differing, configure: func(cfg *evmrpcconfig.Config) { cfg.EnableParallelizedBlockTrace = true }}
		require.Equal(t, skippedFor("parallel"), checkedTrace(t, ts, 2, nil, parallel))
		require.True(t, checkedTrace(t, ts, 2, callTracer, parallel).checked)
	})
	t.Run("deadline", func(t *testing.T) {
		hurried := checkSetup{ctxProvider: differing, configure: func(cfg *evmrpcconfig.Config) { cfg.TraceTimeout = 900 * time.Millisecond }}
		require.Equal(t, skippedFor("deadline"), checkedTrace(t, ts, 2, callTracer, hurried))
	})
	t.Run("unavailable state", func(t *testing.T) {
		require.Equal(t, skippedFor("unavailable"), checkedTrace(t, ts, 2, callTracer, afterReplay(func() {
			panic(errors.New("height 2 is not available"))
		})))
	})
	t.Run("panic", func(t *testing.T) {
		require.Equal(t, skippedFor("panic"), checkedTrace(t, ts, 2, callTracer, afterReplay(func() {
			var none []int
			_ = none[len(block)]
		})))
	})
	t.Run("cancelled", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		before := readReplayCheckCounts(t)
		_, err := newTracingAPI(ts, true, afterReplay(cancel)).TraceBlockByNumber(ctx, 2, traceConfig(t, callTracer))
		require.ErrorIs(t, err, context.Canceled) // the request, as without the check
		require.Equal(t, skippedFor("cancelled"), outcomeSince(t, before))
	})
	t.Run("unavailable events", func(t *testing.T) {
		var executed bool
		outcome := checkedTrace(t, ts, 2, callTracer, checkSetup{
			reset:       func() { executed = false },
			ctxProvider: differing,
			executor: hookedExecutor{TxExecutor: ts.app, after: map[string]func(sdk.Context){
				string(block[1]): func(sdk.Context) { executed = true },
			}},
			client: blockResultsClient{ts.mockClient, func() bool { return executed }},
		})
		// The receipt speaks for itself, while the balances need the events.
		require.Equal(t, replayCheckOutcome{mismatched: []string{"receipt"}, skipped: []string{"unavailable"}}, outcome)
	})
	t.Run("upgrade", func(t *testing.T) {
		upgraded := SetupTestServer(t, [][][]byte{block}, mnemonicInitializer(mnemonic1), checkContracts(t), func(ctx sdk.Context, a *app.App) {
			a.UpgradeKeeper.SetDone(ctx.WithBlockHeight(2), app.LatestUpgrade)
		})
		require.Equal(t, quiet, checkedTrace(t, upgraded, 2, callTracer, checkSetup{}))
		rejecting := executorWithHookBefore(upgraded, block[1], func(ctx sdk.Context) {
			upgraded.app.EvmKeeper.SetNonce(ctx, mnemonic1Addr, 7)
		})
		require.Equal(t, skippedFor("upgrade"), checkedTrace(t, upgraded, 2, callTracer, checkSetup{executor: rejecting}))
	})
}

// TestReplayCheckIsQuietWhenTracesTimeOut ensures transactions whose tracer was stopped do not look like a
// difference, as they still executed in full.
func TestReplayCheckIsQuietWhenTracesTimeOut(t *testing.T) {
	blocks, initializers := everythingBlocks(t)
	ts := SetupTestServer(t, blocks, initializers...)
	before := readReplayCheckCounts(t)
	_, err := newTracingAPI(ts, true, checkSetup{}).TraceBlockByNumber(context.Background(), 2, traceConfig(t, map[string]any{"tracer": "callTracer", "timeout": "1ns"}))
	require.NoError(t, err)
	require.Equal(t, quiet, outcomeSince(t, before))
}

// TestReplayCheckCoversBakedTraces ensures the blocks the trace baker replays are checked, and that a call
// served from its cache is not checked again.
func TestReplayCheckCoversBakedTraces(t *testing.T) {
	blocks, initializers := everythingBlocks(t)
	ts := SetupTestServer(t, blocks, initializers...)
	cache, err := keeper.NewTraceDB(t.TempDir())
	require.NoError(t, err)
	ts.app.EvmKeeper.SetTraceDB(cache)
	t.Cleanup(func() {
		ts.app.EvmKeeper.SetTraceDB(nil)
		require.NoError(t, cache.Close())
	})
	api := newTracingAPI(ts, true, checkSetup{})
	baker := evmrpc.StartTraceBakerForDebugAPI(api, evmrpc.TraceBakerConfig{})
	t.Cleanup(baker.Stop)
	before := readReplayCheckCounts(t)
	baker.Enqueue(2)
	require.Eventually(t, func() bool { return baker.BakedCount() == 1 }, 10*time.Second, 10*time.Millisecond)
	require.Equal(t, quiet, outcomeSince(t, before))

	before = readReplayCheckCounts(t)
	_, err = api.TraceBlockByNumber(context.Background(), 2, traceConfig(t, callTracer))
	require.NoError(t, err)
	require.Equal(t, before, readReplayCheckCounts(t))
}

// TestReplayCheckLeavesStoresAloneWhenOff ensures a replay runs on the stores it always had unless the
// check is on.
func TestReplayCheckLeavesStoresAloneWhenOff(t *testing.T) {
	send := signAndEncodeCosmosTx(&banktypes.MsgSend{
		FromAddress: getSeiAddrWithMnemonic(mnemonic1).String(), ToAddress: getSeiAddrWithMnemonic(behaviorMnemonic).String(),
		Amount: sdk.NewCoins(sdk.NewCoin("usei", sdk.NewInt(1))),
	}, mnemonic1, mnemonic1AcctNum, 0)
	ts := SetupTestServer(t, [][][]byte{{send}}, mnemonicInitializer(mnemonic1))
	for _, tc := range []struct {
		check bool
		store string
	}{{false, "*cachekv.Store"}, {true, "*evmrpc.writeRecorder"}} {
		var stores []string
		// A transaction that is not traced executes on the replay's own store.
		executor := executorWithHookBefore(ts, send, func(ctx sdk.Context) {
			stores = append(stores, fmt.Sprintf("%T", ctx.MultiStore().GetKVStore(ts.app.BankKeeper.GetStoreKey())))
		})
		_, err := newTracingAPI(ts, tc.check, checkSetup{executor: executor}).TraceBlockByNumber(context.Background(), 2, traceConfig(t, callTracer))
		require.NoError(t, err)
		require.Equal(t, []string{tc.store}, stores)
	}
}
