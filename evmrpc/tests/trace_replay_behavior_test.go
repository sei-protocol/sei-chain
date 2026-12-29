package tests

import (
	"bytes"
	"encoding/json"
	"math/big"
	"testing"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
	ethtypes "github.com/ethereum/go-ethereum/core/types"
	"github.com/stretchr/testify/require"

	"github.com/sei-protocol/sei-chain/app"
	evmrpcconfig "github.com/sei-protocol/sei-chain/evmrpc/config"
	sdk "github.com/sei-protocol/sei-chain/sei-cosmos/types"
	banktypes "github.com/sei-protocol/sei-chain/sei-cosmos/x/bank/types"
	abci "github.com/sei-protocol/sei-chain/sei-tendermint/abci/types"
)

var (
	replayCounterAddr = common.HexToAddress("0x00000000000000000000000000000000000e0001")
	replayRevertAddr  = common.HexToAddress("0x00000000000000000000000000000000000e0002")
)

func replayInitializer(ctx sdk.Context, a *app.App) {
	// SSTORE(0, SLOAD(0)+1) SSTORE(1, TLOAD(0)) TSTORE(0, 7) LOG0(0, 0)
	a.EvmKeeper.SetCode(ctx, replayCounterAddr, common.FromHex("5f546001015f555f5c60015560075f5d5f5fa000"))
	a.EvmKeeper.SetCode(ctx, replayRevertAddr, common.FromHex("5f5ffd")) // REVERT(0, 0)
}

// replayBlock is a block whose transactions leave state behind for each other in different ways.
type replayBlock struct {
	block [][]byte
	// evm is the EVM transaction at each position of block, nil for a Cosmos transaction.
	evm []*ethtypes.Transaction
	// firstTx is the first transaction of an account the chain has not associated yet.
	firstTx *ethtypes.Transaction
}

func buildReplayBlock(t *testing.T) replayBlock {
	t.Helper()
	bank := signAndEncodeCosmosTx(&banktypes.MsgSend{
		FromAddress: getSeiAddrWithMnemonic(mnemonic1).String(),
		ToAddress:   getSeiAddrWithMnemonic(behaviorMnemonic).String(),
		Amount:      sdk.NewCoins(sdk.NewCoin("usei", sdk.NewInt(1_000_000))),
	}, mnemonic1, mnemonic1AcctNum, 0)
	b := replayBlock{block: [][]byte{bank}, evm: []*ethtypes.Transaction{nil}}
	add := func(mnemonic string, nonce, gas uint64, to *common.Address, value int64, data []byte) *ethtypes.Transaction {
		d := &ethtypes.DynamicFeeTx{
			Nonce: nonce, GasFeeCap: big.NewInt(1000000000), Gas: gas, To: to, Value: big.NewInt(value), Data: data, ChainID: chainId,
		}
		tx := signTxWithMnemonic(d, mnemonic)
		b.block, b.evm = append(b.block, encodeEvmTx(d, tx)), append(b.evm, tx)
		return tx
	}
	b.firstTx = add(behaviorMnemonic, 0, 21000, &behaviorRecipient, 2000, nil)
	add(mnemonic1, 0, 200000, &replayCounterAddr, 0, nil)
	add(mnemonic1, 1, 20000, &behaviorRecipient, 1, nil) // below the intrinsic gas, so its nonce stays free
	add(mnemonic1, 1, 200000, &replayCounterAddr, 0, nil)
	add(mnemonic1, 2, 100000, &replayRevertAddr, 0, nil)
	add(mnemonic1, 3, 200000, nil, 0, common.FromHex("60015f5360015ff3")) // deploys one byte of code
	add(mnemonic1, 4, 200000, &replayCounterAddr, 0, nil)
	return b
}

func setupReplayServer(t *testing.T) (TestServer, replayBlock) {
	t.Helper()
	b := buildReplayBlock(t)
	return SetupTestServer(t, [][][]byte{b.block}, mnemonicInitializer(mnemonic1), replayInitializer), b
}

type blockTrace struct {
	TxHash common.Hash     `json:"txHash"`
	Result json.RawMessage `json:"result"`
	Error  string          `json:"error"`
}

func traceBlock(t *testing.T, port int, config map[string]any) map[common.Hash]blockTrace {
	t.Helper()
	var traces []blockTrace
	require.NoError(t, json.Unmarshal(requireRPCResult(t, port, "debug_traceBlockByNumber", "0x2", config), &traces))
	byHash := make(map[common.Hash]blockTrace, len(traces))
	for _, trace := range traces {
		byHash[trace.TxHash] = trace
	}
	require.Len(t, byHash, len(traces))
	return byHash
}

// TestBehaviorTraceBlockMatchesExecution ensures the traces of a block show each transaction with the
// outcome and gas it had on chain, whether the block or the transaction alone is traced.
func TestBehaviorTraceBlockMatchesExecution(t *testing.T) {
	ts, b := setupReplayServer(t)
	ts.Run(func(port int) {
		config := map[string]any{"tracer": "callTracer"}
		traces := traceBlock(t, port, config)
		executed := ts.mockClient.txResults[1]
		require.Len(t, executed, len(b.block))
		var traced int
		for i, tx := range b.evm {
			if tx == nil {
				require.Zero(t, executed[i].Code, executed[i].Log)
				continue
			}
			trace, ok := traces[tx.Hash()]
			if !ok {
				require.NotZero(t, executed[i].Code, "tx %d succeeded but has no trace", i)
				continue
			}
			traced++
			require.Empty(t, trace.Error, "tx %d", i)
			var frame struct {
				Error   string         `json:"error"`
				GasUsed hexutil.Uint64 `json:"gasUsed"`
			}
			require.NoError(t, json.Unmarshal(trace.Result, &frame))
			require.Equal(t, executed[i].Code != 0, frame.Error != "", "tx %d: executed with %q, traced with %q", i, executed[i].Log, frame.Error)
			if frame.Error == "" {
				require.Equal(t, executed[i].GasUsed, int64(frame.GasUsed), "tx %d", i) //nolint:gosec
			}
			single := requireRPCResult(t, port, "debug_traceTransaction", tx.Hash().Hex(), config)
			require.JSONEq(t, string(single), string(trace.Result), "tx %d", i)
		}
		require.GreaterOrEqual(t, traced, 6)
	})
}

// TestBehaviorPrestateDiffMatchesCommittedState ensures the last diff of a block ends in the state the
// chain committed.
func TestBehaviorPrestateDiffMatchesCommittedState(t *testing.T) {
	ts, b := setupReplayServer(t)
	ts.Run(func(port int) {
		traces := traceBlock(t, port, map[string]any{"tracer": "prestateTracer", "tracerConfig": map[string]any{"diffMode": true}})
		var diff struct {
			Post map[common.Address]struct {
				Balance string                      `json:"balance"`
				Nonce   uint64                      `json:"nonce"`
				Storage map[common.Hash]common.Hash `json:"storage"`
			} `json:"post"`
		}
		last := traces[b.evm[len(b.evm)-1].Hash()]
		require.Empty(t, last.Error)
		require.NoError(t, json.Unmarshal(last.Result, &diff))

		ctx := ts.ctxProvider(2)
		k := &ts.app.EvmKeeper
		sender := diff.Post[mnemonic1Addr]
		require.Equal(t, k.GetNonce(ctx, mnemonic1Addr), sender.Nonce)
		require.Equal(t, common.BigToHash(big.NewInt(3)), diff.Post[replayCounterAddr].Storage[common.Hash{}])
		require.Equal(t, k.GetState(ctx, replayCounterAddr, common.Hash{}), diff.Post[replayCounterAddr].Storage[common.Hash{}])
		var balance string
		require.NoError(t, json.Unmarshal(requireRPCResult(t, port, "eth_getBalance", mnemonic1Addr.Hex(), "0x2"), &balance))
		require.Equal(t, balance, sender.Balance)
	})
}

// TestBehaviorPrestateOfFirstTransaction ensures the prestate of an account's first transaction has
// the balance that the transaction moves from the account's Sei address.
func TestBehaviorPrestateOfFirstTransaction(t *testing.T) {
	ts, b := setupReplayServer(t)
	ts.Run(func(port int) {
		config := map[string]any{"tracer": "prestateTracer"}
		var pre map[common.Address]struct {
			Balance string `json:"balance"`
		}
		require.NoError(t, json.Unmarshal(traceBlock(t, port, config)[b.firstTx.Hash()].Result, &pre))
		require.Equal(t, "0xde0b6b3a7640000", pre[behaviorAddr].Balance) // the 1_000_000usei the bank send gave it
	})
}

// TestBehaviorParallelBlockTraceMatchesSequential ensures EnableParallelizedBlockTrace changes how a
// block is traced, but not its traces.
func TestBehaviorParallelBlockTraceMatchesSequential(t *testing.T) {
	ts, _ := setupReplayServer(t)
	parallel := setupTestServer(ts.app, ts.ctxProvider, ts.mockClient, func(cfg *evmrpcconfig.Config) {
		cfg.EnableParallelizedBlockTrace = true
	})
	trace := func(port int) string {
		return string(requireRPCResult(t, port, "debug_traceBlockByNumber", "0x2", map[string]any{}))
	}
	var want string
	ts.Run(func(port int) { want = trace(port) })
	require.Contains(t, want, "SSTORE")
	parallel.Run(func(port int) {
		for range 5 {
			require.JSONEq(t, want, trace(port))
		}
	})
}

// discardingExecutor executes transactions like its app, except that it discards what tx did after
// running it, as the chain does when a transaction fails outside the EVM.
type discardingExecutor struct {
	*app.App
	tx []byte
}

func (e discardingExecutor) DeliverTxWithResult(ctx sdk.Context, tx []byte, typedTx sdk.Tx) *abci.ExecTxResult {
	if !bytes.Equal(tx, e.tx) {
		return e.App.DeliverTxWithResult(ctx, tx, typedTx)
	}
	ctx, _ = ctx.CacheContext()
	e.App.DeliverTxWithResult(ctx, tx, typedTx)
	return &abci.ExecTxResult{Code: 1, Codespace: "test", Log: "state could not be written"}
}

// TestBehaviorTraceOfDiscardedExecution ensures a transaction whose execution the chain discarded is
// traced as a failed call that moved nothing, although the EVM ran it.
func TestBehaviorTraceOfDiscardedExecution(t *testing.T) {
	transfer := &ethtypes.DynamicFeeTx{GasFeeCap: big.NewInt(1000000000), Gas: 21000, To: &behaviorRecipient, Value: big.NewInt(2000), ChainID: chainId}
	discarded := signTxWithMnemonic(transfer, mnemonic1)
	bz := encodeEvmTx(transfer, discarded)
	ts := SetupTestServer(t, [][][]byte{{bz}}, mnemonicInitializer(mnemonic1))
	ts = setupTestServerWithExecutor(ts.app, discardingExecutor{App: ts.app, tx: bz}, ts.ctxProvider, ts.mockClient)
	ts.Run(func(port int) {
		var frame struct {
			Error   string         `json:"error"`
			GasUsed hexutil.Uint64 `json:"gasUsed"`
		}
		require.NoError(t, json.Unmarshal(traceBlock(t, port, map[string]any{"tracer": "callTracer"})[discarded.Hash()].Result, &frame))
		require.Equal(t, "state could not be written", frame.Error)
		require.Zero(t, frame.GasUsed)

		var diff struct {
			Post map[common.Address]struct {
				Balance *string `json:"balance"`
			} `json:"post"`
		}
		trace := traceBlock(t, port, map[string]any{"tracer": "prestateTracer", "tracerConfig": map[string]any{"diffMode": true}})[discarded.Hash()]
		require.Empty(t, trace.Error)
		require.NoError(t, json.Unmarshal(trace.Result, &diff))
		require.Contains(t, diff.Post, *discarded.To())
		for addr, account := range diff.Post {
			require.Nil(t, account.Balance, "the balance of %s changed", addr)
		}
	})
}
