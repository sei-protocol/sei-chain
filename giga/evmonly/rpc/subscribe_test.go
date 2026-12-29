package rpc

import (
	"context"
	"fmt"
	"math/big"
	"net/http/httptest"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	abevm "github.com/sei-protocol/sei-chain/sei-tendermint/autobahn/evm"

	ethereum "github.com/ethereum/go-ethereum"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
	ethtypes "github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/eth/filters"
	"github.com/ethereum/go-ethereum/ethclient"
	ethrpc "github.com/ethereum/go-ethereum/rpc"
	"github.com/ethereum/go-ethereum/trie"
	"github.com/stretchr/testify/require"

	"github.com/sei-protocol/sei-chain/giga/apphash/receipthash"
	"github.com/sei-protocol/sei-chain/giga/evmonly"
	receiptdb "github.com/sei-protocol/sei-chain/sei-db/receipt_db"
	"github.com/sei-protocol/sei-chain/sei-tendermint/libs/utils"
	"github.com/sei-protocol/sei-chain/sei-tendermint/rpc/coretypes"
)

// gatedBlockReceipts is a receipt store that holds every head render open until it is released, and counts the
// renders that reached it.
type gatedBlockReceipts struct {
	receiptdb.GigaReceiptStore
	reads   atomic.Int64
	release chan struct{}
}

func (s *gatedBlockReceipts) GetBlockReceipts(blockNumber uint64) (utils.Option[[]receipthash.IndexedReceipt], error) {
	s.reads.Add(1)
	<-s.release
	return s.GigaReceiptStore.GetBlockReceipts(blockNumber)
}

// Rendering a head reads the block's receipts and hashes every transaction it executed, so subscribers that
// reach one height together render it once and are handed the same result.
func TestNewHeadsRendersOneHeightOnceForEverySubscriber(t *testing.T) {
	const subscribers = 8
	block, _, _, store := multiTxBlock(t, 7, common.HexToHash("0xabcd"), time.Unix(1_700_000_000, 0))
	gated := &gatedBlockReceipts{GigaReceiptStore: store, release: make(chan struct{})}
	backend := fixedGasLimitBackend(t, 35_000_000, func(context.Context, *coretypes.RequestBlockInfo) (*abevm.EvmBlock, error) {
		return block, nil
	})
	backend.waitForEvmBlock = func(context.Context, int64) (*abevm.EvmBlock, error) { return block, nil }
	api := &subscribeAPI{backend: withStore(backend, gated)}

	var started, finished sync.WaitGroup
	started.Add(subscribers)
	finished.Add(subscribers)
	heads := make([]map[string]any, subscribers)
	errs := make([]error, subscribers)
	for i := range subscribers {
		go func() {
			defer finished.Done()
			started.Done()
			heads[i], errs[i] = api.header(t.Context(), 7)
		}()
	}
	// Every subscriber has reached its call, and the one holding the render cannot return until the gate
	// opens, so a subscriber that reaches the render before then waits on it rather than starting its own.
	// A subscriber still on its way when the gate opens renders its own, which is why the count below allows
	// stragglers rather than demanding exactly one render.
	started.Wait()
	close(gated.release)
	finished.Wait()

	require.Less(t, gated.reads.Load(), int64(subscribers), "subscribers that each rendered the head")
	for i := range subscribers {
		require.NoError(t, errs[i])
		require.Equal(t, heads[0], heads[i])
	}
	require.Equal(t, hexutil.Uint64(43_500), heads[0]["gasUsed"])
}

func subscribeTestHeads(t *testing.T, backend *testBackend, store receiptdb.GigaReceiptStore) (<-chan *ethtypes.Header, ethereum.Subscription, *ethclient.Client) {
	t.Helper()
	backend.blockNumberUpdates = store.Head
	waitForBlock := backend.waitForEvmBlock
	backend.waitForEvmBlock = func(ctx context.Context, height int64) (*abevm.EvmBlock, error) {
		target := utils.Clamp[uint64](height)
		if _, err := store.Head().Wait(ctx, func(latest uint64) bool { return latest >= target }); err != nil {
			return nil, err
		}
		if waitForBlock != nil {
			return waitForBlock(ctx, height)
		}
		return loadBackendBlock(ctx, backend, utils.Some(height))
	}
	handler, err := newHandler(withStore(backend, store), noRPCLimits)
	require.NoError(t, err)
	t.Cleanup(handler.Stop)
	server := httptest.NewServer(websocketHandler(handler))
	t.Cleanup(server.Close)
	client, err := ethclient.DialContext(t.Context(), "ws"+strings.TrimPrefix(server.URL, "http"))
	require.NoError(t, err)
	t.Cleanup(client.Close)
	headers := make(chan *ethtypes.Header, 8)
	sub, err := client.SubscribeNewHead(t.Context(), headers)
	require.NoError(t, err)
	t.Cleanup(sub.Unsubscribe)
	return headers, sub, client
}

// New heads follow receipt publication, without an executed-block notification.
func TestNewHeadsSubscriptionStreamsHeadersOverWebsocket(t *testing.T) {
	block, tx1, tx2, prepared := multiTxBlock(t, 7, common.HexToHash("0xabcd"), time.Unix(1_700_000_000, 0))
	records := heldReceipts(t, prepared, 7)
	store := evmonly.NewMemoryReceiptStore()
	require.NoError(t, store.SetLatestVersion(6))
	backend := fixedGasLimitBackend(t, 35_000_000, func(_ context.Context, req *coretypes.RequestBlockInfo) (*abevm.EvmBlock, error) {
		if req.Height == nil || *req.Height != 7 {
			return nil, fmt.Errorf("unexpected height %v", req.Height)
		}
		return block, nil
	})
	headers, sub, _ := subscribeTestHeads(t, backend, store)
	storeReceipts(t, store, 7, records...)
	select {
	case header := <-headers:
		require.Equal(t, big.NewInt(7), header.Number)
		require.Equal(t, uint64(43_500), header.GasUsed)
		require.Equal(t, uint64(35_000_000), header.GasLimit)
		require.Equal(t, uint64(1_700_000_000), header.Time)
		require.Equal(t, ethtypes.DeriveSha(ethtypes.Transactions{tx1, tx2}, trie.NewStackTrie(nil)), header.TxHash)
	case err := <-sub.Err():
		t.Fatalf("subscription failed: %v", err)
	}
}

func TestNewHeadsCatchesUpFromReceiptHead(t *testing.T) {
	block7, _, _, prepared7 := multiTxBlock(t, 7, common.HexToHash("0xabcd"), time.Unix(1_700_000_000, 0))
	records7 := heldReceipts(t, prepared7, 7)
	tx8, raw8 := testSignedTransactionWithNonce(t, 1)
	sender8, err := ethtypes.Sender(ethtypes.LatestSignerForChainID(big.NewInt(713700)), tx8)
	require.NoError(t, err)
	block8 := &abevm.EvmBlock{
		Hash:   common.HexToHash("0xabce"),
		Height: 8,
		Time:   time.Unix(1_700_000_001, 0),
		Txs:    []abevm.RawTx{raw8},
	}
	store := evmonly.NewMemoryReceiptStore()
	require.NoError(t, store.SetLatestVersion(6))
	backend := fixedGasLimitBackend(t, 35_000_000, func(_ context.Context, req *coretypes.RequestBlockInfo) (*abevm.EvmBlock, error) {
		switch *req.Height {
		case 7:
			return block7, nil
		case 8:
			return block8, nil
		}
		return nil, fmt.Errorf("unexpected height %d", *req.Height)
	})
	headers, sub, _ := subscribeTestHeads(t, backend, store)
	storeReceipts(t, store, 7, records7...)
	storeReceipts(t, store, 8, txReceipt(t, tx8, sender8, 21_000))
	for _, want := range []struct {
		height int64
		gas    uint64
	}{{7, 43_500}, {8, 21_000}} {
		select {
		case header := <-headers:
			require.Equal(t, big.NewInt(want.height), header.Number)
			require.Equal(t, want.gas, header.GasUsed)
		case err := <-sub.Err():
			t.Fatalf("subscription failed: %v", err)
		}
	}
}

func TestNewHeadsWaitsForBlockAfterReceiptPublication(t *testing.T) {
	for _, cancelWhileWaiting := range []bool{false, true} {
		t.Run(fmt.Sprint(cancelWhileWaiting), func(t *testing.T) {
			block, _, _, prepared := multiTxBlock(t, 7, common.Hash{7}, time.Unix(1_700_000_000, 0))
			records := heldReceipts(t, prepared, 7)
			store := evmonly.NewMemoryReceiptStore()
			require.NoError(t, store.SetLatestVersion(6))
			ready := make(chan struct{})
			waiting := make(chan int64, 1)
			stopped := make(chan struct{})
			backend := fixedGasLimitBackend(t, 35_000_000, func(context.Context, *coretypes.RequestBlockInfo) (*abevm.EvmBlock, error) { return block, nil })
			backend.waitForEvmBlock = func(ctx context.Context, height int64) (*abevm.EvmBlock, error) {
				defer close(stopped)
				waiting <- height
				select {
				case <-ready:
					return block, nil
				case <-ctx.Done():
					return nil, ctx.Err()
				}
			}
			headers, sub, _ := subscribeTestHeads(t, backend, store)
			storeReceipts(t, store, 7, records...)
			require.Equal(t, int64(7), <-waiting)
			if cancelWhileWaiting {
				sub.Unsubscribe()
				<-stopped
				return
			}
			close(ready)
			select {
			case header := <-headers:
				require.Equal(t, big.NewInt(7), header.Number)
			case err := <-sub.Err():
				t.Fatalf("subscription failed: %v", err)
			}
		})
	}
}

func TestNewHeadsFailureClosesConnection(t *testing.T) {
	for _, failure := range []string{"load", "receipt read", "encode", "panic"} {
		t.Run(failure, func(t *testing.T) {
			memory := evmonly.NewMemoryReceiptStore()
			require.NoError(t, memory.SetLatestVersion(6))
			var store receiptdb.GigaReceiptStore = memory
			block := &abevm.EvmBlock{Height: 7, Time: time.Unix(1, 0)}
			backend := fixedGasLimitBackend(t, 35_000_000, func(context.Context, *coretypes.RequestBlockInfo) (*abevm.EvmBlock, error) {
				return block, nil
			})
			switch failure {
			case "load":
				backend.waitForEvmBlock = func(context.Context, int64) (*abevm.EvmBlock, error) {
					return nil, fmt.Errorf("block load failed")
				}
			case "receipt read":
				store = failingBlockStatsStore{GigaReceiptStore: memory}
			case "encode":
				block.Time = time.Unix(-1, 0)
			case "panic":
				backend.waitForEvmBlock = func(context.Context, int64) (*abevm.EvmBlock, error) {
					panic("block load panicked")
				}
			}
			_, sub, client := subscribeTestHeads(t, backend, store)
			// An unrelated subscription must also see the connection close.
			logs, err := client.SubscribeFilterLogs(t.Context(), ethereum.FilterQuery{}, make(chan ethtypes.Log))
			require.NoError(t, err)
			defer logs.Unsubscribe()
			require.NoError(t, memory.SetLatestVersion(7))
			require.Error(t, <-sub.Err())
			require.Error(t, <-logs.Err())
		})
	}
}

func TestNewHeadsRejectedOverPlainHTTP(t *testing.T) {
	backend := fixedGasLimitBackend(t, 35_000_000, nil)
	handler, err := newHandler(withStore(backend, evmonly.NewMemoryReceiptStore()), noRPCLimits)
	require.NoError(t, err)
	t.Cleanup(handler.Stop)
	server := httptest.NewServer(handler)
	t.Cleanup(server.Close)
	client, err := ethrpc.DialHTTP(server.URL)
	require.NoError(t, err)
	t.Cleanup(client.Close)

	_, err = client.EthSubscribe(t.Context(), make(chan map[string]any), "newHeads")
	require.ErrorIs(t, err, ethrpc.ErrNotificationsUnsupported)
}

// A subscription context ends when the subscription does, and its watcher exits when the stream
// ends first, so a stream that finishes before eth_unsubscribe leaves no goroutine behind.
func TestSubscriptionContext(t *testing.T) {
	const streams = 50
	for _, tc := range []struct {
		name string
		end  func(subErr chan error, cancel context.CancelFunc)
	}{
		{name: "subscription ends", end: func(subErr chan error, _ context.CancelFunc) { close(subErr) }},
		{name: "stream ends first", end: func(_ chan error, cancel context.CancelFunc) { cancel() }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			before := runtime.NumGoroutine()
			for range streams {
				subErr := make(chan error)
				ctx, cancel := subscriptionContext(t.Context(), subErr)
				tc.end(subErr, cancel)
				<-ctx.Done()
			}
			require.Eventually(t, func() bool { return runtime.NumGoroutine() < before+streams/2 },
				5*time.Second, 10*time.Millisecond, "watchers outlived their streams")
		})
	}
}

func TestSubscriptionLogCriteria(t *testing.T) {
	zero := big.NewInt(0)
	latest := big.NewInt(ethrpc.LatestBlockNumber.Int64())
	earliest := big.NewInt(ethrpc.EarliestBlockNumber.Int64())
	for _, tc := range []struct {
		name string
		crit filters.FilterCriteria
		want filters.FilterCriteria
	}{
		{name: "open-ended", crit: filters.FilterCriteria{FromBlock: zero, ToBlock: latest}, want: filters.FilterCriteria{}},
		{name: "open-ended from earliest", crit: filters.FilterCriteria{FromBlock: earliest, ToBlock: latest}, want: filters.FilterCriteria{}},
		{name: "unknown tag toBlock", crit: filters.FilterCriteria{FromBlock: zero, ToBlock: big.NewInt(-6)}, want: filters.FilterCriteria{FromBlock: zero, ToBlock: big.NewInt(-6)}},
		{name: "earliest toBlock", crit: filters.FilterCriteria{FromBlock: zero, ToBlock: earliest}, want: filters.FilterCriteria{FromBlock: zero, ToBlock: earliest}},
		{name: "numeric toBlock", crit: filters.FilterCriteria{FromBlock: zero, ToBlock: big.NewInt(5)}, want: filters.FilterCriteria{FromBlock: zero, ToBlock: big.NewInt(5)}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			require.Equal(t, tc.want, subscriptionLogCriteria(&tc.crit))
		})
	}
}

// heldReceipts returns the receipts store holds for block height, to write again elsewhere.
func heldReceipts(t *testing.T, store receiptdb.GigaReceiptStore, height uint64) []receipthash.HashableReceipt {
	t.Helper()
	found, err := store.GetBlockReceipts(height)
	require.NoError(t, err)
	held := found.OrPanic("held block")
	receipts := make([]receipthash.HashableReceipt, len(held))
	for i := range held {
		receipts[i] = held[i].Receipt
	}
	return receipts
}
