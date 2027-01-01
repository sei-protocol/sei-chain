package rpc

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math/big"
	"net/http/httptest"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
	ethtypes "github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/core/vm"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/ethereum/go-ethereum/eth/tracers"
	tracerlogger "github.com/ethereum/go-ethereum/eth/tracers/logger"
	"github.com/ethereum/go-ethereum/params"
	ethrpc "github.com/ethereum/go-ethereum/rpc"
	"github.com/holiman/uint256"
	"github.com/stretchr/testify/require"

	"github.com/sei-protocol/sei-chain/giga/apphash/receipthash/receipttest"
	gigaconfig "github.com/sei-protocol/sei-chain/giga/config"
	"github.com/sei-protocol/sei-chain/giga/evmonly"
	"github.com/sei-protocol/sei-chain/giga/evmonly/rpc/rpcerr"
	receiptdb "github.com/sei-protocol/sei-chain/sei-db/receipt_db"
	gigatypes "github.com/sei-protocol/sei-chain/sei-db/state_db/giga/types"
	abevm "github.com/sei-protocol/sei-chain/sei-tendermint/autobahn/evm"
	atypes "github.com/sei-protocol/sei-chain/sei-tendermint/autobahn/types"
	"github.com/sei-protocol/sei-chain/sei-tendermint/rpc/coretypes"
)

const (
	traceChainID  = 713700
	traceGasLimit = 30_000_000
	// traceTransfer is the gas a plain value transfer uses.
	traceTransfer = 21_000
)

var (
	traceRecipient = common.HexToAddress("0x1000000000000000000000000000000000000001")
	// A non-zero fraction of a second, so a value derived from whole seconds differs.
	traceBlockTime = time.Unix(1_700_000_000, 400_000_000)
)

// traceChain is a two-block chain served to the debug API: block 1 is empty, and block 2 holds two
// transfers from one sender around a spent-nonce transaction the block rejected, which stored a receipt that used
// no gas.
type traceChain struct {
	sender   common.Address
	blocks   map[int64]*abevm.EvmBlock
	executed []*ethtypes.Transaction // block 2's transactions that executed, in order
	rejected *ethtypes.Transaction   // block 2's rejected transaction that stored a receipt
	backend  *testBackend
	store    receiptdb.GigaReceiptStore
	// failReads makes reads of traceRecipient from a replayed state's view fail after its replay.
	failReads bool
}

func newTraceChain(t *testing.T) *traceChain {
	t.Helper()
	first, rawFirst := testSignedTransactionWithNonce(t, 0)
	stale, rawStale := dynamicFeeTransfer(t, 0)
	second, rawSecond := dynamicFeeTransfer(t, 1)
	sender, err := ethtypes.Sender(ethtypes.LatestSignerForChainID(big.NewInt(traceChainID)), first)
	require.NoError(t, err)
	chain := &traceChain{
		sender: sender,
		blocks: map[int64]*abevm.EvmBlock{
			1: traceResultBlock(1, nil),
			2: traceResultBlock(2, []abevm.RawTx{rawFirst, rawStale, rawSecond}),
		},
		executed: []*ethtypes.Transaction{first, second},
		rejected: stale,
		store:    evmonly.NewMemoryReceiptStore(),
	}
	storeReceipts(t, chain.store, 1)
	storeReceipts(t, chain.store, 2,
		txReceipt(t, first, sender, traceTransfer),
		txReceipt(t, stale, sender, 0),
		txReceipt(t, second, sender, traceTransfer),
	)

	chainConfig := *params.AllDevChainProtocolChanges
	chainConfig.ChainID = big.NewInt(traceChainID)
	executor := evmonly.NewExecutor(evmonly.Config{ChainConfig: &chainConfig})
	// The state after block 1, which block 2 executed against.
	base := evmonly.NewMemoryState()
	base.SetBalance(sender, big.NewInt(1_000_000_000_000_000_000))
	blockContext := func(ref abevm.BlockRef) evmonly.BlockContext {
		return evmonly.BlockContext{
			Number:      uint64(ref.Height),
			UnixNano:    ref.UnixNano,
			GasLimit:    traceGasLimit,
			ChainID:     big.NewInt(traceChainID),
			BaseFee:     new(big.Int),
			BlobBaseFee: new(big.Int),
			ParentHash:  ref.ParentHash,
		}
	}
	replay := func(ctx context.Context, ref abevm.BlockRef, txs []abevm.RawTx) (vm.SeiStateDB, func(), error) {
		view := &failingReadView{StateView: evmonly.NewMemoryStore(base).OpenView()}
		stateDB, err := executor.ReplayState(ctx, view, evmonly.BlockRequest{Context: blockContext(ref), Txs: txs})
		view.failing = chain.failReads
		return stateDB, view.Close, err
	}
	chain.backend = &testBackend{
		store: chain.store,
		block: func(_ context.Context, req *coretypes.RequestBlockInfo) (*abevm.EvmBlock, error) {
			height := int64(2)
			if req.Height != nil {
				height = int64(*req.Height)
			}
			if height <= 0 {
				return nil, abevm.ErrPruned
			}
			block, ok := chain.blocks[height]
			if !ok {
				return nil, nil
			}
			return block, nil
		},
		blockByHash: func(_ context.Context, req *coretypes.RequestBlockByHash) (*abevm.EvmBlock, error) {
			for _, block := range chain.blocks {
				if block.Hash == common.BytesToHash(req.Hash) {
					return block, nil
				}
			}
			return nil, nil
		},
		blockNumber: func() uint64 { return 2 },
		gasLimit:    func() uint64 { return traceGasLimit },
		baseFee:     func() *big.Int { return new(big.Int) },
		chainConfig: func() *params.ChainConfig { return &chainConfig },
		chainID:     func() uint64 { return traceChainID },
		blockContext: func(ref abevm.BlockRef, state vm.StateDB) (vm.BlockContext, error) {
			return evmonly.EVMBlockContext(blockContext(ref), state), nil
		},
		stateAt: func(ctx context.Context, height int64) (vm.SeiStateDB, func(), error) {
			ref := chain.blockRef(2)
			switch height {
			case 0, 1:
				// Block 1 is empty, so it left the state block 0 did.
				return replay(ctx, ref, nil)
			case 2:
				return replay(ctx, ref, chain.blocks[2].Txs)
			}
			return nil, nil, fmt.Errorf("the EVM state after block %d is not held by this node", height)
		},
		stateBeforeTx: replay,
	}
	return chain
}

// newGenesisTraceChain returns a chain whose only funds come from its genesis alloc, which the
// executor applies at the start of block 1, and whose block 1 spends them. As on the EVM-only node,
// the committed state after a block holds none of the next block's start.
func newGenesisTraceChain(t *testing.T) (*traceChain, *ethtypes.Transaction) {
	t.Helper()
	tx, raw := testSignedTransactionWithNonce(t, 0)
	sender, err := ethtypes.Sender(ethtypes.LatestSignerForChainID(big.NewInt(traceChainID)), tx)
	require.NoError(t, err)
	chain := &traceChain{
		sender:   sender,
		blocks:   map[int64]*abevm.EvmBlock{1: traceResultBlock(1, []abevm.RawTx{raw})},
		executed: []*ethtypes.Transaction{tx},
		store:    evmonly.NewMemoryReceiptStore(),
	}
	storeReceipts(t, chain.store, 1, txReceipt(t, tx, sender, traceTransfer))

	chainConfig := *params.AllDevChainProtocolChanges
	chainConfig.ChainID = big.NewInt(traceChainID)
	alloc := map[common.Address]evmonly.GenesisAccount{sender: {Balance: uint256.NewInt(1_000_000_000_000_000_000)}}
	executor := evmonly.NewExecutor(evmonly.Config{ChainConfig: &chainConfig}, evmonly.WithGenesisAlloc(1, alloc))
	blockContext := func(ref abevm.BlockRef) evmonly.BlockContext {
		return evmonly.BlockContext{
			Number: uint64(ref.Height), UnixNano: ref.UnixNano, GasLimit: traceGasLimit, ChainID: big.NewInt(traceChainID),
			BaseFee: new(big.Int), BlobBaseFee: new(big.Int), ParentHash: ref.ParentHash,
		}
	}
	// genesis is the state before block 1: empty, since the alloc lands at block 1's start.
	genesis := evmonly.NewMemoryStore(evmonly.NewMemoryState())
	replay := func(ctx context.Context, ref abevm.BlockRef, txs []abevm.RawTx) (vm.SeiStateDB, func(), error) {
		view := genesis.OpenView()
		stateDB, err := executor.ReplayState(ctx, view, evmonly.BlockRequest{Context: blockContext(ref), Txs: txs})
		return stateDB, view.Close, err
	}
	chain.backend = &testBackend{
		store: chain.store,
		block: func(_ context.Context, req *coretypes.RequestBlockInfo) (*abevm.EvmBlock, error) {
			height := int64(1)
			if req.Height != nil {
				height = int64(*req.Height)
			}
			if height <= 0 {
				return nil, abevm.ErrPruned
			}
			block, ok := chain.blocks[height]
			if !ok {
				return nil, nil
			}
			return block, nil
		},
		blockByHash: func(context.Context, *coretypes.RequestBlockByHash) (*abevm.EvmBlock, error) {
			return chain.blocks[1], nil
		},
		blockNumber: func() uint64 { return 1 },
		gasLimit:    func() uint64 { return traceGasLimit },
		baseFee:     func() *big.Int { return new(big.Int) },
		chainConfig: func() *params.ChainConfig { return &chainConfig },
		chainID:     func() uint64 { return traceChainID },
		blockContext: func(ref abevm.BlockRef, state vm.StateDB) (vm.BlockContext, error) {
			return evmonly.EVMBlockContext(blockContext(ref), state), nil
		},
		stateAt: func(ctx context.Context, height int64) (vm.SeiStateDB, func(), error) {
			switch height {
			case 0:
				view := genesis.OpenView()
				return executor.ViewState(view), view.Close, nil
			case 1:
				return replay(ctx, chain.blockRef(1), chain.blocks[1].Txs)
			}
			return nil, nil, fmt.Errorf("the EVM state after block %d is not held by this node", height)
		},
		stateBeforeTx: replay,
	}
	return chain, tx
}

// dynamicFeeTransfer signs, with testSignedTransaction's key, a dynamic-fee transfer of 1 wei to
// traceRecipient whose fee cap is above its tip, so it pays its tip only at a zero base fee.
func dynamicFeeTransfer(t *testing.T, nonce uint64) (*ethtypes.Transaction, abevm.RawTx) {
	t.Helper()
	key, err := crypto.HexToECDSA("0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef")
	require.NoError(t, err)
	tx, err := ethtypes.SignTx(ethtypes.NewTx(&ethtypes.DynamicFeeTx{
		ChainID:   big.NewInt(traceChainID),
		Nonce:     nonce,
		GasTipCap: big.NewInt(1_000_000_000),
		GasFeeCap: big.NewInt(5_000_000_000),
		Gas:       traceTransfer,
		To:        &traceRecipient,
		Value:     big.NewInt(1),
	}), ethtypes.LatestSignerForChainID(big.NewInt(traceChainID)), key)
	require.NoError(t, err)
	raw, err := tx.MarshalBinary()
	require.NoError(t, err)
	return tx, raw
}

// traceResultBlock returns the stored block at height, whose hash is its height.
func traceResultBlock(height int64, txs []abevm.RawTx) *abevm.EvmBlock {
	return &abevm.EvmBlock{
		Hash:       traceBlockHash(height),
		ParentHash: traceBlockHash(height - 1),
		Height:     atypes.RoadHeight(height), //nolint:gosec // fixture heights are positive.
		Time:       traceBlockTime.Add(time.Duration(height) * time.Second),
		Txs:        txs,
	}
}

func traceBlockHash(height int64) common.Hash {
	return common.BigToHash(big.NewInt(height))
}

// blockRef returns the execution context the chain executed block height at.
func (c *traceChain) blockRef(height int64) abevm.BlockRef {
	return abevm.BlockRef{
		Height:     atypes.RoadHeight(height),                                                  //nolint:gosec // G115: test heights are positive.
		UnixNano:   uint64(traceBlockTime.Add(time.Duration(height) * time.Second).UnixNano()), //nolint:gosec // G115: positive.
		ParentHash: traceBlockHash(height - 1),
	}
}

// client serves the chain's debug API with limits and returns a client for it.
func (c *traceChain) client(t *testing.T, limits gigaconfig.RPCConfig) *ethrpc.Client {
	t.Helper()
	handler, err := newHandler(c.backend, limits)
	require.NoError(t, err)
	t.Cleanup(handler.Stop)
	server := httptest.NewServer(handler)
	t.Cleanup(server.Close)
	client, err := ethrpc.DialHTTP(server.URL)
	require.NoError(t, err)
	t.Cleanup(client.Close)
	return client
}

// callFrame is the part of a callTracer frame these tests read.
type callFrame struct {
	Type    string         `json:"type"`
	From    common.Address `json:"from"`
	To      common.Address `json:"to"`
	Value   *hexutil.Big   `json:"value"`
	GasUsed hexutil.Uint64 `json:"gasUsed"`
	Error   string         `json:"error"`
}

// prestateDiff is the part of a diff-mode prestateTracer result these tests read.
type prestateDiff struct {
	Pre  map[common.Address]prestateAccount `json:"pre"`
	Post map[common.Address]prestateAccount `json:"post"`
}

type prestateAccount struct {
	Balance *hexutil.Big `json:"balance"`
	Nonce   uint64       `json:"nonce"`
}

func tracer(name string) *tracers.TraceConfig {
	return &tracers.TraceConfig{Tracer: &name}
}

func TestDebugTraceTransaction(t *testing.T) {
	chain := newTraceChain(t)
	client := chain.client(t, noRPCLimits)
	second := chain.executed[1]

	t.Run("default struct logger", func(t *testing.T) {
		var got tracerlogger.ExecutionResult
		require.NoError(t, client.CallContext(t.Context(), &got, "debug_traceTransaction", second.Hash()))
		require.Equal(t, uint64(traceTransfer), got.Gas)
		require.False(t, got.Failed)
		require.Empty(t, got.StructLogs)
	})

	t.Run("callTracer", func(t *testing.T) {
		var got callFrame
		require.NoError(t, client.CallContext(t.Context(), &got, "debug_traceTransaction", second.Hash(), tracer("callTracer")))
		require.Equal(t, callFrame{
			Type: "CALL", From: chain.sender, To: traceRecipient, Value: (*hexutil.Big)(big.NewInt(1)), GasUsed: traceTransfer,
		}, got)
	})

	t.Run("prestateTracer runs on the state the block left before the transaction", func(t *testing.T) {
		config := tracer("prestateTracer")
		config.TracerConfig = json.RawMessage(`{"diffMode":true}`)
		var got prestateDiff
		require.NoError(t, client.CallContext(t.Context(), &got, "debug_traceTransaction", second.Hash(), config))
		// The first transfer ran before it and the rejected duplicate did not.
		require.Equal(t, uint64(1), got.Pre[chain.sender].Nonce)
		require.Equal(t, uint64(2), got.Post[chain.sender].Nonce)
		// The sender pays the value and its gas at its tip, the price it executed at with no base fee,
		// rather than at its fee cap.
		spent := new(big.Int).Sub(got.Pre[chain.sender].Balance.ToInt(), got.Post[chain.sender].Balance.ToInt())
		want := new(big.Int).Add(big.NewInt(1), new(big.Int).Mul(big.NewInt(traceTransfer), second.GasTipCap()))
		require.Equal(t, want, spent)
	})

	for _, tc := range []struct {
		name     string
		hash     common.Hash
		config   *tracers.TraceConfig
		wantCode int
	}{
		{name: "unknown transaction", hash: common.HexToHash("0xdead"), wantCode: rpcerr.CodeResourceNotFound},
		{name: "transaction the block rejected", hash: chain.rejected.Hash(), wantCode: rpcerr.CodeInvalidParams},
		{name: "JavaScript tracer", hash: second.Hash(), config: tracer("{result: function() { return 1 }}"), wantCode: rpcerr.CodeInvalidParams},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var got json.RawMessage
			err := client.CallContext(t.Context(), &got, "debug_traceTransaction", tc.hash, tc.config)
			requireErrorCode(t, err, tc.wantCode)
		})
	}
}

func TestDebugTraceBlock(t *testing.T) {
	chain := newTraceChain(t)
	client := chain.client(t, noRPCLimits)
	want := []common.Hash{chain.executed[0].Hash(), chain.executed[1].Hash()}

	for _, tc := range []struct {
		name   string
		method string
		arg    any
	}{
		{name: "by number", method: "debug_traceBlockByNumber", arg: ethrpc.BlockNumber(2)},
		{name: "latest", method: "debug_traceBlockByNumber", arg: ethrpc.LatestBlockNumber},
		{name: "by hash", method: "debug_traceBlockByHash", arg: traceBlockHash(2)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var got []struct {
				TxHash common.Hash `json:"txHash"`
				Result callFrame   `json:"result"`
				Error  string      `json:"error"`
			}
			require.NoError(t, client.CallContext(t.Context(), &got, tc.method, tc.arg, tracer("callTracer")))
			hashes := make([]common.Hash, len(got))
			for i, result := range got {
				hashes[i] = result.TxHash
				require.Empty(t, result.Error)
				require.Equal(t, hexutil.Uint64(traceTransfer), result.Result.GasUsed)
			}
			// Neither rejected transaction is traced, so the sender's nonce carries over intact.
			require.Equal(t, want, hashes)
		})
	}

	// earliest and 0x0 name block 1, the earliest block an unpruned store retains.
	for _, number := range []ethrpc.BlockNumber{1, ethrpc.EarliestBlockNumber, 0} {
		t.Run(fmt.Sprintf("block 1, whose parent block 0 is not stored, as %s", number), func(t *testing.T) {
			var got []json.RawMessage
			require.NoError(t, client.CallContext(t.Context(), &got, "debug_traceBlockByNumber", number, tracer("callTracer")))
			require.Empty(t, got)
		})
	}

	t.Run("earliest on a chain starting at block 2, whose parent is not stored", func(t *testing.T) {
		chain.backend.initialHeight = 2
		first := chain.blocks[1]
		delete(chain.blocks, 1)
		secondID := chain.blocks[2].ParentHash
		chain.blocks[2].ParentHash = common.Hash{}
		defer func() {
			chain.backend.initialHeight = 0
			chain.blocks[1] = first
			chain.blocks[2].ParentHash = secondID
		}()
		var got []struct {
			TxHash common.Hash `json:"txHash"`
			Error  string      `json:"error"`
		}
		require.NoError(t, client.CallContext(t.Context(), &got, "debug_traceBlockByNumber", ethrpc.EarliestBlockNumber, tracer("callTracer")))
		hashes := make([]common.Hash, len(got))
		for i, result := range got {
			hashes[i] = result.TxHash
			require.Empty(t, result.Error)
		}
		require.Equal(t, want, hashes)

		var none json.RawMessage
		err := client.CallContext(t.Context(), &none, "debug_traceBlockByNumber", ethrpc.BlockNumber(1), tracer("callTracer"))
		require.ErrorContains(t, err, errBlockNotFound.Error(), "a block before the chain's first")
		requireErrorCode(t, err, rpcerr.CodeResourceNotFound)
	})

	t.Run("block whose receipts are not indexed", func(t *testing.T) {
		chain.backend.blockNumber = func() uint64 { return 3 }
		chain.blocks[3] = traceResultBlock(3, nil)
		defer delete(chain.blocks, 3)
		var got json.RawMessage
		err := client.CallContext(t.Context(), &got, "debug_traceBlockByNumber", ethrpc.BlockNumber(3), tracer("callTracer"))
		require.ErrorContains(t, err, errTraceBlockNotIndexed.Error())
		requireErrorCode(t, err, rpcerr.CodeResourceUnavailable)
	})

	// A block trace runs each transaction on the state it executed against, as a transaction trace
	// does: here block 1 spends funds its genesis alloc credits at the block's start.
	t.Run("block whose start funds its transactions", func(t *testing.T) {
		chain, tx := newGenesisTraceChain(t)
		client := chain.client(t, noRPCLimits)
		var single callFrame
		require.NoError(t, client.CallContext(t.Context(), &single, "debug_traceTransaction", tx.Hash(), tracer("callTracer")))
		require.Empty(t, single.Error)
		for _, tc := range []struct {
			method string
			arg    any
		}{
			{method: "debug_traceBlockByNumber", arg: ethrpc.BlockNumber(1)},
			{method: "debug_traceBlockByHash", arg: traceBlockHash(1)},
		} {
			var got []struct {
				Result callFrame `json:"result"`
				Error  string    `json:"error"`
			}
			require.NoError(t, client.CallContext(t.Context(), &got, tc.method, tc.arg, tracer("callTracer")))
			require.Len(t, got, 1, tc.method)
			require.Empty(t, got[0].Error, tc.method)
			require.Equal(t, single, got[0].Result, tc.method)
		}
	})
}

// failingReadView is a view whose reads of traceRecipient panic once failing is set, as a read of a
// height pruned under an open view does.
type failingReadView struct {
	gigatypes.StateView
	failing bool
}

func (v *failingReadView) ReadAccount(addr gigatypes.Address) (gigatypes.Account, bool) {
	if v.failing && addr == traceRecipient {
		panic("historical read failed")
	}
	return v.StateView.ReadAccount(addr)
}

func (v *failingReadView) GetStorage(addr gigatypes.Address, key gigatypes.Hash) gigatypes.Hash {
	if v.failing && addr == traceRecipient {
		panic("historical read failed")
	}
	return v.StateView.GetStorage(addr, key)
}

// TestDebugTraceRefusesAStateThatFailedARead fails the read of a transfer's recipient part way through
// each kind of trace, once the sender has been read, and checks the trace returns an error rather
// than go-ethereum's trace of a failed transaction.
func TestDebugTraceRefusesAStateThatFailedARead(t *testing.T) {
	chain := newTraceChain(t)
	chain.failReads = true
	client := chain.client(t, noRPCLimits)
	transfer := map[string]any{"from": chain.sender, "to": traceRecipient, "value": "0x1"}

	// Each traced state is replayed from before any transfer, so the recipient is first read mid-trace.
	for _, tc := range []struct {
		method string
		params []any
	}{
		{method: "debug_traceTransaction", params: []any{chain.executed[0].Hash(), tracer("callTracer")}},
		{method: "debug_traceBlockByNumber", params: []any{ethrpc.BlockNumber(2), tracer("callTracer")}},
		{method: "debug_traceCall", params: []any{transfer, "0x1", tracer("callTracer")}},
	} {
		t.Run(tc.method, func(t *testing.T) {
			var got json.RawMessage
			err := client.CallContext(t.Context(), &got, tc.method, tc.params...)
			requireErrorCode(t, err, rpcerr.CodeServerError)
			require.Empty(t, got)
		})
	}
}

func TestDebugTraceCall(t *testing.T) {
	chain := newTraceChain(t)
	client := chain.client(t, noRPCLimits)
	transfer := map[string]any{"from": chain.sender, "to": traceRecipient, "value": "0x1"}

	t.Run("default struct logger at latest", func(t *testing.T) {
		var got tracerlogger.ExecutionResult
		require.NoError(t, client.CallContext(t.Context(), &got, "debug_traceCall", transfer, "latest"))
		require.Equal(t, uint64(traceTransfer), got.Gas)
		require.False(t, got.Failed)
		require.Equal(t, hexutil.Bytes{}, got.ReturnValue)
		require.Empty(t, got.StructLogs)
	})

	for _, tc := range []struct {
		name      string
		block     any
		txIndex   *hexutil.Uint
		wantNonce uint64
	}{
		{name: "latest reads the state after the latest block", block: "latest", wantNonce: 2},
		{name: "a numbered block reads the state after it", block: "0x2", wantNonce: 2},
		{name: "a block hash reads the state after it", block: traceBlockHash(2), wantNonce: 2},
		{name: "the block before reads its state", block: "0x1", wantNonce: 0},
		{name: "block 0 reads the state the chain started from", block: "0x0", wantNonce: 0},
		{name: "txIndex reads the state before that transaction", block: "0x2", txIndex: utilsPtr(hexutil.Uint(2)), wantNonce: 1},
		{name: "txIndex 0 of an empty block reads the state it started from", block: "0x1", txIndex: utilsPtr(hexutil.Uint(0)), wantNonce: 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			config := map[string]any{"tracer": "prestateTracer"}
			if tc.txIndex != nil {
				config["txIndex"] = tc.txIndex
			}
			var got map[common.Address]prestateAccount
			require.NoError(t, client.CallContext(t.Context(), &got, "debug_traceCall", transfer, tc.block, config))
			require.Equal(t, tc.wantNonce, got[chain.sender].Nonce)
		})
	}

	t.Run("latest reads the state its request holds, on a node keeping no state by height", func(t *testing.T) {
		// Like a validator after block 4 commits, the node keeps no state by height: block 3's is
		// readable only while a request holds it.
		chain.blocks[3] = traceResultBlock(3, nil)
		chain.backend.blockNumber = func() uint64 { return 3 }
		var held atomic.Bool
		chain.backend.holdState = func() (int64, func()) {
			held.Store(true)
			return 3, func() { held.Store(false) }
		}
		stateAt := chain.backend.stateAt
		chain.backend.stateAt = func(ctx context.Context, height int64) (vm.SeiStateDB, func(), error) {
			if height != 3 || !held.Load() {
				return nil, nil, fmt.Errorf("the EVM state after block %d is not held by this node", height)
			}
			// Block 3 is empty, so its state is the one block 2 left.
			return stateAt(ctx, 2)
		}
		defer func() {
			delete(chain.blocks, 3)
			chain.backend.blockNumber = func() uint64 { return 2 }
			chain.backend.holdState = nil
			chain.backend.stateAt = stateAt
		}()
		config := map[string]any{"tracer": "prestateTracer"}

		var got map[common.Address]prestateAccount
		require.NoError(t, client.CallContext(t.Context(), &got, "debug_traceCall", transfer, "latest", config))
		require.Equal(t, uint64(2), got[chain.sender].Nonce)
		require.Eventually(t, func() bool { return !held.Load() }, time.Second, time.Millisecond, "the request released the state")
	})

	t.Run("overrides apply", func(t *testing.T) {
		config := map[string]any{
			"tracer":         "prestateTracer",
			"stateOverrides": map[string]any{chain.sender.Hex(): map[string]any{"nonce": "0x9"}},
			"blockOverrides": map[string]any{"number": "0x7"},
		}
		var got map[common.Address]prestateAccount
		require.NoError(t, client.CallContext(t.Context(), &got, "debug_traceCall", transfer, "0x2", config))
		require.Equal(t, uint64(9), got[chain.sender].Nonce)
	})

	t.Run("the default struct logger fails past the node's cap, and truncates at a smaller requested limit", func(t *testing.T) {
		const capBytes = 4096
		limited := chain.client(t, gigaconfig.RPCConfig{MaxRequestBodyBytes: testRequestBodyBytes, MaxTraceStructLogBytes: capBytes})
		// JUMPDEST; PUSH1 0; JUMP loops until the call runs out of gas, logging far past the cap.
		loop := map[string]any{"from": chain.sender, "to": traceRecipient, "gas": "0x186a0"}
		overrides := map[string]any{traceRecipient.Hex(): map[string]any{"code": "0x5b600056"}}

		var got json.RawMessage
		err := limited.CallContext(t.Context(), &got, "debug_traceCall", loop, "latest", map[string]any{"stateOverrides": overrides})
		requireErrorCode(t, err, rpcerr.CodeLimitExceeded)
		require.ErrorContains(t, err, tracerlogger.ErrTraceLimitExceeded.Error())

		var truncated tracerlogger.ExecutionResult
		require.NoError(t, limited.CallContext(t.Context(), &truncated, "debug_traceCall", loop, "latest",
			map[string]any{"stateOverrides": overrides, "limit": capBytes / 2}))
		require.True(t, truncated.Failed)
		require.NotEmpty(t, truncated.StructLogs)
	})

	t.Run("a trace fails past the node's output budget", func(t *testing.T) {
		loop := map[string]any{"from": chain.sender, "to": traceRecipient, "gas": "0x186a0"}
		budgeted := chain.client(t, gigaconfig.RPCConfig{MaxRequestBodyBytes: testRequestBodyBytes, MaxTraceOutputBytes: 4096})
		unbudgeted := chain.client(t, gigaconfig.RPCConfig{MaxRequestBodyBytes: testRequestBodyBytes})

		for _, tc := range []struct {
			name   string
			code   string
			tracer string
		}{
			// Copies the calldata once, then calls a dummy address in a loop, so callTracer
			// records a frame per iteration until the call runs out of gas.
			{name: "callTracer records frames", code: "0x365f5f375b5f5f365f5f60ee5af150600456", tracer: "callTracer"},
			// JUMPDEST; PUSH1 0; JUMP records no frame at all, so the budget charges its steps.
			{name: "the default struct logger records steps", code: "0x5b600056"},
		} {
			t.Run(tc.name, func(t *testing.T) {
				config := map[string]any{"stateOverrides": map[string]any{traceRecipient.Hex(): map[string]any{"code": tc.code}}}
				if tc.tracer != "" {
					config["tracer"] = tc.tracer
				}

				var got json.RawMessage
				err := budgeted.CallContext(t.Context(), &got, "debug_traceCall", loop, "latest", config)
				requireErrorCode(t, err, rpcerr.CodeLimitExceeded)
				require.ErrorContains(t, err, tracers.ErrOutputBudgetExceeded.Error())

				// The same trace runs with no budget, so the budget is what refused it.
				require.NoError(t, unbudgeted.CallContext(t.Context(), &got, "debug_traceCall", loop, "latest", config))
				require.NotEmpty(t, got)
			})
		}
	})

	t.Run("an override above the limits is refused", func(t *testing.T) {
		limited := chain.client(t, gigaconfig.RPCConfig{MaxRequestBodyBytes: testRequestBodyBytes, MaxStateOverrideAccounts: 1})
		config := map[string]any{"stateOverrides": map[string]any{
			chain.sender.Hex(): map[string]any{"nonce": "0x9"}, traceRecipient.Hex(): map[string]any{"nonce": "0x9"},
		}}
		var got json.RawMessage
		err := limited.CallContext(t.Context(), &got, "debug_traceCall", transfer, "latest", config)
		require.ErrorContains(t, err, errStateOverrideTooManyAccounts.Error())
		requireErrorCode(t, err, rpcerr.CodeLimitExceeded)
	})
}

func utilsPtr[T any](v T) *T {
	return &v
}

func TestDebugTraceConcurrencyLimit(t *testing.T) {
	api := newDebugAPI(withStore(&testBackend{}, evmonly.NewMemoryReceiptStore()), gigaconfig.RPCConfig{MaxConcurrentTraceCalls: 1})

	_, done, err := api.beginTrace(t.Context())
	require.NoError(t, err)
	_, _, err = api.beginTrace(t.Context())
	require.ErrorIs(t, err, errTraceBusy)
	requireErrorCode(t, err, rpcerr.CodeLimitExceeded)
	done()
	_, done, err = api.beginTrace(t.Context())
	require.NoError(t, err)
	done()

	unlimited := newDebugAPI(withStore(&testBackend{}, evmonly.NewMemoryReceiptStore()), gigaconfig.RPCConfig{})
	for range 3 {
		_, _, err := unlimited.beginTrace(t.Context())
		require.NoError(t, err)
	}
}

func TestDebugTraceTimeout(t *testing.T) {
	for _, tc := range []struct {
		name         string
		timeout      time.Duration
		wantDeadline bool
	}{
		{name: "configured timeout bounds the trace", timeout: time.Minute, wantDeadline: true},
		{name: "zero disables the timeout", timeout: 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			api := newDebugAPI(withStore(&testBackend{}, evmonly.NewMemoryReceiptStore()), gigaconfig.RPCConfig{TraceTimeout: tc.timeout})
			ctx, done, err := api.beginTrace(t.Context())
			require.NoError(t, err)
			defer done()
			_, hasDeadline := ctx.Deadline()
			require.Equal(t, tc.wantDeadline, hasDeadline)
		})
	}

	// An expired trace reports the deadline, not whatever partial result it returned.
	api := newDebugAPI(withStore(&testBackend{}, evmonly.NewMemoryReceiptStore()), gigaconfig.RPCConfig{TraceTimeout: time.Minute})
	ctx, cancel := context.WithCancel(t.Context())
	result, err := api.trace(ctx, nil, func(context.Context, *tracers.TraceConfig) (any, error) {
		cancel()
		return "partial", nil
	})
	require.Nil(t, result)
	require.ErrorIs(t, err, context.Canceled)
}

func TestValidateTracer(t *testing.T) {
	for _, tc := range []struct {
		name         string
		tracer       *string
		tracerConfig string
		wantErr      error
		wantName     string
	}{
		{name: "default struct logger"},
		{name: "native tracer", tracer: utilsPtr("callTracer"), wantName: "callTracer"},
		{name: "padded native tracer is trimmed", tracer: utilsPtr(" callTracer "), wantName: "callTracer"},
		{name: "empty name", tracer: utilsPtr(" "), wantErr: errTracerNameEmpty},
		{name: "JavaScript tracer", tracer: utilsPtr("{result: function() {}}"), wantErr: errTracerNotAllowed},
		{name: "muxTracer of native tracers", tracer: utilsPtr("muxTracer"), tracerConfig: `{"callTracer":{},"4byteTracer":{}}`, wantName: "muxTracer"},
		{name: "muxTracer nesting a JavaScript tracer", tracer: utilsPtr("muxTracer"), tracerConfig: `{"{}":{}}`, wantErr: errTracerNotAllowed},
		{name: "muxTracer nesting a padded name", tracer: utilsPtr("muxTracer"), tracerConfig: `{" callTracer":{}}`, wantErr: errNestedTracerPadding},
		{name: "muxTracer nested too deeply", tracer: utilsPtr("muxTracer"), tracerConfig: nestedMuxConfig(maxMuxTracerNestingDepth + 1), wantErr: errMuxTracerTooDeep},
		{name: "muxTracer nested to the limit", tracer: utilsPtr("muxTracer"), tracerConfig: nestedMuxConfig(maxMuxTracerNestingDepth), wantName: "muxTracer"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			config := &tracers.TraceConfig{Tracer: tc.tracer, TracerConfig: json.RawMessage(tc.tracerConfig)}
			err := validateTracer(config)
			if tc.wantErr != nil {
				require.ErrorIs(t, err, tc.wantErr)
				return
			}
			require.NoError(t, err)
			if tc.wantName != "" {
				require.Equal(t, tc.wantName, *config.Tracer)
			}
		})
	}
}

// nestedMuxConfig returns a muxTracer config holding muxTracers depth levels deep, counting the
// config itself as the first.
func nestedMuxConfig(depth int) string {
	config := `{"callTracer":{}}`
	for range depth - 1 {
		config = fmt.Sprintf(`{"muxTracer":%s}`, config)
	}
	return config
}

func TestPrepareTraceConfigCapsTheStructLogger(t *testing.T) {
	const capBytes = 1024
	for _, tc := range []struct {
		name      string
		config    *tracers.TraceConfig
		maxBytes  int
		wantLimit int
		wantFail  bool
	}{
		{name: "unset limit takes the cap and fails past it", config: &tracers.TraceConfig{}, maxBytes: capBytes, wantLimit: capBytes, wantFail: true},
		{name: "larger limit is lowered to the cap and fails past it", config: &tracers.TraceConfig{Config: &tracerlogger.Config{Limit: 2 * capBytes}}, maxBytes: capBytes, wantLimit: capBytes, wantFail: true},
		{name: "smaller limit is kept and truncates", config: &tracers.TraceConfig{Config: &tracerlogger.Config{Limit: capBytes / 2}}, maxBytes: capBytes, wantLimit: capBytes / 2},
		{name: "limit at the cap is kept and truncates", config: &tracers.TraceConfig{Config: &tracerlogger.Config{Limit: capBytes}}, maxBytes: capBytes, wantLimit: capBytes},
		{name: "zero cap leaves the limit", config: &tracers.TraceConfig{Config: &tracerlogger.Config{Limit: 7}}, wantLimit: 7},
	} {
		t.Run(tc.name, func(t *testing.T) {
			api := newDebugAPI(withStore(&testBackend{}, evmonly.NewMemoryReceiptStore()), gigaconfig.RPCConfig{MaxTraceStructLogBytes: tc.maxBytes})
			require.NoError(t, api.prepareTraceConfig(tc.config))
			require.Equal(t, tc.wantLimit, tc.config.Limit)
			require.Equal(t, tc.wantFail, tc.config.FailOnLimit)
		})
	}

	// A named tracer keeps no struct log, so its config is left alone.
	config := tracer("callTracer")
	api := newDebugAPI(withStore(&testBackend{}, evmonly.NewMemoryReceiptStore()), gigaconfig.RPCConfig{MaxTraceStructLogBytes: capBytes})
	require.NoError(t, api.prepareTraceConfig(config))
	require.Nil(t, config.Config)
}

func TestDebugRawDataIsNotSupported(t *testing.T) {
	handler, err := newHandler(withStore(&testBackend{}, evmonly.NewMemoryReceiptStore()), noRPCLimits)
	require.NoError(t, err)
	t.Cleanup(handler.Stop)
	server := httptest.NewServer(handler)
	t.Cleanup(server.Close)
	client, err := ethrpc.DialHTTP(server.URL)
	require.NoError(t, err)
	t.Cleanup(client.Close)

	for _, tc := range []struct {
		method string
		param  any
	}{
		{method: "debug_getRawHeader", param: "latest"},
		{method: "debug_getRawBlock", param: "0x1"},
		{method: "debug_getRawReceipts", param: "latest"},
		{method: "debug_getRawTransaction", param: common.Hash{}},
	} {
		t.Run(tc.method, func(t *testing.T) {
			var got any
			err := client.CallContext(t.Context(), &got, tc.method, tc.param)
			requireErrorCode(t, err, rpcerr.CodeMethodNotSupported)
			require.Equal(t, tc.method+" is not supported on Sei EVM RPC", err.Error())
		})
	}
}

// A failed block read reaches the caller instead of "transaction not found".
func TestDebugTraceTransactionSurfacesBlockReadError(t *testing.T) {
	errBlockDown := errors.New("block store down")
	tx, receipt := receipttest.NewDummyReceiptBuilder(0).Build(t)
	hash := tx.Hash()
	store := evmonly.NewMemoryReceiptStore()
	storeReceipts(t, store, 9, receipt)
	backend := &testBackend{block: func(context.Context, *coretypes.RequestBlockInfo) (*abevm.EvmBlock, error) {
		return nil, errBlockDown
	}}
	api := newDebugAPI(withStore(backend, store), gigaconfig.RPCConfig{})

	_, err := api.TraceTransaction(t.Context(), hash, nil)
	require.ErrorIs(t, err, errBlockDown)
}

// TestTraceMethodsMatchDebugAPI holds gigaconfig.TraceMethods, which config validation requires a
// deadline for, to the debug_trace* methods debugAPI serves.
func TestTraceMethodsMatchDebugAPI(t *testing.T) {
	api := reflect.TypeOf(&debugAPI{})
	var served []string
	for i := range api.NumMethod() {
		name := api.Method(i).Name
		if strings.HasPrefix(name, "Trace") {
			served = append(served, "debug_"+strings.ToLower(name[:1])+name[1:])
		}
	}
	require.NotEmpty(t, served)
	require.ElementsMatch(t, served, gigaconfig.TraceMethods())
}
