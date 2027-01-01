// Package rpc serves the minimal JSON-RPC surface for the EVM-only executor.
package rpc

import (
	"bytes"
	"compress/gzip"
	"context"
	"errors"
	"fmt"
	"io"
	"math/big"
	"net"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core"
	ethtypes "github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/core/vm"
	"github.com/ethereum/go-ethereum/eth/filters"
	"github.com/ethereum/go-ethereum/params"
	ethrpc "github.com/ethereum/go-ethereum/rpc"
	"github.com/holiman/uint256"
	"github.com/sei-protocol/seilog"
	"golang.org/x/net/netutil"

	"github.com/sei-protocol/sei-chain/giga/apphash/receipthash"
	gigaconfig "github.com/sei-protocol/sei-chain/giga/config"
	"github.com/sei-protocol/sei-chain/ratelimiter"
	"github.com/sei-protocol/sei-chain/sei-db/receipt_db/logfilter"
	receipttypes "github.com/sei-protocol/sei-chain/sei-db/receipt_db/types"
	abevm "github.com/sei-protocol/sei-chain/sei-tendermint/autobahn/evm"
	atypes "github.com/sei-protocol/sei-chain/sei-tendermint/autobahn/types"
	"github.com/sei-protocol/sei-chain/sei-tendermint/libs/utils"
)

const shutdownWait = 5 * time.Second

// deadlinePlane is the plane label this server's exceeded method deadlines are recorded under.
const deadlinePlane = "evmonly"

// wsAllowedOrigins accepts WebSocket upgrades from any Origin header. WebSocket
// is exempt from the browser same-origin policy, so this is the only origin
// gate on the listener.
var wsAllowedOrigins = []string{"*"}

var logger = seilog.NewLogger("giga", "evmonly", "rpc")

// Backend submits transactions and reads EVM state and finalized blocks.
type Backend interface {
	// BlockByNumber returns a finalized block, using the latest servable height when omitted.
	// Future heights return None; non-positive and pruned heights return abevm.ErrPruned.
	BlockByNumber(ctx context.Context, height utils.Option[int64]) (utils.Option[*abevm.EvmBlock], error)
	BlockByHash(ctx context.Context, hash common.Hash) (utils.Option[*abevm.EvmBlock], error)
	InsertTx(ctx context.Context, input abevm.RawTx) (common.Hash, error)
	EvmBalanceAt(address common.Address, height int64) (uint256.Int, error)
	// EvmHoldState holds the most recently committed EVM state, which the *At methods read at its
	// height until release is called, and returns that height.
	EvmHoldState() (height int64, release func())
	EvmBaseFee() *big.Int
	// EvmNextBaseFee returns the base fee the block after the most recently committed one runs at.
	EvmNextBaseFee() *big.Int
	// EvmBlockContext returns the block context block executed at, with BLOCKHASH reading earlier
	// blocks' hashes from state, the state before the block or any state within it. A nil state
	// answers only the parent's hash.
	EvmBlockContext(block abevm.BlockRef, state vm.StateDB) (vm.BlockContext, error)
	// EvmBlockNumber returns the receipt-indexed EVM block head and its updates.
	EvmBlockNumber() utils.AtomicRecv[uint64]
	// HighestFinalizedBlock returns the highest block this node holds proof of finality for, which
	// EvmBlockNumber trails while the node executes and indexes the blocks up to it.
	HighestFinalizedBlock() int64
	// Epoch returns the epoch this node is processing blocks in.
	Epoch() *atypes.Epoch
	// EvmWaitForBlock waits for a queryable block at height, returning pruning or cancellation errors.
	EvmWaitForBlock(ctx context.Context, height int64) (*abevm.EvmBlock, error)
	// GenesisInitialHeight returns the height of the chain's first block, or 0 when unknown.
	GenesisInitialHeight() int64
	// PeerCount returns the number of remote nodes this node exchanges blocks with.
	PeerCount() int
	// EvmCallAt executes msg as a read-only call against the committed EVM state after block, in
	// the context that block executed at, with overrides applied.
	EvmCallAt(ctx context.Context, msg *core.Message, block abevm.BlockRef, overrides abevm.CallOverrides) (*core.ExecutionResult, error)
	EvmChainConfig() *params.ChainConfig
	EvmChainID() uint64
	EvmCodeAt(address common.Address, height int64) ([]byte, error)
	// EvmEstimateGasAt returns the lowest gas limit that lets msg succeed against the committed
	// EVM state after block with overrides applied, and any revert data if it still fails at
	// gasCap.
	EvmEstimateGasAt(ctx context.Context, msg *core.Message, gasCap uint64, block abevm.BlockRef, overrides abevm.CallOverrides) (uint64, []byte, error)
	// EvmEstimateGasAfterCallsAt returns what EvmEstimateGasAt returns for msg with overrides and
	// then calls applied to the committed state after block first, in order.
	EvmEstimateGasAfterCallsAt(ctx context.Context, calls []*core.Message, msg *core.Message, gasCap uint64, block abevm.BlockRef, overrides abevm.CallOverrides) (uint64, []byte, error)
	// EvmCreateAccessListAt returns the access list msg touches against the committed state after
	// block, in the context that block executed at, and the result of executing msg with that list.
	EvmCreateAccessListAt(ctx context.Context, msg *core.Message, block abevm.BlockRef) (ethtypes.AccessList, *core.ExecutionResult, error)
	EvmGasLimit() uint64
	// EvmMinGasPrice returns the minimum effective gas price this application admits a
	// transaction at.
	EvmMinGasPrice() *big.Int
	EvmStorageAt(address common.Address, key common.Hash, height int64) (common.Hash, error)
	// EvmStateAt returns the committed EVM state after height and the function that releases it.
	EvmStateAt(ctx context.Context, height int64) (vm.SeiStateDB, func(), error)
	// EvmStateBeforeTx returns the EVM state the transaction at index len(txs) of block executed
	// against, and the function that releases it.
	EvmStateBeforeTx(ctx context.Context, block abevm.BlockRef, txs []abevm.RawTx) (vm.SeiStateDB, func(), error)
	EvmNonceAt(address common.Address, height int64) (uint64, error)
	// EvmPendingNonce returns the next nonce of the address, counting the txs that
	// the node's mempool or the sender's lane admitted.
	EvmPendingNonce(ctx context.Context, address common.Address) (uint64, error)

	// GetBlockReceipts returns a block's receipts in execution order. A block that executed no
	// transactions returns Some(empty); a block whose receipts are not held returns None.
	GetBlockReceipts(ctx context.Context, blockNumber uint64) (utils.Option[[]receipthash.IndexedReceipt], error)
	// BlockBloom returns the union of the block's log blooms.
	BlockBloom(ctx context.Context, number uint64) (ethtypes.Bloom, error)
	// GetBlockStats returns the aggregate stats of the block's receipts, or receiptdb.ErrNotFound when
	// they are not held.
	GetBlockStats(ctx context.Context, blockNumber uint64) (receipttypes.BlockStats, error)
	// BlockStatsRange returns the available blocks in [from, to] with the requested reward percentiles.
	BlockStatsRange(ctx context.Context, from, to uint64, percentiles []float64, fallback *big.Int) (map[uint64]receipttypes.BlockStats, error)
	// LatestReceiptVersion is the highest block whose receipts are queryable.
	LatestReceiptVersion() uint64
	// ReceiptHead observes the highest block whose receipts are queryable.
	ReceiptHead() utils.AtomicRecv[uint64]
	// EarliestBlock returns the lowest block whose receipts and logs are held, or 0 when none has
	// been pruned.
	EarliestBlock(ctx context.Context) uint64
	// FilterLogs returns the logs in [fromBlock, toBlock] that crit matches, charging budget per
	// matched log; nil disables query caps. A block whose logs are not held fails it with
	// receiptdb.ErrLogRangePruned or receiptdb.ErrLogRangeNotIndexed.
	FilterLogs(ctx context.Context, fromBlock uint64, toBlock uint64, crit filters.FilterCriteria, budget *logfilter.LogBudget) ([]*ethtypes.Log, error)
	// TransactionByHash returns the transaction with hash and its place in the chain, or None when
	// no finalized block holds it.
	TransactionByHash(ctx context.Context, hash common.Hash) (utils.Option[*receipttypes.Transaction], error)
	// TransactionReceipt returns the receipt of the transaction with hash, or None when no finalized
	// block holds it.
	TransactionReceipt(ctx context.Context, hash common.Hash) (utils.Option[*receipttypes.Receipt], error)
}

// Server serves the EVM-only JSON-RPC API over HTTP and over WebSocket.
type Server struct {
	listener   net.Listener
	http       *http.Server
	wsListener net.Listener
	ws         *http.Server
	rpc        *ethrpc.Server
}

// Start binds the EVM-only JSON-RPC HTTP listener on port and WebSocket listener on wsPort, on
// all interfaces, and returns their server enforcing limits.
func Start(backend Backend, port int, wsPort int, limits gigaconfig.RPCConfig) (*Server, error) {
	rpcServer, err := newHandler(backend, limits)
	if err != nil {
		return nil, err
	}
	listenAddress := fmt.Sprintf("0.0.0.0:%d", port)
	listener, err := (&net.ListenConfig{}).Listen(context.Background(), "tcp", listenAddress)
	if err != nil {
		rpcServer.Stop()
		return nil, fmt.Errorf("listen for EVM-only RPC on %s: %w", listenAddress, err)
	}
	wsListenAddress := fmt.Sprintf("0.0.0.0:%d", wsPort)
	wsListener, err := (&net.ListenConfig{}).Listen(context.Background(), "tcp", wsListenAddress)
	if err != nil {
		_ = listener.Close()
		rpcServer.Stop()
		return nil, fmt.Errorf("listen for EVM-only WebSocket RPC on %s: %w", wsListenAddress, err)
	}
	if limits.MaxHTTPConnections > 0 {
		listener = netutil.LimitListener(listener, limits.MaxHTTPConnections)
	}
	if limits.MaxWSConnections > 0 {
		// Each WebSocket connection is hijacked and held with its own goroutine
		// until the peer disconnects.
		wsListener = netutil.LimitListener(wsListener, limits.MaxWSConnections)
	}
	return &Server{
		listener: listener,
		http: &http.Server{
			Handler:           httpHandler(rpcServer, limits.MaxRequestBodyBytes),
			ReadHeaderTimeout: 5 * time.Second,
			// Without it a body that never arrives holds one of MaxHTTPConnections' slots for good.
			// It does not bound the method that follows: net/http drops this deadline once the
			// body is in, so only reading the request is measured against it.
			ReadTimeout: limits.ReadTimeout,
			// A response is encoded in full before it is written, and stays in memory for as long
			// as the write takes, so a client that stops reading holds it until this deadline.
			WriteTimeout: limits.WriteTimeout,
			IdleTimeout:  limits.IdleTimeout,
		},
		wsListener: wsListener,
		ws: &http.Server{
			// No write or idle deadline: a WebSocket connection is hijacked after the handshake,
			// and a deadline set here would outlive net/http's management of the connection. The
			// WebSocket codec sets its own per-message write deadline.
			Handler:           websocketHandler(rpcServer),
			ReadHeaderTimeout: 5 * time.Second,
		},
		rpc: rpcServer,
	}, nil
}

// httpHandler returns the handler the HTTP listener serves rpcServer's methods through, accepting
// request bodies of up to maxBodyBytes once decompressed.
func httpHandler(rpcServer *ethrpc.Server, maxBodyBytes int) http.Handler {
	return decompressGzipBodies(rpcServer, maxBodyBytes)
}

// headPinKey is the context key of the servable head a method dispatch is pinned to.
type headPinKey struct{}

// errRequestEnded fails a dispatch that needs its request's head after the request has ended.
var errRequestEnded = errors.New("the request has ended")

// headPins gives the method dispatches of one request (an HTTP request, or a WebSocket message
// or batch) one servable head, which current-state tags in the request resolve to.
type headPins struct {
	backend Backend

	mu       sync.Mutex
	requests map[<-chan struct{}]*requestHead
}

// newHeadPins returns headPins holding each request's head from backend.
func newHeadPins(backend Backend) *headPins {
	return &headPins{backend: backend, requests: map[<-chan struct{}]*requestHead{}}
}

// attach returns ctx, the context of a method dispatch, carrying the head of its request. A dispatch
// whose context never ends carries none.
func (p *headPins) attach(ctx context.Context) context.Context {
	head, ok := p.requestHead(ctx)
	if !ok {
		return ctx
	}
	return context.WithValue(ctx, headPinKey{}, head)
}

// requestHead returns the head of the request whose dispatch runs under ctx, creating it on the
// request's first dispatch and ending it once the request ends. It returns false for a ctx that
// never ends.
func (p *headPins) requestHead(ctx context.Context) (*requestHead, bool) {
	// The RPC server runs the dispatches of a request, and no others, under a cancelable context it
	// cancels when the request ends, so that context's Done channel identifies the request.
	done := ctx.Done()
	if done == nil {
		return nil, false
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	head, ok := p.requests[done]
	if !ok {
		head = &requestHead{backend: p.backend}
		p.requests[done] = head
		context.AfterFunc(ctx, func() { p.end(done) })
	}
	return head, true
}

// end ends the head of the request done identifies.
func (p *headPins) end(done <-chan struct{}) {
	p.mu.Lock()
	head := p.requests[done]
	delete(p.requests, done)
	p.mu.Unlock()
	head.end()
}

// requestHead is one request's servable head: the height of the committed state the request holds
// from the first time a dispatch in it needs the head until the request ends.
type requestHead struct {
	backend Backend

	mu      sync.Mutex
	held    bool
	ended   bool
	height  int64
	release func()
}

// load returns the head once the receipt store has indexed its block, holding the most recently
// committed state on the request's first call. It fails when ctx ends before the block is indexed,
// and once the request has ended.
func (h *requestHead) load(ctx context.Context) (int64, error) {
	height, err := h.hold()
	if err != nil {
		return 0, err
	}
	// Block lookups at the head read the receipt store, which indexes a block apart from its state
	// commit. Each dispatch waits under its own deadline, so one cut short leaves the others waiting.
	if err := h.awaitIndexed(ctx, height); err != nil {
		return 0, err
	}
	return height, nil
}

// awaitIndexed waits until the receipt store has indexed block height, failing when ctx ends first,
// and records how long it waited.
func (h *requestHead) awaitIndexed(ctx context.Context, height int64) error {
	start := time.Now()
	target := utils.Clamp[uint64](height)
	_, err := h.backend.EvmBlockNumber().Wait(ctx, func(indexed uint64) bool { return indexed >= target })
	headMetrics.receiptWait.Record(ctx, time.Since(start).Seconds())
	return err
}

// hold returns the height of the state the request holds, holding the most recently committed state
// on the first call. It fails once the request has ended.
func (h *requestHead) hold() (int64, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.ended {
		return 0, errRequestEnded
	}
	if !h.held {
		var release func()
		h.height, release = h.backend.EvmHoldState()
		h.release = headMetrics.holds.track(release)
		h.held = true
	}
	return h.height, nil
}

// end releases the state the request holds, and keeps a later load from holding any.
func (h *requestHead) end() {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.ended = true
	if h.held {
		h.release()
	}
}

// unpinned returns ctx without a pinned head, so current-state tags resolve to the backend's head.
func unpinned(ctx context.Context) context.Context {
	return context.WithValue(ctx, headPinKey{}, nil)
}

// decompressGzipBodies serves a request with a gzip-encoded body through next with that body
// decompressed. It rejects a body that is not gzip, and one larger than maxBodyBytes either
// compressed or decompressed.
func decompressGzipBodies(next http.Handler, maxBodyBytes int) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !strings.EqualFold(strings.TrimSpace(r.Header.Get("Content-Encoding")), "gzip") {
			next.ServeHTTP(w, r)
			return
		}
		body, err := readGzipBody(http.MaxBytesReader(w, r.Body, int64(maxBodyBytes)), maxBodyBytes)
		var tooLarge *http.MaxBytesError
		switch {
		case errors.Is(err, errGzipBodyTooLarge) || errors.As(err, &tooLarge):
			http.Error(w, fmt.Sprintf("gzip request body exceeds %d bytes", maxBodyBytes), http.StatusRequestEntityTooLarge)
			return
		case err != nil:
			http.Error(w, fmt.Sprintf("invalid gzip request body: %v", err), http.StatusBadRequest)
			return
		}
		decompressed := r.Clone(r.Context())
		decompressed.Header.Del("Content-Encoding")
		decompressed.Body = io.NopCloser(bytes.NewReader(body))
		decompressed.ContentLength = int64(len(body))
		next.ServeHTTP(w, decompressed)
	})
}

// errGzipBodyTooLarge reports a gzip request body that decompresses to more than the body limit.
var errGzipBodyTooLarge = errors.New("gzip request body too large")

// readGzipBody returns the decompressed contents of the gzip stream compressed, or
// errGzipBodyTooLarge when they exceed maxBytes.
func readGzipBody(compressed io.Reader, maxBytes int) ([]byte, error) {
	gz, err := gzip.NewReader(compressed)
	if err != nil {
		return nil, err
	}
	defer func() { _ = gz.Close() }()
	// One byte past the limit tells a body that ends at the limit from one that runs past it.
	body, err := io.ReadAll(io.LimitReader(gz, int64(maxBytes)+1))
	if err != nil {
		return nil, err
	}
	if len(body) > maxBytes {
		return nil, errGzipBodyTooLarge
	}
	return body, nil
}

// pinnedHead returns the servable head the request carrying ctx pins, if any. It fails when the
// pinned head cannot be served to ctx.
func pinnedHead(ctx context.Context) (utils.Option[int64], error) {
	head, ok := ctx.Value(headPinKey{}).(*requestHead)
	if !ok {
		return utils.None[int64](), nil
	}
	height, err := head.load(ctx)
	if err != nil {
		return utils.None[int64](), err
	}
	return utils.Some(height), nil
}

// committedHead returns the servable head the request carrying ctx pins, or else backend's. It fails
// when the pinned head cannot be served to ctx.
func committedHead(ctx context.Context, backend Backend) (int64, error) {
	head, err := pinnedHead(ctx)
	if err != nil {
		return 0, err
	}
	if height, ok := head.Get(); ok {
		return height, nil
	}
	return utils.Clamp[int64](backend.EvmBlockNumber().Load()), nil
}

// receiptHead returns the highest block whose receipts are queryable, capped at the head the request
// carrying ctx pins. It fails when the pinned head cannot be served to ctx.
func receiptHead(ctx context.Context, backend Backend) (int64, error) {
	head, err := pinnedHead(ctx)
	if err != nil {
		return 0, err
	}
	// Read after the pinned head's block is indexed, so the cap cannot fall below the pinned head.
	latest := utils.Clamp[int64](backend.LatestReceiptVersion())
	if pinned, ok := head.Get(); ok {
		latest = min(latest, pinned)
	}
	return latest, nil
}

// websocketHandler upgrades incoming connections to WebSocket and serves the
// same JSON-RPC methods as the HTTP listener over them.
func websocketHandler(rpcServer *ethrpc.Server) http.Handler {
	return rpcServer.WebsocketHandler(wsAllowedOrigins)
}

func newHandler(backend Backend, limits gigaconfig.RPCConfig) (*ethrpc.Server, error) {
	deadlines, err := limits.DeadlineConfig()
	if err != nil {
		return nil, err
	}
	rpcServer := ethrpc.NewServer()
	rpcServer.SetDeadlineHook(dispatchHook(ratelimiter.NewDeadlineEnforcer(deadlines), newHeadPins(backend)))
	rpcServer.SetBatchLimits(limits.BatchRequestLimit, limits.BatchResponseMaxSize)
	rpcServer.SetHTTPBodyLimit(limits.MaxRequestBodyBytes)
	rpcServer.SetReadLimits(int64(limits.MaxRequestBodyBytes))
	rpcServer.SetWSConcurrentRequestBytes(limits.MaxConcurrentRequestBytes)
	rpcServer.SetWSAdmissionTimeout(limits.WSAdmissionTimeout)
	if err := rpcServer.RegisterName("eth", newSendAPI(backend, limits.MaxConcurrentSendCalls)); err != nil {
		return nil, fmt.Errorf("register EVM-only send RPC: %w", err)
	}
	if err := rpcServer.RegisterName("eth", &txAPI{backend: backend}); err != nil {
		return nil, fmt.Errorf("register EVM-only transaction RPC: %w", err)
	}
	if err := rpcServer.RegisterName("eth", &stateAPI{backend: backend}); err != nil {
		return nil, fmt.Errorf("register EVM-only state RPC: %w", err)
	}
	if err := rpcServer.RegisterName("eth", &infoAPI{backend: backend, startingBlock: backend.EvmBlockNumber().Load()}); err != nil {
		return nil, fmt.Errorf("register EVM-only info RPC: %w", err)
	}
	blocks := &blockAPI{backend: backend}
	overrides := newOverrideLimits(limits)
	simulations := newSimulationLimiter(limits.MaxConcurrentSimulationCalls)
	if err := rpcServer.RegisterName("eth", &callAPI{backend: backend, limits: overrides, simulations: simulations}); err != nil {
		return nil, fmt.Errorf("register EVM-only call RPC: %w", err)
	}
	estimates := &estimateAPI{
		backend:     backend,
		limits:      overrides,
		simulations: simulations,
		afterCalls:  newEstimateAfterCallsLimiter(limits.MaxConcurrentSimulationCalls),
		maxCalls:    limits.MaxEstimateGasCalls,
	}
	if err := rpcServer.RegisterName("eth", estimates); err != nil {
		return nil, fmt.Errorf("register EVM-only estimate RPC: %w", err)
	}
	if err := rpcServer.RegisterName("eth", blocks); err != nil {
		return nil, fmt.Errorf("register EVM-only block RPC: %w", err)
	}
	logs := &filterAPI{
		backend:              backend,
		filters:              newFilterRegistry(limits.FilterTimeout, limits.MaxFilters),
		maxBlockFilterHashes: limits.MaxBlockFilterHashes,
	}
	if err := rpcServer.RegisterName("eth", logs); err != nil {
		return nil, fmt.Errorf("register EVM-only filter RPC: %w", err)
	}
	if err := rpcServer.RegisterName("debug", newDebugAPI(backend, limits)); err != nil {
		return nil, fmt.Errorf("register EVM-only debug RPC: %w", err)
	}
	if err := rpcServer.RegisterName("net", &netAPI{backend: backend}); err != nil {
		return nil, fmt.Errorf("register EVM-only net RPC: %w", err)
	}
	if err := rpcServer.RegisterName("web3", &web3API{}); err != nil {
		return nil, fmt.Errorf("register EVM-only web3 RPC: %w", err)
	}
	subscriptions := newSubscriptionLimiter(limits.MaxSubscriptionsNewHead, limits.MaxSubscriptionsLogs, limits.MaxSubscriptionsPerConnection)
	if err := rpcServer.RegisterName("eth", &subscribeAPI{backend: backend, logs: logs, limits: subscriptions}); err != nil {
		return nil, fmt.Errorf("register EVM-only subscription RPC: %w", err)
	}
	return rpcServer, nil
}

// dispatchHook pins each method dispatch to its request's head from pins, bounds it by enforcer's
// deadline for that method, and records the dispatches that exceed it.
func dispatchHook(enforcer *ratelimiter.DeadlineEnforcer, pins *headPins) ethrpc.DeadlineHook {
	return func(ctx context.Context, method string) (context.Context, context.CancelFunc) {
		// Pinned first: the request is identified by the context the server hands the dispatch,
		// not by the one the deadline derives from it.
		return enforcer.WithDeadlineAndRecord(pins.attach(ctx), deadlinePlane, method)
	}
}

// Serve handles HTTP and WebSocket requests until either listener stops or
// ctx is canceled.
func (s *Server) Serve(ctx context.Context) error {
	logger.Info("Starting Autobahn EVM-only RPC server", "laddr", s.listener.Addr(), "ws_laddr", s.wsListener.Addr())
	errs := make(chan error, 2)
	go func() { errs <- s.http.Serve(s.listener) }()
	go func() { errs <- s.ws.Serve(s.wsListener) }()
	err := <-errs
	if errors.Is(err, http.ErrServerClosed) && ctx.Err() != nil {
		return ctx.Err()
	}
	return err
}

// Addr returns the address the HTTP JSON-RPC listener is bound to.
func (s *Server) Addr() net.Addr {
	return s.listener.Addr()
}

// Stop closes the EVM-only JSON-RPC listener and active server.
func (s *Server) Stop() {
	s.rpc.Stop()
	ctx, cancel := context.WithTimeout(context.Background(), shutdownWait)
	defer cancel()
	if err := s.http.Shutdown(ctx); err != nil {
		logger.Error("EVM-only RPC graceful shutdown failed", "err", err)
		_ = s.http.Close()
	}
	// Shutdown does not wait for hijacked WebSocket connections; rpc.Stop above
	// has already closed them, so Close only releases the listener.
	_ = s.ws.Close()
	_ = s.listener.Close()
	_ = s.wsListener.Close()
}
