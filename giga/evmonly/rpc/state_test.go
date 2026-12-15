package rpc

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math/big"
	"net/http/httptest"
	"sync/atomic"
	"testing"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/ethereum/go-ethereum/core"
	ethtypes "github.com/ethereum/go-ethereum/core/types"
	ethrpc "github.com/ethereum/go-ethereum/rpc"
	"github.com/holiman/uint256"
	"github.com/stretchr/testify/require"

	"github.com/sei-protocol/sei-chain/giga/evmonly"
	abevm "github.com/sei-protocol/sei-chain/sei-tendermint/autobahn/evm"
	"github.com/sei-protocol/sei-chain/sei-tendermint/rpc/coretypes"
)

// Current-state tags read the state after the head.
func TestGetBalance(t *testing.T) {
	address := common.HexToAddress("0x1000000000000000000000000000000000000001")
	want := uint256.NewInt(123456789)
	backend := &testBackend{
		blockNumber: func() uint64 { return 9 },
		balance: func(common.Address) uint256.Int {
			t.Fatal("a head tag read the latest state")
			return uint256.Int{}
		},
		balanceAt: func(got common.Address, height int64) (uint256.Int, error) {
			require.Equal(t, address, got)
			require.Equal(t, int64(9), height)
			return *want, nil
		},
	}
	api := &stateAPI{backend: backend}

	for _, tag := range []ethrpc.BlockNumber{
		ethrpc.LatestBlockNumber,
		ethrpc.SafeBlockNumber,
		ethrpc.FinalizedBlockNumber,
		ethrpc.PendingBlockNumber,
	} {
		got, err := api.GetBalance(t.Context(), address, ethrpc.BlockNumberOrHashWithNumber(tag))
		require.NoError(t, err)
		require.Equal(t, want.ToBig(), got.ToInt())
	}
}

// A numbered block, the head's own included, is read at that block rather than from the latest state.
func TestGetBalanceReadsNumberedBlocksFromHistory(t *testing.T) {
	address := common.Address{1}
	api := &stateAPI{backend: &testBackend{
		blockNumber: func() uint64 { return 9 },
		balance: func(common.Address) uint256.Int {
			t.Fatal("a numbered block read the latest state")
			return uint256.Int{}
		},
		balanceAt: func(got common.Address, height int64) (uint256.Int, error) {
			require.Equal(t, address, got)
			return *uint256.NewInt(uint64(height) * 100), nil //nolint:gosec // test heights are small
		},
	}}

	for height, want := range map[ethrpc.BlockNumber]int64{ethrpc.EarliestBlockNumber: 100, 0: 100, 7: 700, 9: 900} {
		got, err := api.GetBalance(t.Context(), address, ethrpc.BlockNumberOrHashWithNumber(height))
		require.NoError(t, err)
		require.Equal(t, want, got.ToInt().Int64(), "block %d", height)
	}
	_, err := api.GetBalance(t.Context(), address, ethrpc.BlockNumberOrHashWithNumber(10))
	require.ErrorIs(t, err, errBlockAboveHead)
	_, err = api.GetBalance(t.Context(), address, ethrpc.BlockNumberOrHashWithNumber(-6))
	require.ErrorIs(t, err, errBlockTagUnsupported)
}

// pastBlocksBackend returns a backend at head whose block store holds blocks 1 to head+1, the last not
// executed yet, each hashed by traceBlockHash.
func pastBlocksBackend(head int64) *testBackend {
	return &testBackend{
		block: func(_ context.Context, req *coretypes.RequestBlockInfo) (*abevm.EvmBlock, error) {
			height := head
			if req.Height != nil {
				height = int64(*req.Height)
			}
			if height <= 0 {
				return nil, abevm.ErrPruned
			}
			if height > head+1 {
				return nil, nil
			}
			return traceResultBlock(height, nil), nil
		},
		blockByHash: func(_ context.Context, req *coretypes.RequestBlockByHash) (*abevm.EvmBlock, error) {
			for height := int64(1); height <= head+1; height++ {
				if traceBlockHash(height) == common.BytesToHash(req.Hash) {
					return traceResultBlock(height, nil), nil
				}
			}
			return nil, nil
		},
		blockNumber: func() uint64 { return uint64(head) }, //nolint:gosec // G115: test heights are positive.
		gasLimit:    func() uint64 { return traceGasLimit },
		baseFee:     func() *big.Int { return new(big.Int) },
		chainID:     func() uint64 { return traceChainID },
	}
}

// A state read at a head tag that this node cannot serve at the pinned head, its state history not
// holding that block, answers from the latest committed state. A numbered block answers with the error.
func TestHeadTagStateReadsFallBackToLatestState(t *testing.T) {
	notHeld := fmt.Errorf("the EVM state after block 5 is not held by this node: %w", abevm.ErrPruned)
	backend := pastBlocksBackend(5)
	backend.balanceAt = func(common.Address, int64) (uint256.Int, error) { return uint256.Int{}, notHeld }
	backend.balance = func(common.Address) uint256.Int { return *uint256.NewInt(42) }
	backend.codeAt = func(common.Address, int64) ([]byte, error) { return nil, notHeld }
	backend.code = func(common.Address) ([]byte, error) { return []byte{0xfe}, nil }
	backend.storageAt = func(common.Address, common.Hash, int64) (common.Hash, error) { return common.Hash{}, notHeld }
	backend.storage = func(common.Address, common.Hash) (common.Hash, error) { return common.Hash{31: 0x2a}, nil }
	backend.transactionCountAt = func(common.Address, int64) (uint64, error) { return 0, notHeld }
	backend.transactionCount = func(common.Address) uint64 { return 3 }
	backend.callAt = func(context.Context, *core.Message, abevm.BlockRef) (*core.ExecutionResult, error) {
		return nil, notHeld
	}
	backend.call = func(context.Context, *core.Message) (*core.ExecutionResult, error) {
		return &core.ExecutionResult{ReturnData: []byte{0x01}}, nil
	}
	backend.estimateGasAt = func(context.Context, *core.Message, uint64, abevm.BlockRef) (uint64, []byte, error) {
		return 0, nil, notHeld
	}
	backend.estimateGas = func(context.Context, *core.Message, uint64) (uint64, []byte, error) { return 21_000, nil, nil }
	backend.createAccessListAt = func(context.Context, *core.Message, abevm.BlockRef) (ethtypes.AccessList, *core.ExecutionResult, error) {
		return nil, nil, notHeld
	}
	backend.createAccessList = func(context.Context, *core.Message) (ethtypes.AccessList, *core.ExecutionResult, error) {
		return ethtypes.AccessList{}, &core.ExecutionResult{UsedGas: 21_000}, nil
	}
	client := dialStateTestServer(t, backend)

	account := common.Address{1}
	call := map[string]any{"to": account}
	for _, tc := range []struct {
		method string
		params func(block string) []any
		want   string
	}{
		{"eth_getBalance", func(block string) []any { return []any{account, block} }, `"0x2a"`},
		{"eth_getCode", func(block string) []any { return []any{account, block} }, `"0xfe"`},
		{"eth_getStorageAt", func(block string) []any { return []any{account, "0x0", block} }, `"0x000000000000000000000000000000000000000000000000000000000000002a"`},
		{"eth_getTransactionCount", func(block string) []any { return []any{account, block} }, `"0x3"`},
		{"eth_call", func(block string) []any { return []any{call, block} }, `"0x01"`},
		{"eth_estimateGas", func(block string) []any { return []any{call, block} }, `"0x5208"`},
		{"eth_createAccessList", func(block string) []any { return []any{call, block} }, `{"accessList":[],"gasUsed":"0x5208"}`},
	} {
		t.Run(tc.method, func(t *testing.T) {
			var got json.RawMessage
			require.NoError(t, client.CallContext(t.Context(), &got, tc.method, tc.params("latest")...))
			require.JSONEq(t, tc.want, string(got))

			require.ErrorContains(t, client.CallContext(t.Context(), &got, tc.method, tc.params("0x5")...), "not held")
		})
	}
}

// A head-tag point read answers from the latest committed state whatever its at-height read fails
// with, such as an archive that cannot be reached, while a numbered block reports the failure.
func TestHeadTagPointReadsFallBackOnAnyFailure(t *testing.T) {
	unreachable := errors.New("read the EVM state after block 5 from the archive: connection refused")
	backend := pastBlocksBackend(5)
	backend.balanceAt = func(common.Address, int64) (uint256.Int, error) { return uint256.Int{}, unreachable }
	backend.balance = func(common.Address) uint256.Int { return *uint256.NewInt(42) }
	backend.codeAt = func(common.Address, int64) ([]byte, error) { return nil, unreachable }
	backend.code = func(common.Address) ([]byte, error) { return []byte{0xfe}, nil }
	backend.storageAt = func(common.Address, common.Hash, int64) (common.Hash, error) { return common.Hash{}, unreachable }
	backend.storage = func(common.Address, common.Hash) (common.Hash, error) { return common.Hash{31: 0x2a}, nil }
	backend.transactionCountAt = func(common.Address, int64) (uint64, error) { return 0, unreachable }
	backend.transactionCount = func(common.Address) uint64 { return 3 }
	client := dialStateTestServer(t, backend)

	account := common.Address{1}
	for _, tc := range []struct {
		method string
		params func(block string) []any
		want   string
	}{
		{"eth_getBalance", func(block string) []any { return []any{account, block} }, `"0x2a"`},
		{"eth_getCode", func(block string) []any { return []any{account, block} }, `"0xfe"`},
		{"eth_getStorageAt", func(block string) []any { return []any{account, "0x0", block} }, `"0x000000000000000000000000000000000000000000000000000000000000002a"`},
		{"eth_getTransactionCount", func(block string) []any { return []any{account, block} }, `"0x3"`},
	} {
		t.Run(tc.method, func(t *testing.T) {
			var got json.RawMessage
			require.NoError(t, client.CallContext(t.Context(), &got, tc.method, tc.params("latest")...))
			require.JSONEq(t, tc.want, string(got))

			require.ErrorContains(t, client.CallContext(t.Context(), &got, tc.method, tc.params("0x5")...), "connection refused")
		})
	}
}

// A head-tag execution that fails for a reason of its own reports it, rather than running again
// against the latest committed state.
func TestHeadTagExecutionsReportTheirOwnFailures(t *testing.T) {
	insufficient := errors.New("insufficient funds for gas * price + value")
	var latestRuns atomic.Int32
	backend := pastBlocksBackend(5)
	backend.callAt = func(context.Context, *core.Message, abevm.BlockRef) (*core.ExecutionResult, error) {
		return nil, insufficient
	}
	backend.call = func(context.Context, *core.Message) (*core.ExecutionResult, error) {
		latestRuns.Add(1)
		return &core.ExecutionResult{}, nil
	}
	backend.estimateGasAt = func(context.Context, *core.Message, uint64, abevm.BlockRef) (uint64, []byte, error) {
		return 0, nil, insufficient
	}
	backend.estimateGas = func(context.Context, *core.Message, uint64) (uint64, []byte, error) {
		latestRuns.Add(1)
		return 21_000, nil, nil
	}
	backend.createAccessListAt = func(context.Context, *core.Message, abevm.BlockRef) (ethtypes.AccessList, *core.ExecutionResult, error) {
		return nil, nil, insufficient
	}
	backend.createAccessList = func(context.Context, *core.Message) (ethtypes.AccessList, *core.ExecutionResult, error) {
		latestRuns.Add(1)
		return ethtypes.AccessList{}, &core.ExecutionResult{UsedGas: 21_000}, nil
	}
	client := dialStateTestServer(t, backend)

	call := map[string]any{"to": common.Address{1}}
	for _, method := range []string{"eth_call", "eth_estimateGas", "eth_createAccessList"} {
		t.Run(method, func(t *testing.T) {
			var got json.RawMessage
			require.ErrorContains(t, client.CallContext(t.Context(), &got, method, call, "latest"), "insufficient funds")
		})
	}
	require.Zero(t, latestRuns.Load())
}

// dialStateTestServer returns a client of an HTTP server that serves backend.
func dialStateTestServer(t *testing.T, backend *testBackend) *ethrpc.Client {
	t.Helper()
	handler, err := newHandler(withStore(backend, evmonly.NewMemoryReceiptStore()), noRPCLimits)
	require.NoError(t, err)
	t.Cleanup(handler.Stop)
	server := httptest.NewServer(handler)
	t.Cleanup(server.Close)
	client, err := ethrpc.DialHTTP(server.URL)
	require.NoError(t, err)
	t.Cleanup(client.Close)
	return client
}

// Every state query resolves its block here: a head tag to the head, earliest and 0x0 to the
// earliest block the receipt store retains, and a number or hash to a block no higher than the head.
func TestStateHeight(t *testing.T) {
	backend := pastBlocksBackend(5)
	backendErr := errors.New("block store unavailable")

	for _, tc := range []struct {
		name          string
		block         ethrpc.BlockNumberOrHash
		byHashErr     error
		initialHeight int64
		pruneTo       uint64
		wantHeight    int64
		wantHead      bool
		wantErr       error
	}{
		{name: "latest", block: ethrpc.BlockNumberOrHashWithNumber(ethrpc.LatestBlockNumber), wantHeight: 5, wantHead: true},
		{name: "safe", block: ethrpc.BlockNumberOrHashWithNumber(ethrpc.SafeBlockNumber), wantHeight: 5, wantHead: true},
		{name: "finalized", block: ethrpc.BlockNumberOrHashWithNumber(ethrpc.FinalizedBlockNumber), wantHeight: 5, wantHead: true},
		{name: "pending", block: ethrpc.BlockNumberOrHashWithNumber(ethrpc.PendingBlockNumber), wantHeight: 5, wantHead: true},
		{name: "earliest", block: ethrpc.BlockNumberOrHashWithNumber(ethrpc.EarliestBlockNumber), wantHeight: 1},
		{name: "0x0", block: ethrpc.BlockNumberOrHashWithNumber(0), wantHeight: 1},
		{name: "earliest after pruning", block: ethrpc.BlockNumberOrHashWithNumber(ethrpc.EarliestBlockNumber), pruneTo: 3, wantHeight: 3},
		{name: "earliest on a chain starting later", block: ethrpc.BlockNumberOrHashWithNumber(ethrpc.EarliestBlockNumber), initialHeight: 4, wantHeight: 4},
		{name: "past number", block: ethrpc.BlockNumberOrHashWithNumber(3), wantHeight: 3},
		{name: "head number", block: ethrpc.BlockNumberOrHashWithNumber(5), wantHeight: 5},
		{name: "canonical hash", block: ethrpc.BlockNumberOrHashWithHash(traceBlockHash(3), true), wantHeight: 3},
		{name: "hash", block: ethrpc.BlockNumberOrHashWithHash(traceBlockHash(3), false), wantHeight: 3},
		{name: "head hash", block: ethrpc.BlockNumberOrHashWithHash(traceBlockHash(5), true), wantHeight: 5},
		{name: "unknown hash", block: ethrpc.BlockNumberOrHashWithHash(common.Hash{0xaa}, false), wantErr: errBlockNotFound},
		{name: "hash of a block not executed yet", block: ethrpc.BlockNumberOrHashWithHash(traceBlockHash(6), false), wantErr: errBlockAboveHead},
		{name: "hash lookup fails", block: ethrpc.BlockNumberOrHashWithHash(traceBlockHash(3), false), byHashErr: backendErr, wantErr: backendErr},
		{name: "number above head", block: ethrpc.BlockNumberOrHashWithNumber(6), wantErr: errBlockAboveHead},
		{name: "unknown tag", block: ethrpc.BlockNumberOrHashWithNumber(-6), wantErr: errBlockTagUnsupported},
		{name: "neither number nor hash", wantErr: errBlockNotSpecified},
	} {
		t.Run(tc.name, func(t *testing.T) {
			backend := *backend
			backend.initialHeight = tc.initialHeight
			store := evmonly.NewMemoryReceiptStore()
			require.NoError(t, store.SetLatestVersion(5))
			require.NoError(t, store.PruneHistory(tc.pruneTo))
			backend.store = store
			if tc.byHashErr != nil {
				backend.blockByHash = func(context.Context, *coretypes.RequestBlockByHash) (*abevm.EvmBlock, error) {
					return nil, tc.byHashErr
				}
			}

			height, head, err := stateHeight(t.Context(), &backend, tc.block)

			if tc.wantErr != nil {
				require.ErrorIs(t, err, tc.wantErr)
				return
			}
			require.NoError(t, err)
			require.Equal(t, tc.wantHead, head)
			require.Equal(t, tc.wantHeight, height)
		})
	}
}

// Every method reading state answers a block named by hash, as EIP-1898 encodes it, from the state
// after that block.
func TestHandlerServesStateAtABlockHash(t *testing.T) {
	address := common.HexToAddress("0x7000000000000000000000000000000000000007")
	backend := pastBlocksBackend(5)
	wantHeight := func(height int64) {
		require.Equal(t, int64(3), height)
	}
	wantBlock := func(ref abevm.BlockRef) {
		require.Equal(t, int64(3), int64(ref.Height))
		require.Equal(t, traceBlockHash(2), ref.ParentHash)
	}
	backend.balanceAt = func(_ common.Address, height int64) (uint256.Int, error) {
		wantHeight(height)
		return *uint256.NewInt(0x30), nil
	}
	backend.codeAt = func(_ common.Address, height int64) ([]byte, error) {
		wantHeight(height)
		return []byte{0x31}, nil
	}
	backend.storageAt = func(_ common.Address, _ common.Hash, height int64) (common.Hash, error) {
		wantHeight(height)
		return common.Hash{0x32}, nil
	}
	backend.transactionCountAt = func(_ common.Address, height int64) (uint64, error) {
		wantHeight(height)
		return 0x33, nil
	}
	backend.callAt = func(_ context.Context, _ *core.Message, ref abevm.BlockRef) (*core.ExecutionResult, error) {
		wantBlock(ref)
		return &core.ExecutionResult{ReturnData: []byte{0x34}}, nil
	}
	backend.estimateGasAt = func(_ context.Context, _ *core.Message, _ uint64, ref abevm.BlockRef) (uint64, []byte, error) {
		wantBlock(ref)
		return 0x35, nil, nil
	}
	handler, err := newHandler(withStore(backend, evmonly.NewMemoryReceiptStore()), noRPCLimits)
	require.NoError(t, err)
	t.Cleanup(handler.Stop)
	server := httptest.NewServer(handler)
	t.Cleanup(server.Close)
	client, err := ethrpc.DialHTTP(server.URL)
	require.NoError(t, err)
	t.Cleanup(client.Close)
	block := map[string]any{"blockHash": traceBlockHash(3), "requireCanonical": true}
	call := map[string]any{"to": address}

	for _, tc := range []struct {
		method string
		params []any
		want   string
	}{
		{method: "eth_getBalance", params: []any{address, block}, want: `"0x30"`},
		{method: "eth_getCode", params: []any{address, block}, want: `"0x31"`},
		{method: "eth_getStorageAt", params: []any{address, "0x0", block}, want: `"0x` + common.Hash{0x32}.Hex()[2:] + `"`},
		{method: "eth_getTransactionCount", params: []any{address, block}, want: `"0x33"`},
		{method: "eth_call", params: []any{call, block}, want: `"0x34"`},
		{method: "eth_estimateGas", params: []any{call, block}, want: `"0x35"`},
	} {
		t.Run(tc.method, func(t *testing.T) {
			var got json.RawMessage
			require.NoError(t, client.CallContext(t.Context(), &got, tc.method, tc.params...))
			require.JSONEq(t, tc.want, string(got))

			unknown := map[string]any{"blockHash": common.Hash{0xaa}}
			params := append(append([]any{}, tc.params[:len(tc.params)-1]...), unknown)
			require.ErrorContains(t, client.CallContext(t.Context(), &got, tc.method, params...), errBlockNotFound.Error())
		})
	}
}

func TestHandlerServesGetBalance(t *testing.T) {
	address := common.HexToAddress("0x2000000000000000000000000000000000000002")
	backend := &testBackend{
		balanceAt: func(common.Address, int64) (uint256.Int, error) {
			return *uint256.NewInt(42), nil
		},
	}
	handler, err := newHandler(withStore(backend, evmonly.NewMemoryReceiptStore()), noRPCLimits)
	require.NoError(t, err)
	t.Cleanup(handler.Stop)
	server := httptest.NewServer(handler)
	t.Cleanup(server.Close)
	client, err := ethrpc.DialHTTP(server.URL)
	require.NoError(t, err)
	t.Cleanup(client.Close)

	var got hexutil.Big
	require.NoError(t, client.CallContext(t.Context(), &got, "eth_getBalance", address, "latest"))
	require.Equal(t, "0x2a", got.String())
}

func TestGetCode(t *testing.T) {
	address := common.HexToAddress("0x3000000000000000000000000000000000000003")
	want := []byte{0x60, 0x00, 0x60, 0x00, 0xf3}
	backend := &testBackend{
		codeAt: func(got common.Address, _ int64) ([]byte, error) {
			require.Equal(t, address, got)
			return want, nil
		},
	}
	api := &stateAPI{backend: backend}

	for _, tag := range []ethrpc.BlockNumber{
		ethrpc.LatestBlockNumber,
		ethrpc.SafeBlockNumber,
		ethrpc.FinalizedBlockNumber,
		ethrpc.PendingBlockNumber,
	} {
		got, err := api.GetCode(t.Context(), address, ethrpc.BlockNumberOrHashWithNumber(tag))
		require.NoError(t, err)
		require.Equal(t, hexutil.Bytes(want), got)
	}
}

func TestGetCodeReadsNumberedBlocksFromHistory(t *testing.T) {
	address := common.Address{1}
	api := &stateAPI{backend: &testBackend{
		blockNumber: func() uint64 { return 9 },
		codeAt: func(got common.Address, height int64) ([]byte, error) {
			require.Equal(t, address, got)
			require.Equal(t, int64(7), height)
			return []byte{0xfe}, nil
		},
	}}

	got, err := api.GetCode(t.Context(), address, ethrpc.BlockNumberOrHashWithNumber(7))
	require.NoError(t, err)
	require.Equal(t, hexutil.Bytes{0xfe}, got)
}

func TestGetCodeReturnsBackendError(t *testing.T) {
	want := errors.New("no code reader")
	api := &stateAPI{backend: &testBackend{
		codeAt: func(common.Address, int64) ([]byte, error) { return nil, errors.New("archive unreachable") },
		code:   func(common.Address) ([]byte, error) { return nil, want },
	}}

	got, err := api.GetCode(t.Context(), common.Address{1}, ethrpc.BlockNumberOrHashWithNumber(ethrpc.LatestBlockNumber))

	require.ErrorIs(t, err, want)
	require.Nil(t, got)
}

func TestHandlerServesGetCode(t *testing.T) {
	contract := common.HexToAddress("0x4000000000000000000000000000000000000004")
	backend := &testBackend{
		blockNumber: func() uint64 { return 5 },
		// The contract is deployed in block 5, the head.
		codeAt: func(address common.Address, height int64) ([]byte, error) {
			if address == contract && height == 5 {
				return []byte{0xfe}, nil
			}
			return nil, nil
		},
	}
	handler, err := newHandler(withStore(backend, evmonly.NewMemoryReceiptStore()), noRPCLimits)
	require.NoError(t, err)
	t.Cleanup(handler.Stop)
	server := httptest.NewServer(handler)
	t.Cleanup(server.Close)
	client, err := ethrpc.DialHTTP(server.URL)
	require.NoError(t, err)
	t.Cleanup(client.Close)

	var got hexutil.Bytes
	require.NoError(t, client.CallContext(t.Context(), &got, "eth_getCode", contract, "latest"))
	require.Equal(t, "0xfe", got.String())

	// An account without code answers "0x", matching geth, rather than null.
	var raw json.RawMessage
	require.NoError(t, client.CallContext(t.Context(), &raw, "eth_getCode", common.Address{9}, "latest"))
	require.JSONEq(t, `"0x"`, string(raw))

	// Before the contract was deployed.
	require.NoError(t, client.CallContext(t.Context(), &raw, "eth_getCode", contract, "0x1"))
	require.JSONEq(t, `"0x"`, string(raw))
}

func TestGetStorageAt(t *testing.T) {
	address := common.HexToAddress("0x5000000000000000000000000000000000000005")
	value := common.BigToHash(big.NewInt(0x2a))
	latest := ethrpc.BlockNumberOrHashWithNumber(ethrpc.LatestBlockNumber)
	backendErr := errors.New("no storage reader")

	for _, tc := range []struct {
		name       string
		key        string
		block      ethrpc.BlockNumberOrHash
		backendErr error
		wantKey    common.Hash
		wantErr    error
	}{
		// Current-state tags all read the current committed state.
		{name: "latest", key: "0x1", block: latest, wantKey: common.BigToHash(big.NewInt(1))},
		{name: "safe", key: "0x1", block: ethrpc.BlockNumberOrHashWithNumber(ethrpc.SafeBlockNumber), wantKey: common.BigToHash(big.NewInt(1))},
		{name: "finalized", key: "0x1", block: ethrpc.BlockNumberOrHashWithNumber(ethrpc.FinalizedBlockNumber), wantKey: common.BigToHash(big.NewInt(1))},
		{name: "pending", key: "0x1", block: ethrpc.BlockNumberOrHashWithNumber(ethrpc.PendingBlockNumber), wantKey: common.BigToHash(big.NewInt(1))},
		// Keys decode as go-ethereum does: optional prefix, odd length, left-padded to 32 bytes.
		{name: "full 32-byte key", key: common.HexToHash("0xabcd").Hex(), block: latest, wantKey: common.HexToHash("0xabcd")},
		{name: "odd-length key", key: "0x123", block: latest, wantKey: common.BigToHash(big.NewInt(0x123))},
		{name: "unprefixed key", key: "ff", block: latest, wantKey: common.BigToHash(big.NewInt(0xff))},
		{name: "uppercase prefix", key: "0X1", block: latest, wantKey: common.BigToHash(big.NewInt(1))},
		{name: "empty key is slot zero", key: "0x", block: latest},
		// A missing block selector, malformed keys, and backend failures are errors.
		{name: "neither number nor hash", key: "0x1", wantErr: errBlockNotSpecified},
		{name: "non-hex key", key: "0xzz", block: latest, wantErr: errStorageKeyInvalid},
		{name: "doubled prefix", key: "0x0X1", block: latest, wantErr: errStorageKeyInvalid},
		{name: "key longer than 32 bytes", key: "0x01" + common.Hash{}.Hex()[2:], block: latest, wantErr: errStorageKeyTooLong},
		{name: "backend error", key: "0x1", block: latest, backendErr: backendErr, wantKey: common.BigToHash(big.NewInt(1)), wantErr: backendErr},
	} {
		t.Run(tc.name, func(t *testing.T) {
			read := false
			storage := func(gotAddress common.Address, gotKey common.Hash) (common.Hash, error) {
				read = true
				require.Equal(t, address, gotAddress)
				require.Equal(t, tc.wantKey, gotKey)
				return value, tc.backendErr
			}
			api := &stateAPI{backend: &testBackend{
				storageAt: func(address common.Address, key common.Hash, _ int64) (common.Hash, error) {
					return storage(address, key)
				},
				// A head tag whose read at the head fails reads the latest state instead.
				storage: storage,
			}}

			got, err := api.GetStorageAt(t.Context(), address, tc.key, tc.block)

			if tc.wantErr != nil {
				require.ErrorIs(t, err, tc.wantErr)
				require.Nil(t, got)
				require.Equal(t, tc.backendErr != nil, read)
				return
			}
			require.NoError(t, err)
			require.True(t, read)
			require.Equal(t, hexutil.Bytes(value[:]), got)
		})
	}
}

// A numbered block, the head's own included, is read at that block rather than from the latest state.
func TestGetStorageAtReadsNumberedBlocksFromHistory(t *testing.T) {
	address := common.Address{1}
	slot := common.BigToHash(big.NewInt(1))
	api := &stateAPI{backend: &testBackend{
		blockNumber: func() uint64 { return 9 },
		storage: func(common.Address, common.Hash) (common.Hash, error) {
			t.Fatal("a numbered block read the latest state")
			return common.Hash{}, nil
		},
		storageAt: func(gotAddress common.Address, gotKey common.Hash, height int64) (common.Hash, error) {
			require.Equal(t, address, gotAddress)
			require.Equal(t, slot, gotKey)
			return common.Hash{byte(height)}, nil //nolint:gosec // test heights are small
		},
	}}

	for number, want := range map[ethrpc.BlockNumber]common.Hash{ethrpc.EarliestBlockNumber: {1}, 0: {1}, 7: {7}, 9: {9}} {
		got, err := api.GetStorageAt(t.Context(), address, "0x1", ethrpc.BlockNumberOrHashWithNumber(number))
		require.NoError(t, err)
		require.Equal(t, hexutil.Bytes(want[:]), got, "block %d", number)
	}
	_, err := api.GetStorageAt(t.Context(), address, "0x1", ethrpc.BlockNumberOrHashWithNumber(10))
	require.ErrorIs(t, err, errBlockAboveHead)
}

func TestHandlerServesGetStorageAt(t *testing.T) {
	contract := common.HexToAddress("0x6000000000000000000000000000000000000006")
	slot := common.BigToHash(big.NewInt(1))
	backend := &testBackend{
		blockNumber: func() uint64 { return 5 },
		storageAt: func(address common.Address, key common.Hash, height int64) (common.Hash, error) {
			if address != contract || key != slot {
				return common.Hash{}, nil
			}
			switch height {
			case 5:
				return common.BigToHash(big.NewInt(0x2a)), nil
			case 3:
				return common.BigToHash(big.NewInt(0x11)), nil
			}
			return common.Hash{}, nil
		},
	}
	handler, err := newHandler(withStore(backend, evmonly.NewMemoryReceiptStore()), noRPCLimits)
	require.NoError(t, err)
	t.Cleanup(handler.Stop)
	server := httptest.NewServer(handler)
	t.Cleanup(server.Close)
	client, err := ethrpc.DialHTTP(server.URL)
	require.NoError(t, err)
	t.Cleanup(client.Close)

	var got hexutil.Bytes
	require.NoError(t, client.CallContext(t.Context(), &got, "eth_getStorageAt", contract, "0x1", "latest"))
	require.Equal(t, common.BigToHash(big.NewInt(0x2a)).Hex(), got.String())

	// An unset slot answers 32 zero bytes, matching geth, rather than null or "0x".
	require.NoError(t, client.CallContext(t.Context(), &got, "eth_getStorageAt", contract, "0x2", "latest"))
	require.Equal(t, common.Hash{}.Hex(), got.String())

	// A numbered block below the head reads that block's history.
	require.NoError(t, client.CallContext(t.Context(), &got, "eth_getStorageAt", contract, "0x1", "0x3"))
	require.Equal(t, common.BigToHash(big.NewInt(0x11)).Hex(), got.String())
	require.NoError(t, client.CallContext(t.Context(), &got, "eth_getStorageAt", contract, "0x1", "0x2"))
	require.Equal(t, common.Hash{}.Hex(), got.String())
}
