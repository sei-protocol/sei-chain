package rpc

import (
	"context"
	"fmt"
	"math/big"
	"net/http/httptest"
	"testing"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/ethereum/go-ethereum/core"
	"github.com/ethereum/go-ethereum/core/txpool"
	ethtypes "github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/core/vm"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/ethereum/go-ethereum/eth/filters"
	ethrpc "github.com/ethereum/go-ethereum/rpc"
	"github.com/holiman/uint256"
	"github.com/stretchr/testify/require"

	gigaconfig "github.com/sei-protocol/sei-chain/giga/config"
	"github.com/sei-protocol/sei-chain/giga/evmonly"
	"github.com/sei-protocol/sei-chain/giga/evmonly/rpc/rpcerr"
	sdk "github.com/sei-protocol/sei-chain/sei-cosmos/types"
	receiptdb "github.com/sei-protocol/sei-chain/sei-db/receipt_db"
	"github.com/sei-protocol/sei-chain/sei-db/receipt_db/logfilter"
	abevm "github.com/sei-protocol/sei-chain/sei-tendermint/autobahn/evm"
	"github.com/sei-protocol/sei-chain/sei-tendermint/libs/utils"
	"github.com/sei-protocol/sei-chain/sei-tendermint/rpc/coretypes"
)

// wireCase is one request and the JSON-RPC error code its client must receive.
type wireCase struct {
	name     string
	method   string
	params   []any
	wantCode int
}

// requireWireCodes sends each case's request through client and requires the code it receives.
func requireWireCodes(t *testing.T, client *ethrpc.Client, cases []wireCase) {
	t.Helper()
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var got any
			requireErrorCode(t, client.CallContext(t.Context(), &got, tc.method, tc.params...), tc.wantCode)
		})
	}
}

// dialStore serves backend and store over HTTP under limits and returns a client for it.
func dialStore(t *testing.T, backend *testBackend, store receiptdb.GigaReceiptStore, limits gigaconfig.RPCConfig) *ethrpc.Client {
	t.Helper()
	backend.store = store
	handler, err := newHandler(backend, limits)
	require.NoError(t, err)
	t.Cleanup(handler.Stop)
	server := httptest.NewServer(handler)
	t.Cleanup(server.Close)
	client, err := ethrpc.DialHTTP(server.URL)
	require.NoError(t, err)
	t.Cleanup(client.Close)
	return client
}

func TestLogErrorCodesOnTheWire(t *testing.T) {
	// Receipts are indexed through block 9, the head the RPC serves, and pruned below block 6.
	store := filterFixtureStore(t)
	require.NoError(t, store.PruneHistory(6))
	limits := noRPCLimits
	limits.MaxFilters = 2
	client := dialStore(t, filterFixtureBackend(t, 9), store, limits)

	var blockFilter string
	require.NoError(t, client.CallContext(t.Context(), &blockFilter, "eth_newBlockFilter"))
	var logFilter string
	require.NoError(t, client.CallContext(t.Context(), &logFilter, "eth_newFilter", map[string]any{"fromBlock": "0x7"}))
	unknownHash := common.HexToHash("0xdead")

	requireWireCodes(t, client, []wireCase{
		{name: "toBlock above the head", method: "eth_getLogs", params: []any{map[string]any{"fromBlock": "0x7", "toBlock": "0xa"}}, wantCode: rpcerr.CodeInvalidParams},
		{name: "fromBlock above the head", method: "eth_getLogs", params: []any{map[string]any{"fromBlock": "0xa"}}, wantCode: rpcerr.CodeInvalidParams},
		{name: "fromBlock after toBlock", method: "eth_getLogs", params: []any{map[string]any{"fromBlock": "0x8", "toBlock": "0x7"}}, wantCode: rpcerr.CodeInvalidParams},
		{name: "pruned fromBlock", method: "eth_getLogs", params: []any{map[string]any{"fromBlock": "0x5", "toBlock": "0x8"}}, wantCode: rpcerr.CodeResourceUnavailable},
		{name: "pruned fromBlock and toBlock above the head", method: "eth_getLogs", params: []any{map[string]any{"fromBlock": "0x5", "toBlock": "0xa"}}, wantCode: rpcerr.CodeResourceUnavailable},
		{name: "pruned blockHash", method: "eth_getLogs", params: []any{map[string]any{"blockHash": filterBlockHash(5)}}, wantCode: rpcerr.CodeResourceUnavailable},
		{name: "unknown blockHash", method: "eth_getLogs", params: []any{map[string]any{"blockHash": unknownHash}}, wantCode: rpcerr.CodeResourceNotFound},
		{name: "filter with a pruned fromBlock", method: "eth_newFilter", params: []any{map[string]any{"fromBlock": "0x5"}}, wantCode: rpcerr.CodeResourceUnavailable},
		{name: "unknown filter", method: "eth_getFilterChanges", params: []any{"0x1"}, wantCode: rpcerr.CodeResourceNotFound},
		{name: "logs of a block filter", method: "eth_getFilterLogs", params: []any{blockFilter}, wantCode: rpcerr.CodeResourceNotFound},
		{name: "filter over the limit", method: "eth_newBlockFilter", wantCode: rpcerr.CodeLimitExceeded},
	})

	wide := filterFixtureStore(t)
	require.NoError(t, wide.SetLatestVersion(5000))
	requireWireCodes(t, dialStore(t, filterFixtureBackend(t, 5000), wide, noRPCLimits), []wireCase{
		{name: "range too wide", method: "eth_getLogs", params: []any{map[string]any{"fromBlock": "0x1", "toBlock": "0x7d1"}}, wantCode: rpcerr.CodeLimitExceeded},
	})

	capped := dialStore(t, filterFixtureBackend(t, 9), cappedReceiptStore{MemoryReceiptStore: filterFixtureStore(t)}, noRPCLimits)
	var cappedFilter string
	require.NoError(t, capped.CallContext(t.Context(), &cappedFilter, "eth_newFilter", map[string]any{"fromBlock": "0x8"}))
	requireWireCodes(t, capped, []wireCase{
		{name: "logs over the caps", method: "eth_getLogs", params: []any{map[string]any{"fromBlock": "0x1", "toBlock": "0x9"}}, wantCode: rpcerr.CodeLimitExceeded},
		{name: "filter poll of a block over the caps", method: "eth_getFilterChanges", params: []any{cappedFilter}, wantCode: rpcerr.CodeLimitExceeded},
	})

	// The backend reports a range it found pruned during the read, or one neither the node nor the archive holds.
	allHeld := map[string]any{"fromBlock": "0x1", "toBlock": "0x9"}
	for name, err := range map[string]error{"pruned during the read": receiptdb.ErrLogRangePruned, "held by neither source": receiptdb.ErrLogRangeNotIndexed} {
		failing := dialStore(t, filterFixtureBackend(t, 9), logFailingStore{GigaReceiptStore: filterFixtureStore(t), err: err}, noRPCLimits)
		requireWireCodes(t, failing, []wireCase{
			{name: "logs " + name, method: "eth_getLogs", params: []any{allHeld}, wantCode: rpcerr.CodeResourceUnavailable},
		})
	}
}

// cappedReceiptStore fails every log query on the log count cap.
type cappedReceiptStore struct {
	*evmonly.MemoryReceiptStore
}

func (cappedReceiptStore) FilterLogs(sdk.Context, uint64, uint64, filters.FilterCriteria, *logfilter.LogBudget) ([]*ethtypes.Log, error) {
	return nil, logfilter.ErrTooManyLogs
}

func TestBlockAndStateErrorCodesOnTheWire(t *testing.T) {
	backend := pastBlocksBackend(5)
	block := backend.block
	backend.block = func(ctx context.Context, req *coretypes.RequestBlockInfo) (*abevm.EvmBlock, error) {
		if req.Height != nil && *req.Height == 1 {
			return nil, &abevm.PrunedError{Height: 1, Base: utils.Some(int64(2))}
		}
		return block(ctx, req)
	}
	backend.minGasPrice = func() *big.Int { return big.NewInt(1) }
	backend.pendingNonce = func(context.Context, common.Address) (uint64, error) {
		return 0, abevm.ErrPendingNonceUnavailable
	}
	store := evmonly.NewMemoryReceiptStore()
	require.NoError(t, store.SetLatestVersion(5))
	client := dialStore(t, backend, store, gigaconfig.RPCConfig{
		MaxRequestBodyBytes:    testRequestBodyBytes,
		MaxConcurrentSendCalls: 1,
		MaxEstimateGasCalls:    1,
	})
	address := common.Address{1}
	unknownHash := common.HexToHash("0xdead")

	requireWireCodes(t, client, []wireCase{
		{name: "pruned block", method: "eth_getBlockByNumber", params: []any{"0x1", false}, wantCode: rpcerr.CodeResourceUnavailable},
		{name: "state at an unknown block hash", method: "eth_getBalance", params: []any{address, map[string]any{"blockHash": unknownHash}}, wantCode: rpcerr.CodeResourceNotFound},
		{name: "storage key not hex", method: "eth_getStorageAt", params: []any{address, "0xzz", "latest"}, wantCode: rpcerr.CodeInvalidParams},
		{name: "reward percentiles out of order", method: "eth_feeHistory", params: []any{"0x1", "latest", []float64{50, 10}}, wantCode: rpcerr.CodeInvalidParams},
		{name: "fee history above the head", method: "eth_feeHistory", params: []any{"0x1", "0x9", []float64{}}, wantCode: rpcerr.CodeInvalidParams},
		{name: "state above the head", method: "eth_getBalance", params: []any{address, "0x9"}, wantCode: rpcerr.CodeInvalidParams},
		{name: "call above the head", method: "eth_call", params: []any{map[string]any{"to": address}, "0x9"}, wantCode: rpcerr.CodeInvalidParams},
		{name: "block trace above the head", method: "debug_traceBlockByNumber", params: []any{"0x9"}, wantCode: rpcerr.CodeInvalidParams},
		{name: "call trace above the head", method: "debug_traceCall", params: []any{map[string]any{"to": address}, "0x9"}, wantCode: rpcerr.CodeInvalidParams},
		{name: "pending nonce without a mempool", method: "eth_getTransactionCount", params: []any{address, "pending"}, wantCode: rpcerr.CodeResourceUnavailable},
		{name: "too many calls to estimate after", method: "eth_estimateGasAfterCalls", params: []any{map[string]any{}, []any{map[string]any{}, map[string]any{}}}, wantCode: rpcerr.CodeLimitExceeded},
	})
}

func TestUnavailableTraceStateErrorCodesOnTheWire(t *testing.T) {
	// Block 4 is indexed, but local state has advanced to 5 and the archive only holds through 3.
	backend := pastBlocksBackend(5)
	unavailable := fmt.Errorf("state after block 4: %w", abevm.ErrPruned)
	backend.stateAt = func(context.Context, int64) (vm.SeiStateDB, func(), error) {
		return nil, nil, unavailable
	}
	backend.stateBeforeTx = func(context.Context, abevm.BlockRef, []abevm.RawTx) (vm.SeiStateDB, func(), error) {
		return nil, nil, unavailable
	}
	store := evmonly.NewMemoryReceiptStore()
	for _, height := range []int64{4, 5} {
		require.NoError(t, store.SetReceipts(sdk.Context{}.WithContext(t.Context()).WithBlockHeight(height), nil))
	}
	client := dialStore(t, backend, store, noRPCLimits)
	addr := common.Address{1}
	call := map[string]any{"to": addr}
	for _, tc := range []struct {
		method string
		params []any
	}{
		{"debug_traceCall", []any{call, "0x4"}},
		{"debug_traceBlockByNumber", []any{"0x5"}},
		{"debug_traceBlockByHash", []any{traceBlockHash(5)}},
	} {
		t.Run(tc.method, func(t *testing.T) {
			var result any
			err := client.CallContext(t.Context(), &result, tc.method, tc.params...)
			requireErrorCode(t, err, rpcerr.CodeResourceUnavailable)
			require.EqualError(t, err, unavailable.Error())
			require.Nil(t, result)
		})
	}
}

func TestSendErrorCodesOnTheWire(t *testing.T) {
	_, raw := testSignedTransaction(t)

	for _, tc := range []struct {
		name     string
		err      error
		wantCode int
	}{
		{name: "signed for another chain", err: fmt.Errorf("%w: expected 713700, got 1", ethtypes.ErrInvalidChainId), wantCode: rpcerr.CodeTransactionRejected},
		{name: "refused by CheckTx", err: fmt.Errorf("%w: insufficient funds", abevm.ErrTxRejected), wantCode: rpcerr.CodeTransactionRejected},
		{name: "already known", err: txpool.ErrAlreadyKnown, wantCode: rpcerr.CodeTransactionRejected},
		{name: "nonce too low", err: core.ErrNonceTooLow, wantCode: rpcerr.CodeTransactionRejected},
		{name: "nonce too high", err: core.ErrNonceTooHigh, wantCode: rpcerr.CodeTransactionRejected},
		{name: "gas limit", err: txpool.ErrGasLimit, wantCode: rpcerr.CodeTransactionRejected},
		{name: "oversized data", err: txpool.ErrOversizedData, wantCode: rpcerr.CodeTransactionRejected},
		{name: "replacement underpriced", err: txpool.ErrReplaceUnderpriced, wantCode: rpcerr.CodeTransactionRejected},
		{name: "not producing", err: abevm.ErrNotProducing, wantCode: rpcerr.CodeResourceUnavailable},
		{name: "lane unavailable", err: abevm.ErrLaneUnavailable, wantCode: rpcerr.CodeResourceUnavailable},
	} {
		t.Run(tc.name, func(t *testing.T) {
			backend := &testBackend{
				insertTx: func(context.Context, abevm.RawTx) (common.Hash, error) {
					return common.Hash{}, tc.err
				},
			}
			client := dialHandler(t, backend, noRPCLimits)
			var hash common.Hash
			err := client.CallContext(t.Context(), &hash, "eth_sendRawTransaction", hexutil.Bytes(raw))
			requireErrorCode(t, err, tc.wantCode)
		})
	}
}

// A proxied transaction's refusal reaches the client with the code the shard owner answered with.
func TestSendPassesProxiedErrorCodeThrough(t *testing.T) {
	_, raw := testSignedTransaction(t)
	remote := dialHandler(t, &testBackend{
		insertTx: func(context.Context, abevm.RawTx) (common.Hash, error) {
			return common.Hash{}, txpool.ErrAlreadyKnown
		},
	}, noRPCLimits)
	client := dialHandler(t, &testBackend{
		insertTx: func(ctx context.Context, input abevm.RawTx) (common.Hash, error) {
			var hash common.Hash
			err := remote.CallContext(ctx, &hash, "eth_sendRawTransaction", hexutil.Bytes(input))
			return hash, err
		},
	}, noRPCLimits)
	var hash common.Hash
	err := client.CallContext(t.Context(), &hash, "eth_sendRawTransaction", hexutil.Bytes(raw))
	requireErrorCode(t, err, rpcerr.CodeTransactionRejected)
}

// A transaction the signer refuses to parse reaches the client as rejected, with the reason.
func TestSendParseRefusalsOnTheWire(t *testing.T) {
	chainID := big.NewInt(713700)
	signer := abevm.NewSigner(ethtypes.LatestSignerForChainID(chainID), 0, 1)
	client := dialHandler(t, &testBackend{
		insertTx: func(_ context.Context, raw abevm.RawTx) (common.Hash, error) {
			_, err := signer.ParseTx(raw)
			return common.Hash{}, err
		},
	}, noRPCLimits)
	key, err := crypto.GenerateKey()
	require.NoError(t, err)
	unprotected, err := ethtypes.SignTx(ethtypes.NewTx(&ethtypes.LegacyTx{Gas: 21000}), ethtypes.HomesteadSigner{}, key)
	require.NoError(t, err)
	for _, tc := range []struct {
		name        string
		tx          hexutil.Bytes
		wantMessage string
	}{
		{name: "undecodable", tx: hexutil.Bytes{1}, wantMessage: "transaction rejected: typed transaction too short"},
		{name: "unprotected", tx: utils.OrPanic1(unprotected.MarshalBinary()), wantMessage: "transaction rejected: unprotected Ethereum transaction"},
		{
			name:        "blob",
			tx:          utils.OrPanic1(ethtypes.NewTx(&ethtypes.BlobTx{ChainID: uint256.MustFromBig(chainID)}).MarshalBinary()),
			wantMessage: "transaction rejected: unsupported transaction type: transaction type not supported",
		},
		{
			name:        "invalid signature",
			tx:          utils.OrPanic1(ethtypes.NewTx(&ethtypes.DynamicFeeTx{ChainID: chainID}).MarshalBinary()),
			wantMessage: "transaction rejected: invalid transaction v, r, s values",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var hash common.Hash
			err := client.CallContext(t.Context(), &hash, "eth_sendRawTransaction", tc.tx)
			requireErrorCode(t, err, rpcerr.CodeTransactionRejected)
			require.EqualError(t, err, tc.wantMessage)
		})
	}
}
