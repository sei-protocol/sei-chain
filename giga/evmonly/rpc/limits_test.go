package rpc

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ethereum/go-ethereum/common/hexutil"
	ethrpc "github.com/ethereum/go-ethereum/rpc"
	"github.com/gorilla/websocket"
	"github.com/stretchr/testify/require"

	gigaconfig "github.com/sei-protocol/sei-chain/giga/config"
	"github.com/sei-protocol/sei-chain/giga/evmonly"
	"github.com/sei-protocol/sei-chain/giga/evmonly/rpc/rpcerr"
	abevm "github.com/sei-protocol/sei-chain/sei-tendermint/autobahn/evm"
	"github.com/sei-protocol/sei-chain/sei-tendermint/rpc/coretypes"
)

// serveWebsocket serves a handler enforcing limits over WebSocket, returning
// its ws:// URL. It defaults backend to an empty memory receipt store when it has none.
func serveWebsocket(t *testing.T, backend *testBackend, limits gigaconfig.RPCConfig) string {
	t.Helper()
	if backend.store == nil {
		backend.store = evmonly.NewMemoryReceiptStore()
	}
	handler, err := newHandler(backend, limits)
	require.NoError(t, err)
	t.Cleanup(handler.Stop)
	server := httptest.NewServer(websocketHandler(handler))
	t.Cleanup(server.Close)
	return "ws" + strings.TrimPrefix(server.URL, "http")
}

// rpcResponse is one JSON-RPC response as it crosses the wire.
type rpcResponse struct {
	ID     json.RawMessage `json:"id"`
	Result json.RawMessage `json:"result"`
	Error  *struct {
		Code int `json:"code"`
	} `json:"error"`
}

func TestWebsocketSubscriptionLimits(t *testing.T) {
	backend := &testBackend{}
	url := serveWebsocket(t, backend, gigaconfig.RPCConfig{MaxRequestBodyBytes: testRequestBodyBytes, MaxSubscriptionsNewHead: 3, MaxSubscriptionsPerConnection: 2})
	dial := func() *ethrpc.Client {
		client, err := ethrpc.DialWebsocket(t.Context(), url, "")
		require.NoError(t, err)
		t.Cleanup(client.Close)
		return client
	}
	subscribe := func(client *ethrpc.Client) (*ethrpc.ClientSubscription, error) {
		return client.EthSubscribe(t.Context(), make(chan map[string]any), "newHeads")
	}
	// Slots free asynchronously once the server sees the unsubscribe or the
	// closed connection, so a subscription that should fit is retried.
	eventuallySubscribe := func(client *ethrpc.Client) *ethrpc.ClientSubscription {
		var sub *ethrpc.ClientSubscription
		require.Eventually(t, func() bool {
			var err error
			sub, err = subscribe(client)
			return err == nil
		}, 10*time.Second, 10*time.Millisecond)
		return sub
	}

	// A connection is refused past its own cap.
	a := dial()
	a1, err := subscribe(a)
	require.NoError(t, err)
	_, err = subscribe(a)
	require.NoError(t, err)
	_, err = subscribe(a)
	require.ErrorContains(t, err, errConnectionSubscriptionLimit.Error())
	requireErrorCode(t, err, rpcerr.CodeLimitExceeded)

	// Unsubscribing frees a slot on the same connection.
	a1.Unsubscribe()
	eventuallySubscribe(a)

	// The node-wide cap counts every connection's subscriptions.
	b := dial()
	_, err = subscribe(b)
	require.NoError(t, err)
	c := dial()
	_, err = subscribe(c)
	require.ErrorContains(t, err, errNewHeadsSubscriptionLimit.Error())
	requireErrorCode(t, err, rpcerr.CodeLimitExceeded)

	// Closing a connection frees all of its slots: c takes both of a's.
	a.Close()
	eventuallySubscribe(c)
	eventuallySubscribe(c)
	_, err = subscribe(c)
	require.ErrorContains(t, err, errNewHeadsSubscriptionLimit.Error())
}

func TestWebsocketAdmissionTimeout(t *testing.T) {
	for _, tc := range []struct {
		name   string
		limits gigaconfig.RPCConfig
		// wantTimeout is whether a request still being processed exhausts the
		// byte budget, so the connection is closed with rpcerr.CodeLimitExceeded instead of the
		// next request being served.
		wantTimeout bool
	}{
		{name: "disabled byte budget serves the next request", limits: noRPCLimits},
		{
			// The budget is raised to the request size limit, which a connection
			// reserves before reading each frame.
			name: "exhausted byte budget times the connection out",
			limits: gigaconfig.RPCConfig{
				MaxRequestBodyBytes:       testRequestBodyBytes,
				MaxConcurrentRequestBytes: 1,
				WSAdmissionTimeout:        50 * time.Millisecond,
			},
			wantTimeout: true,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			entered := make(chan struct{})
			unblock := make(chan struct{})
			release := sync.OnceFunc(func() { close(unblock) })
			t.Cleanup(release)
			backend := &testBackend{
				blockNumber: func() uint64 { return 42 },
				// eth_chainId stays in flight until the test ends.
				chainID: func() uint64 {
					close(entered)
					<-unblock
					return 713700
				},
			}
			conn, resp, err := websocket.DefaultDialer.DialContext(t.Context(), serveWebsocket(t, backend, tc.limits), nil)
			require.NoError(t, err)
			require.NoError(t, resp.Body.Close())
			t.Cleanup(func() { _ = conn.Close() })

			require.NoError(t, conn.WriteMessage(websocket.TextMessage, []byte(`{"jsonrpc":"2.0","id":1,"method":"eth_chainId"}`)))
			<-entered
			// With the budget exhausted the server may already have closed the
			// connection, so only the served case requires the write to land.
			writeErr := conn.WriteMessage(websocket.TextMessage, []byte(`{"jsonrpc":"2.0","id":2,"method":"eth_blockNumber"}`))
			if !tc.wantTimeout {
				require.NoError(t, writeErr)
			}

			// Far below go-ethereum's 30s default, so only the configured
			// admission timeout can answer in time.
			require.NoError(t, conn.SetReadDeadline(time.Now().Add(10*time.Second)))
			_, raw, err := conn.ReadMessage()
			require.NoError(t, err)
			var got rpcResponse
			require.NoError(t, json.Unmarshal(raw, &got))
			if tc.wantTimeout {
				require.NotNil(t, got.Error, "response %s", raw)
				require.Equal(t, rpcerr.CodeLimitExceeded, got.Error.Code)
				// The connection closes once its in-flight request returns, after
				// delivering that request's answer.
				release()
				_, raw, err = conn.ReadMessage()
				require.NoError(t, err)
				require.NoError(t, json.Unmarshal(raw, &got))
				require.JSONEq(t, `1`, string(got.ID))
				_, _, err = conn.ReadMessage()
				require.Error(t, err, "the connection must close after the timeout")
				return
			}
			require.Nil(t, got.Error, "response %s", raw)
			require.JSONEq(t, `2`, string(got.ID))
			require.JSONEq(t, `"0x2a"`, string(got.Result))
		})
	}
}

func TestBatchLimits(t *testing.T) {
	for _, tc := range []struct {
		name     string
		limits   gigaconfig.RPCConfig
		requests int
		// wantCodes is each response's error code, 0 for a result.
		wantCodes []int
	}{
		{name: "disabled limits serve the whole batch", limits: noRPCLimits, requests: 3, wantCodes: []int{0, 0, 0}},
		{name: "batch at the request limit", limits: gigaconfig.RPCConfig{MaxRequestBodyBytes: testRequestBodyBytes, BatchRequestLimit: 2}, requests: 2, wantCodes: []int{0, 0}},
		// One error answers the whole batch.
		{name: "batch over the request limit", limits: gigaconfig.RPCConfig{MaxRequestBodyBytes: testRequestBodyBytes, BatchRequestLimit: 2}, requests: 3, wantCodes: []int{rpcerr.CodeInvalidRequest}},
		// The response that crosses the size limit is kept; the rest are refused.
		{name: "batch over the response size limit", limits: gigaconfig.RPCConfig{MaxRequestBodyBytes: testRequestBodyBytes, BatchResponseMaxSize: 1}, requests: 3, wantCodes: []int{0, rpcerr.CodeResponseTooLarge, rpcerr.CodeResponseTooLarge}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			backend := &testBackend{blockNumber: func() uint64 { return 42 }, store: evmonly.NewMemoryReceiptStore()}
			handler, err := newHandler(backend, tc.limits)
			require.NoError(t, err)
			t.Cleanup(handler.Stop)
			server := httptest.NewServer(handler)
			t.Cleanup(server.Close)

			batch := make([]map[string]any, tc.requests)
			for i := range batch {
				batch[i] = map[string]any{"jsonrpc": "2.0", "id": i + 1, "method": "eth_blockNumber"}
			}
			body, err := json.Marshal(batch)
			require.NoError(t, err)
			req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, server.URL, bytes.NewReader(body))
			require.NoError(t, err)
			req.Header.Set("Content-Type", "application/json")
			resp, err := http.DefaultClient.Do(req)
			require.NoError(t, err)
			t.Cleanup(func() { _ = resp.Body.Close() })

			var got []rpcResponse
			require.NoError(t, json.NewDecoder(resp.Body).Decode(&got))
			codes := make([]int, len(got))
			for i, r := range got {
				if r.Error != nil {
					codes[i] = r.Error.Code
				}
			}
			require.Equal(t, tc.wantCodes, codes)
		})
	}
}

// paddedBlockNumberRequest returns an eth_blockNumber request exactly size bytes long.
func paddedBlockNumberRequest(t *testing.T, size int) []byte {
	t.Helper()
	const prefix, suffix = `{"jsonrpc":"2.0","id":1,"method":"eth_blockNumber","pad":"`, `"}`
	padding := size - len(prefix) - len(suffix)
	require.GreaterOrEqual(t, padding, 0)
	return []byte(prefix + strings.Repeat("x", padding) + suffix)
}

func TestRequestBodyLimit(t *testing.T) {
	const limit = 512
	for _, tc := range []struct {
		name      string
		websocket bool
		size      int
		wantServe bool
	}{
		{name: "HTTP body at the limit is served", size: limit, wantServe: true},
		{name: "HTTP body over the limit is refused", size: limit + 1},
		{name: "WebSocket message at the limit is served", websocket: true, size: limit, wantServe: true},
		{name: "WebSocket message over the limit closes the connection", websocket: true, size: limit + 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			backend := &testBackend{blockNumber: func() uint64 { return 42 }}
			limits := gigaconfig.RPCConfig{MaxRequestBodyBytes: limit}
			request := paddedBlockNumberRequest(t, tc.size)

			var raw []byte
			if tc.websocket {
				conn, resp, err := websocket.DefaultDialer.DialContext(t.Context(), serveWebsocket(t, backend, limits), nil)
				require.NoError(t, err)
				require.NoError(t, resp.Body.Close())
				t.Cleanup(func() { _ = conn.Close() })
				require.NoError(t, conn.WriteMessage(websocket.TextMessage, request))
				require.NoError(t, conn.SetReadDeadline(time.Now().Add(10*time.Second)))
				_, raw, err = conn.ReadMessage()
				if !tc.wantServe {
					require.True(t, websocket.IsCloseError(err, websocket.CloseMessageTooBig), "got %v", err)
					return
				}
				require.NoError(t, err)
			} else {
				backend.store = evmonly.NewMemoryReceiptStore()
				handler, err := newHandler(backend, limits)
				require.NoError(t, err)
				t.Cleanup(handler.Stop)
				server := httptest.NewServer(handler)
				t.Cleanup(server.Close)
				req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, server.URL, bytes.NewReader(request))
				require.NoError(t, err)
				req.Header.Set("Content-Type", "application/json")
				resp, err := http.DefaultClient.Do(req)
				require.NoError(t, err)
				t.Cleanup(func() { _ = resp.Body.Close() })
				if !tc.wantServe {
					require.Equal(t, http.StatusRequestEntityTooLarge, resp.StatusCode)
					return
				}
				require.Equal(t, http.StatusOK, resp.StatusCode)
				raw, err = io.ReadAll(resp.Body)
				require.NoError(t, err)
			}

			var got rpcResponse
			require.NoError(t, json.Unmarshal(raw, &got))
			require.Nil(t, got.Error, "response %s", raw)
			require.JSONEq(t, `"0x2a"`, string(got.Result))
		})
	}
}

func TestStartLimitsHTTPConnections(t *testing.T) {
	for _, tc := range []struct {
		name           string
		maxConnections int
		wantSecondWait bool
	}{
		{name: "a second connection waits for the first to close", maxConnections: 1, wantSecondWait: true},
		{name: "zero disables the limit", maxConnections: 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			backend := &testBackend{blockNumber: func() uint64 { return 42 }, store: evmonly.NewMemoryReceiptStore()}
			server, err := Start(backend, 0, 0, gigaconfig.RPCConfig{MaxRequestBodyBytes: testRequestBodyBytes, MaxHTTPConnections: tc.maxConnections})
			require.NoError(t, err)
			t.Cleanup(server.Stop)
			go func() { _ = server.Serve(t.Context()) }()
			url := "http://" + server.listener.Addr().String()
			// Each client keeps its own connection alive, so one holds one of the listener's slots.
			dial := func() (*ethrpc.Client, *http.Transport) {
				transport := &http.Transport{}
				client, err := ethrpc.DialOptions(t.Context(), url, ethrpc.WithHTTPClient(&http.Client{Transport: transport}))
				require.NoError(t, err)
				return client, transport
			}
			blockNumber := func(ctx context.Context, client *ethrpc.Client) error {
				var got hexutil.Uint64
				err := client.CallContext(ctx, &got, "eth_blockNumber")
				if err == nil {
					require.Equal(t, hexutil.Uint64(42), got)
				}
				return err
			}

			first, firstTransport := dial()
			require.NoError(t, blockNumber(t.Context(), first))

			// The capped listener never accepts the second connection while the first is open, so
			// the request on it runs out its deadline rather than being refused.
			ctx, cancel := context.WithTimeout(t.Context(), 200*time.Millisecond)
			defer cancel()
			second, secondTransport := dial()
			defer secondTransport.CloseIdleConnections()
			err = blockNumber(ctx, second)
			if !tc.wantSecondWait {
				require.NoError(t, err)
				firstTransport.CloseIdleConnections()
				return
			}
			require.Error(t, err)

			firstTransport.CloseIdleConnections()
			third, thirdTransport := dial()
			t.Cleanup(thirdTransport.CloseIdleConnections)
			require.NoError(t, blockNumber(t.Context(), third))
		})
	}
}

// read_timeout is what frees a connection whose body never arrives. ReadHeaderTimeout stops
// applying once the headers are in, so without it such a connection holds one of the listener's
// slots for good and a few of them lock every other client out.
func TestStartReadTimeoutFreesAConnectionWhoseBodyNeverArrives(t *testing.T) {
	const readTimeout = 150 * time.Millisecond
	backend := &testBackend{blockNumber: func() uint64 { return 42 }, store: evmonly.NewMemoryReceiptStore()}
	limits := gigaconfig.RPCConfig{MaxRequestBodyBytes: testRequestBodyBytes, MaxHTTPConnections: 1, ReadTimeout: readTimeout}
	server, err := Start(backend, 0, 0, limits)
	require.NoError(t, err)
	t.Cleanup(server.Stop)
	go func() { _ = server.Serve(t.Context()) }()
	addr := server.listener.Addr().String()

	// One answered request, so the connection is known to hold the listener's only slot.
	stalled, err := net.Dial("tcp", addr)
	require.NoError(t, err)
	defer stalled.Close()
	call := `{"jsonrpc":"2.0","id":1,"method":"eth_blockNumber"}`
	_, err = fmt.Fprintf(stalled, "POST / HTTP/1.1\r\nHost: %s\r\nContent-Type: application/json\r\nContent-Length: %d\r\n\r\n%s", addr, len(call), call)
	require.NoError(t, err)
	response, err := http.ReadResponse(bufio.NewReader(stalled), nil)
	require.NoError(t, err)
	require.Equal(t, http.StatusOK, response.StatusCode)
	require.NoError(t, response.Body.Close())

	// A second request on it announces a body that never arrives.
	_, err = fmt.Fprintf(stalled, "POST / HTTP/1.1\r\nHost: %s\r\nContent-Type: application/json\r\nContent-Length: 64\r\n\r\n", addr)
	require.NoError(t, err)

	client, err := ethrpc.DialHTTP("http://" + addr)
	require.NoError(t, err)
	ctx, cancel := context.WithTimeout(t.Context(), 20*readTimeout)
	defer cancel()
	var got hexutil.Uint64
	require.NoError(t, client.CallContext(ctx, &got, "eth_blockNumber"), "the stalled connection never released its slot")
	require.Equal(t, hexutil.Uint64(42), got)
}

// read_timeout bounds reading the request body and nothing after it. Left on the connection it would also
// cancel the request context, cutting short every method allowed to run longer than it.
func TestStartReadTimeoutLeavesALongMethodToFinish(t *testing.T) {
	const readTimeout = 100 * time.Millisecond
	backend := fixedGasLimitBackend(t, 35_000_000, func(ctx context.Context, _ *coretypes.RequestBlockInfo) (*abevm.EvmBlock, error) {
		// A method that outlasts the read deadline, and that reports its context being cancelled.
		select {
		case <-time.After(4 * readTimeout):
			return &abevm.EvmBlock{Height: 1, Time: time.Unix(1_700_000_000, 0)}, nil
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	})
	backend.blockNumber = func() uint64 { return 1 }
	backend.store = evmonly.NewMemoryReceiptStore()
	server, err := Start(backend, 0, 0, gigaconfig.RPCConfig{MaxRequestBodyBytes: testRequestBodyBytes, ReadTimeout: readTimeout})
	require.NoError(t, err)
	t.Cleanup(server.Stop)
	go func() { _ = server.Serve(t.Context()) }()

	client, err := ethrpc.DialHTTP("http://" + server.listener.Addr().String())
	require.NoError(t, err)
	var got map[string]any

	require.NoError(t, client.CallContext(t.Context(), &got, "eth_getBlockByNumber", "0x1", false))
	require.Equal(t, "0x1", got["number"])
}

// write_timeout bounds how long one exchange may hold its connection, and with it the response the
// connection keeps in memory: net/http stops the write at it, and go-ethereum ends the method just before.
func TestStartWriteTimeoutEndsALongExchange(t *testing.T) {
	const writeTimeout = 300 * time.Millisecond
	for _, tc := range []struct {
		name         string
		writeTimeout time.Duration
		wantErr      bool
	}{
		{name: "an exchange past the timeout gets no answer", writeTimeout: writeTimeout, wantErr: true},
		{name: "zero disables the timeout", writeTimeout: 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			backend := &testBackend{
				blockNumber: func() uint64 {
					time.Sleep(3 * writeTimeout)
					return 42
				},
				store: evmonly.NewMemoryReceiptStore(),
			}
			server, err := Start(backend, 0, 0, gigaconfig.RPCConfig{MaxRequestBodyBytes: testRequestBodyBytes, WriteTimeout: tc.writeTimeout})
			require.NoError(t, err)
			t.Cleanup(server.Stop)
			go func() { _ = server.Serve(t.Context()) }()

			client, err := ethrpc.DialHTTP("http://" + server.listener.Addr().String())
			require.NoError(t, err)
			var got hexutil.Uint64
			err = client.CallContext(t.Context(), &got, "eth_blockNumber")

			if tc.wantErr {
				require.Error(t, err)
				return
			}
			require.NoError(t, err)
			require.Equal(t, hexutil.Uint64(42), got)
		})
	}
}

func TestStartLimitsWebsocketConnections(t *testing.T) {
	for _, tc := range []struct {
		name           string
		maxConnections int
		wantSecondWait bool
	}{
		{name: "a second connection waits for the first to close", maxConnections: 1, wantSecondWait: true},
		{name: "zero disables the limit", maxConnections: 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			backend := &testBackend{blockNumber: func() uint64 { return 42 }, store: evmonly.NewMemoryReceiptStore()}
			server, err := Start(backend, 0, 0, gigaconfig.RPCConfig{MaxRequestBodyBytes: testRequestBodyBytes, MaxWSConnections: tc.maxConnections})
			require.NoError(t, err)
			t.Cleanup(server.Stop)
			go func() { _ = server.Serve(t.Context()) }()
			url := "ws://" + server.wsListener.Addr().String()
			blockNumber := func(client *ethrpc.Client) {
				var got hexutil.Uint64
				require.NoError(t, client.CallContext(t.Context(), &got, "eth_blockNumber"))
				require.Equal(t, hexutil.Uint64(42), got)
			}

			first, err := ethrpc.DialWebsocket(t.Context(), url, "")
			require.NoError(t, err)
			blockNumber(first)

			// The capped listener never accepts the second connection while the
			// first is open, so its handshake runs out the dial deadline.
			ctx, cancel := context.WithTimeout(t.Context(), 200*time.Millisecond)
			defer cancel()
			second, err := ethrpc.DialWebsocket(ctx, url, "")
			if !tc.wantSecondWait {
				require.NoError(t, err)
				blockNumber(second)
				second.Close()
				first.Close()
				return
			}
			require.Error(t, err)

			first.Close()
			third, err := ethrpc.DialWebsocket(t.Context(), url, "")
			require.NoError(t, err)
			t.Cleanup(third.Close)
			blockNumber(third)
		})
	}
}
