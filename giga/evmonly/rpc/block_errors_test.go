package rpc

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http/httptest"
	"testing"

	"github.com/holiman/uint256"
	receiptdb "github.com/sei-protocol/sei-chain/sei-db/receipt_db"

	"github.com/ethereum/go-ethereum/common"

	ethrpc "github.com/ethereum/go-ethereum/rpc"
	"github.com/sei-protocol/sei-chain/giga/evmonly"
	"github.com/stretchr/testify/require"

	receipttypes "github.com/sei-protocol/sei-chain/sei-db/receipt_db/types"

	abevm "github.com/sei-protocol/sei-chain/sei-tendermint/autobahn/evm"
	"github.com/sei-protocol/sei-chain/sei-tendermint/libs/utils"
	"github.com/sei-protocol/sei-chain/sei-tendermint/rpc/coretypes"

	evmtypes "github.com/sei-protocol/sei-chain/x/evm/types"
)

func TestHandlersPreservePrunedBlockErrors(t *testing.T) {
	blockHash := common.Hash{1}
	txHash := common.Hash{2}
	backend := &testBackend{
		blockNumber: func() uint64 { return 10 },
		block: func(context.Context, *coretypes.RequestBlockInfo) (*abevm.EvmBlock, error) {
			return nil, abevm.ErrPruned
		},
		blockByHash: func(context.Context, *coretypes.RequestBlockByHash) (*abevm.EvmBlock, error) {
			return nil, abevm.ErrPruned
		},
	}
	store := evmonly.NewMemoryReceiptStore()
	require.NoError(t, receiptdb.SetBlockForTesting(t.Context(), store, 4, uint256.Int{}, []receipttypes.ReceiptRecord{{
		TxHash:  txHash,
		Receipt: &evmtypes.Receipt{TxHashHex: txHash.Hex(), BlockNumber: 4},
	}}))
	handler, err := newFixtureHandler(backend, store, noRPCLimits)
	require.NoError(t, err)
	defer handler.Stop()
	server := httptest.NewServer(handler)
	defer server.Close()
	client, err := ethrpc.DialHTTP(server.URL)
	require.NoError(t, err)
	defer client.Close()

	for i, call := range []struct {
		method string
		args   []any
		prefix string
		height bool
	}{
		{method: "eth_getBlockByNumber", args: []any{"0x4", false}, height: true},
		{method: "eth_getBlockByHash", args: []any{blockHash, false}},
		{method: "eth_getBlockTransactionCountByNumber", args: []any{"0x4"}, height: true},
		{method: "eth_getBlockTransactionCountByHash", args: []any{blockHash}},
		{method: "eth_getTransactionByBlockNumberAndIndex", args: []any{"0x4", "0x0"}, height: true},
		{method: "eth_getTransactionByBlockHashAndIndex", args: []any{blockHash, "0x0"}},
		{method: "eth_getBlockReceipts", args: []any{"0x4"}, height: true},
		{method: "eth_getBlockReceipts", args: []any{blockHash}},
		{method: "eth_getLogs", args: []any{map[string]any{"blockHash": blockHash}}},
		{method: "eth_getBalance", args: []any{common.Address{}, map[string]any{"blockHash": blockHash}}},
		{method: "eth_getTransactionByHash", args: []any{txHash}, prefix: "read receipt block 4: ", height: true},
		{method: "eth_getTransactionReceipt", args: []any{txHash}, prefix: "read receipt block 4: ", height: true},
		{method: "debug_traceBlockByNumber", args: []any{"0x4", nil}, height: true},
		{method: "debug_traceBlockByHash", args: []any{blockHash, nil}},
	} {
		t.Run(fmt.Sprintf("%s/%d", call.method, i), func(t *testing.T) {
			var result json.RawMessage
			err := client.CallContext(t.Context(), &result, call.method, call.args...)
			var rpcErr ethrpc.Error
			require.ErrorAs(t, err, &rpcErr)
			require.Equal(t, -32000, rpcErr.ErrorCode())
			want := abevm.ErrPruned.Error()
			if call.height {
				want = "height is not available (requested height: 4)"
			}
			require.EqualError(t, err, call.prefix+want)
		})
	}
}

func TestLoadStoredBlockTranslatesPrunedHeight(t *testing.T) {
	store := evmonly.NewMemoryReceiptStore()
	require.NoError(t, store.SetEarliestVersion(5))
	backend := &testBackend{blockNumber: func() uint64 { return 7 }}
	_, err := loadStoredBlock(t.Context(), backend, store, utils.Some[abevm.EvmHeight](4), false)
	require.ErrorIs(t, err, abevm.ErrPruned)
	require.EqualError(t, err, "height is not available (requested height: 4)")
}

func TestHandlerPreservesNullForNonPositiveResolvedHead(t *testing.T) {
	backend := &testBackend{blockNumber: func() uint64 { return 0 }}
	handler, err := newFixtureHandler(backend, evmonly.NewMemoryReceiptStore(), noRPCLimits)
	require.NoError(t, err)
	defer handler.Stop()
	server := httptest.NewServer(pinHeadPerRequest(backend, handler))
	defer server.Close()
	client, err := ethrpc.DialHTTP(server.URL)
	require.NoError(t, err)
	defer client.Close()
	var result json.RawMessage
	require.NoError(t, client.CallContext(t.Context(), &result, "eth_getBlockByNumber", "latest", false))
	require.JSONEq(t, "null", string(result))
}
