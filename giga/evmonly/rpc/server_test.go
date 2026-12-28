package rpc

import (
	"context"
	"math/big"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/ethereum/go-ethereum/core"
	ethrpc "github.com/ethereum/go-ethereum/rpc"
	"github.com/holiman/uint256"
	"github.com/stretchr/testify/require"

	"github.com/sei-protocol/sei-chain/giga/evmonly"
	abevm "github.com/sei-protocol/sei-chain/sei-tendermint/autobahn/evm"
	atypes "github.com/sei-protocol/sei-chain/sei-tendermint/autobahn/types"
	"github.com/sei-protocol/sei-chain/sei-tendermint/libs/utils"
	"github.com/sei-protocol/sei-chain/sei-tendermint/rpc/coretypes"
)

func TestWebsocketEndToEnd(t *testing.T) {
	backend := &testBackend{blockNumber: func() uint64 { return 42 }, chainID: func() uint64 { return 713700 }}
	handler, err := newHandler(withStore(backend, evmonly.NewMemoryReceiptStore()), noRPCLimits)
	require.NoError(t, err)
	t.Cleanup(handler.Stop)
	server := httptest.NewServer(websocketHandler(handler))
	t.Cleanup(server.Close)
	client, err := ethrpc.DialWebsocket(t.Context(), "ws"+strings.TrimPrefix(server.URL, "http"), "http://example.com")
	require.NoError(t, err)
	t.Cleanup(client.Close)

	var got hexutil.Uint64
	require.NoError(t, client.CallContext(t.Context(), &got, "eth_blockNumber"))
	require.Equal(t, hexutil.Uint64(42), got)

	batch := []ethrpc.BatchElem{
		{Method: "eth_blockNumber", Result: new(hexutil.Uint64)},
		{Method: "eth_chainId", Result: new(hexutil.Uint64)},
	}
	require.NoError(t, client.BatchCallContext(t.Context(), batch))
	for _, elem := range batch {
		require.NoError(t, elem.Error)
	}
	require.Equal(t, hexutil.Uint64(42), *batch[0].Result.(*hexutil.Uint64))
	require.Equal(t, hexutil.Uint64(713700), *batch[1].Result.(*hexutil.Uint64))
}

func TestWebsocketRejectsPlainHTTP(t *testing.T) {
	backend := &testBackend{blockNumber: func() uint64 { return 42 }}
	handler, err := newHandler(withStore(backend, evmonly.NewMemoryReceiptStore()), noRPCLimits)
	require.NoError(t, err)
	t.Cleanup(handler.Stop)
	server := httptest.NewServer(websocketHandler(handler))
	t.Cleanup(server.Close)
	client, err := ethrpc.DialHTTP(server.URL)
	require.NoError(t, err)
	t.Cleanup(client.Close)

	var got hexutil.Uint64
	require.Error(t, client.CallContext(t.Context(), &got, "eth_blockNumber"))
}

// advancingHeadBackend returns a backend whose head starts at 10 and advances by one block after
// every block or state read, the state after each block answering with that block's height.
func advancingHeadBackend(t *testing.T) *testBackend {
	t.Helper()
	var head atomic.Int64
	head.Store(10)
	commit := func() { head.Add(1) }
	backend := fixedGasLimitBackend(t, 100_000, func(_ context.Context, req *coretypes.RequestBlockInfo) (*abevm.EvmBlock, error) {
		height := head.Load()
		if req.Height != nil {
			height = int64(*req.Height)
		}
		commit()
		return &abevm.EvmBlock{Height: atypes.RoadHeight(height), Time: time.Unix(1_700_000_000, 0)}, nil
	})
	backend.blockNumber = func() uint64 { return uint64(head.Load()) } //nolint:gosec // G115: the test head is positive.
	backend.balanceAt = func(_ common.Address, height int64) (uint256.Int, error) {
		commit()
		return *uint256.NewInt(uint64(height)), nil //nolint:gosec // G115: the test head is positive.
	}
	backend.transactionCountAt = func(_ common.Address, height int64) (uint64, error) {
		commit()
		return uint64(height), nil //nolint:gosec // G115: the test head is positive.
	}
	backend.callAt = func(_ context.Context, _ *core.Message, block abevm.BlockRef) (*core.ExecutionResult, error) {
		commit()
		return &core.ExecutionResult{ReturnData: common.BigToHash(new(big.Int).SetUint64(uint64(block.Height))).Bytes()}, nil
	}
	store := evmonly.NewMemoryReceiptStore()
	require.NoError(t, store.SetLatestVersion(100))
	backend.store = store
	return backend
}

// Every current-state tag in a batch, whether a block lookup or a state read, names one head, over
// each transport.
func TestBatchResolvesCurrentStateTagsToOneHead(t *testing.T) {
	for name, client := range dialTransports(t, advancingHeadBackend(t), noRPCLimits) {
		t.Run(name, func(t *testing.T) {
			type header struct {
				Number hexutil.Uint64 `json:"number"`
			}
			account := common.Address{1}
			var batch []ethrpc.BatchElem
			for _, tag := range []string{"latest", "safe", "finalized", "pending"} {
				batch = append(batch, ethrpc.BatchElem{Method: "eth_getBlockByNumber", Args: []any{tag, false}, Result: new(header)})
			}
			blockNumber := ethrpc.BatchElem{Method: "eth_blockNumber", Result: new(hexutil.Uint64)}
			balance := ethrpc.BatchElem{Method: "eth_getBalance", Args: []any{account, "latest"}, Result: new(hexutil.Big)}
			nonce := ethrpc.BatchElem{Method: "eth_getTransactionCount", Args: []any{account, "latest"}, Result: new(hexutil.Uint64)}
			call := ethrpc.BatchElem{Method: "eth_call", Args: []any{map[string]any{"to": account}, "latest"}, Result: new(hexutil.Bytes)}
			batch = append(batch, blockNumber, balance, nonce, call)

			require.NoError(t, client.BatchCallContext(t.Context(), batch))
			for _, elem := range batch {
				require.NoError(t, elem.Error, elem.Method)
			}
			latest := batch[0].Result.(*header).Number
			for _, elem := range batch[1:4] {
				require.Equal(t, latest, elem.Result.(*header).Number, elem.Args[0])
			}
			require.Equal(t, latest, *batch[4].Result.(*hexutil.Uint64), "eth_blockNumber")
			require.Equal(t, uint64(latest), batch[5].Result.(*hexutil.Big).ToInt().Uint64(), "eth_getBalance")
			require.Equal(t, latest, *batch[6].Result.(*hexutil.Uint64), "eth_getTransactionCount")
			require.Equal(t, uint64(latest), new(big.Int).SetBytes(*batch[7].Result.(*hexutil.Bytes)).Uint64(), "eth_call")
		})
	}
}

// A request's head holds for that request only: later messages and batches on the same connection
// see the head move on.
func TestEachRequestPinsItsOwnHead(t *testing.T) {
	for name, client := range dialTransports(t, advancingHeadBackend(t), noRPCLimits) {
		t.Run(name, func(t *testing.T) {
			var first, second hexutil.Big
			require.NoError(t, client.CallContext(t.Context(), &first, "eth_getBalance", common.Address{1}, "latest"))
			require.NoError(t, client.CallContext(t.Context(), &second, "eth_getBalance", common.Address{1}, "latest"))
			require.Greater(t, second.ToInt().Uint64(), first.ToInt().Uint64())

			batch := func() uint64 {
				elems := []ethrpc.BatchElem{
					{Method: "eth_getBalance", Args: []any{common.Address{1}, "latest"}, Result: new(hexutil.Big)},
					{Method: "eth_getBalance", Args: []any{common.Address{1}, "latest"}, Result: new(hexutil.Big)},
				}
				require.NoError(t, client.BatchCallContext(t.Context(), elems))
				require.Equal(t, elems[0].Result, elems[1].Result)
				return elems[0].Result.(*hexutil.Big).ToInt().Uint64()
			}
			firstBatch := batch()
			require.Greater(t, batch(), firstBatch)
		})
	}
}

// A request holds the state of its head once, from the first dispatch that reads the head until the
// request ends, and a request that never reads it holds nothing.
func TestHeadPinsReleaseEndedRequests(t *testing.T) {
	var holds, releases atomic.Int32
	pins := newHeadPins(&testBackend{
		blockNumber: func() uint64 { return 7 },
		holdState: func() (int64, func()) {
			holds.Add(1)
			return 7, func() { releases.Add(1) }
		},
	})
	ctx, cancel := context.WithCancel(t.Context())
	first, second := pins.attach(ctx), pins.attach(ctx)
	require.Zero(t, holds.Load())
	requirePinnedHead(t, first, 7)
	requirePinnedHead(t, second, 7)
	require.Equal(t, int32(1), holds.Load())
	unread, cancelUnread := context.WithCancel(t.Context())
	pins.attach(unread)
	require.Len(t, pins.requests, 2)

	cancel()
	cancelUnread()
	require.Eventually(t, func() bool {
		pins.mu.Lock()
		defer pins.mu.Unlock()
		return len(pins.requests) == 0
	}, time.Second, time.Millisecond)
	require.Eventually(t, func() bool { return releases.Load() == 1 }, time.Second, time.Millisecond)
	require.Equal(t, int32(1), holds.Load())
}

// A dispatch needing its request's head after the request ended fails, and holds no state.
func TestHeadOfAnEndedRequestFails(t *testing.T) {
	var holds atomic.Int32
	pins := newHeadPins(&testBackend{
		blockNumber: func() uint64 { return 7 },
		holdState: func() (int64, func()) {
			holds.Add(1)
			return 7, func() {}
		},
	})
	request, cancel := context.WithCancel(t.Context())
	dispatch := pins.attach(request)
	head := dispatch.Value(headPinKey{}).(*requestHead)
	cancel()
	require.Eventually(t, func() bool {
		head.mu.Lock()
		defer head.mu.Unlock()
		return head.ended
	}, time.Second, time.Millisecond)

	_, err := pinnedHead(dispatch)
	require.ErrorIs(t, err, errRequestEnded)
	require.Zero(t, holds.Load())
}

// A dispatch's head resolves once the receipt store has indexed the block of the state its request
// holds. A dispatch whose deadline ends that wait fails, and the request's later dispatches still wait.
func TestHeadWaitsForTheHeldBlockToBeIndexed(t *testing.T) {
	indexed := utils.NewAtomicSend[uint64](6)
	pins := newHeadPins(&testBackend{
		blockNumberUpdates: indexed.Subscribe,
		holdState:          func() (int64, func()) { return 7, func() {} },
	})
	request := t.Context()
	expired, cancel := context.WithTimeout(pins.attach(request), 20*time.Millisecond)
	defer cancel()
	_, err := pinnedHead(expired)
	require.ErrorIs(t, err, context.DeadlineExceeded)

	type resolved struct {
		head utils.Option[int64]
		err  error
	}
	later := make(chan resolved)
	go func() {
		head, err := pinnedHead(pins.attach(request))
		later <- resolved{head: head, err: err}
	}()
	select {
	case <-later:
		t.Fatal("a later dispatch resolved the head before its block was indexed")
	case <-time.After(50 * time.Millisecond):
	}
	indexed.Store(7)
	got := <-later
	require.NoError(t, got.err)
	require.Equal(t, utils.Some(int64(7)), got.head)
}

// requirePinnedHead requires that the dispatch under ctx resolves its request's head to want.
func requirePinnedHead(t *testing.T, ctx context.Context, want int64) {
	t.Helper()
	head, err := pinnedHead(ctx)
	require.NoError(t, err)
	require.Equal(t, utils.Some(want), head)
}

// A subscription stream started by a pinned dispatch follows the backend's head.
func TestStreamContextIsUnpinned(t *testing.T) {
	pins := newHeadPins(&testBackend{blockNumber: func() uint64 { return 7 }})
	ctx := pins.attach(t.Context())
	requirePinnedHead(t, ctx, 7)
	head, err := pinnedHead(streamContext(ctx))
	require.NoError(t, err)
	require.False(t, head.IsPresent())
}
