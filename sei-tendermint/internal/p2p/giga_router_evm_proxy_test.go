package p2p

import (
	"context"
	"errors"
	"fmt"
	"math"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
	ethtypes "github.com/ethereum/go-ethereum/core/types"
	ethrpc "github.com/ethereum/go-ethereum/rpc"

	abevm "github.com/sei-protocol/sei-chain/sei-tendermint/autobahn/evm"
	atypes "github.com/sei-protocol/sei-chain/sei-tendermint/autobahn/types"
	"github.com/sei-protocol/sei-chain/sei-tendermint/libs/utils"
	"github.com/sei-protocol/sei-chain/sei-tendermint/libs/utils/require"
	"github.com/sei-protocol/sei-chain/sei-tendermint/libs/utils/scope"
)

var loopbackIP = netip.MustParseAddr("127.0.0.1")

type evmProxyTestService struct {
	getNonce func(ctx context.Context) (hexutil.Uint64, error)
	sendTx   func(ctx context.Context) (common.Hash, error)
}

func (s *evmProxyTestService) GetTransactionCount(ctx context.Context, _ common.Address, _ ethrpc.BlockNumberOrHash) (hexutil.Uint64, error) {
	if s.getNonce == nil {
		return 0, errors.New("unexpected GetTransactionCount")
	}
	return s.getNonce(ctx)
}

func (s *evmProxyTestService) SendRawTransaction(ctx context.Context, _ hexutil.Bytes) (common.Hash, error) {
	if s.sendTx == nil {
		return common.Hash{}, errors.New("unexpected SendRawTransaction")
	}
	return s.sendTx(ctx)
}

// hangUntilCancel blocks a server-side call until its context is done.
func hangUntilCancel(ctx context.Context) (hexutil.Uint64, error) {
	<-ctx.Done()
	return 0, ctx.Err()
}

// newLaneRecoveryEnv returns a full node fixture over a committee of n lanes.
func newLaneRecoveryEnv(t *testing.T, rng utils.Rng, n int, dialInterval, callTimeout time.Duration) *gigaEvmTestFixture {
	t.Helper()
	app := abevm.NewProxy(broadcastEVMApp{})
	env := newAutobahnEnvWithCommittee(t, rng, false, app, newTestSigner(app.EvmChainID(), 0), n)
	env.common.cfg.AllowLocalAddrs = true
	env.common.cfg.DialInterval = dialInterval
	env.common.cfg.EvmProxyCallTimeout = utils.Some(callTimeout)
	return env
}

// startWSRPCServer serves service over WebSocket and counts the connections it accepts.
func startWSRPCServer(t *testing.T, service *evmProxyTestService) (*httptest.Server, url.URL, *atomic.Int64) {
	t.Helper()
	rpcSrv := ethrpc.NewServer()
	require.NoError(t, rpcSrv.RegisterName("eth", service))
	t.Cleanup(rpcSrv.Stop)
	wsHandler := rpcSrv.WebsocketHandler([]string{"*"})
	var conns atomic.Int64
	httpSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conns.Add(1)
		wsHandler.ServeHTTP(w, r)
	}))
	t.Cleanup(httpSrv.Close)
	return httpSrv, wsURL(httpSrv), &conns
}

func wsURL(srv *httptest.Server) url.URL {
	return *utils.OrPanic1(url.Parse("ws" + strings.TrimPrefix(srv.URL, "http")))
}

// spawnLane runs runEvmProxy for the lane of key against endpoint.
func spawnLane(ctx context.Context, s scope.Scope, env *gigaEvmTestFixture, key atypes.SecretKey, endpoint url.URL) {
	hs := validatorHandshake{auth: key.Sign(atypes.Challenge{}), EVMRPC: endpoint}
	s.SpawnBg(func() error { return utils.IgnoreCancel(env.common.runEvmProxy(ctx, hs, loopbackIP)) })
}

// waitForLane waits until validator has a lane client other than prev.
func waitForLane(ctx context.Context, env *gigaEvmTestFixture, validator atypes.PublicKey, prev utils.Option[*laneClient]) (*laneClient, error) {
	var lane *laneClient
	err := utils.WaitFor(ctx, time.Millisecond, func() bool {
		for proxies := range env.common.proxies.RLock() {
			l, ok := proxies[validator]
			if p, hasPrev := prev.Get(); !ok || (hasPrev && l == p) {
				return false
			}
			lane = l
		}
		return true
	})
	return lane, err
}

func TestGigaEvmProxy_RedialsLaneThatStopsAnswering(t *testing.T) {
	rng := utils.TestRng()
	env := newLaneRecoveryEnv(t, rng, 1, 10*time.Millisecond, 100*time.Millisecond)
	key := env.keys[0]
	address := common.Address{1}

	var hang atomic.Bool
	hang.Store(true)
	_, endpoint, conns := startWSRPCServer(t, &evmProxyTestService{
		getNonce: func(ctx context.Context) (hexutil.Uint64, error) {
			if hang.Load() {
				return hangUntilCancel(ctx)
			}
			return 42, nil
		},
	})

	require.NoError(t, scope.Run(t.Context(), func(ctx context.Context, s scope.Scope) error {
		spawnLane(ctx, s, env, key, endpoint)
		first, err := waitForLane(ctx, env, key.Public(), utils.None[*laneClient]())
		if err != nil {
			return err
		}
		if _, err := env.Router.EvmPendingNonce(ctx, address); !errors.Is(err, abevm.ErrLaneUnavailable) {
			return fmt.Errorf("call to a hung lane: err = %v, want ErrLaneUnavailable", err)
		}
		// The only lane is dropped, so the node has nowhere to read the nonce from.
		if _, err := env.Router.EvmPendingNonce(ctx, address); !errors.Is(err, abevm.ErrPendingNonceUnavailable) {
			return fmt.Errorf("call with no lane: err = %v, want ErrPendingNonceUnavailable", err)
		}
		hang.Store(false)
		if _, err := waitForLane(ctx, env, key.Public(), utils.Some(first)); err != nil {
			return err
		}
		nonce, err := env.Router.EvmPendingNonce(ctx, address)
		if err != nil {
			return fmt.Errorf("call to the redialed lane: %w", err)
		}
		if nonce != 42 {
			return fmt.Errorf("nonce = %d, want 42", nonce)
		}
		return nil
	}))
	require.True(t, conns.Load() >= 2)
}

func TestGigaEvmProxy_DroppedLaneSendersMoveToAnotherLane(t *testing.T) {
	rng := utils.TestRng()
	env := newLaneRecoveryEnv(t, rng, 2, time.Hour, 100*time.Millisecond)
	hung, healthy := env.keys[0], env.keys[1]
	_, hungURL, _ := startWSRPCServer(t, &evmProxyTestService{getNonce: hangUntilCancel})
	_, healthyURL, _ := startWSRPCServer(t, &evmProxyTestService{
		getNonce: func(context.Context) (hexutil.Uint64, error) { return 9, nil },
	})
	ring := env.common.laneRings.OrPanic("a full node has lane rings").ForEpoch(env.common.data.Anchor().Load().NextHeightEpoch())
	both := map[atypes.PublicKey]struct{}{hung.Public(): {}, healthy.Public(): {}}
	var sender common.Address
	for _, s := range genSenders(rng, 100) {
		if ring.Pick(s, both).OrPanic("no lane") == hung.Public() {
			sender = s
			break
		}
	}
	require.NotEqual(t, common.Address{}, sender)

	require.NoError(t, scope.Run(t.Context(), func(ctx context.Context, s scope.Scope) error {
		spawnLane(ctx, s, env, hung, hungURL)
		spawnLane(ctx, s, env, healthy, healthyURL)
		for _, key := range []atypes.SecretKey{hung, healthy} {
			if _, err := waitForLane(ctx, env, key.Public(), utils.None[*laneClient]()); err != nil {
				return err
			}
		}
		if _, err := env.Router.EvmPendingNonce(ctx, sender); !errors.Is(err, abevm.ErrLaneUnavailable) {
			return fmt.Errorf("call to the hung lane: err = %v, want ErrLaneUnavailable", err)
		}
		nonce, err := env.Router.EvmPendingNonce(ctx, sender)
		if err != nil {
			return fmt.Errorf("call after the hung lane was dropped: %w", err)
		}
		if nonce != 9 {
			return fmt.Errorf("nonce = %d, want 9 from the healthy lane", nonce)
		}
		return nil
	}))
}

func TestGigaEvmProxy_SlowCallKeepsAnsweringLane(t *testing.T) {
	rng := utils.TestRng()
	env := newLaneRecoveryEnv(t, rng, 1, time.Hour, 200*time.Millisecond)
	key := env.keys[0]
	address := common.Address{2}

	slowArrived := make(chan struct{})
	var calls atomic.Int64
	_, endpoint, _ := startWSRPCServer(t, &evmProxyTestService{
		getNonce: func(ctx context.Context) (hexutil.Uint64, error) {
			if calls.Add(1) == 1 {
				close(slowArrived)
				return hangUntilCancel(ctx)
			}
			return 5, nil
		},
	})

	require.NoError(t, scope.Run(t.Context(), func(ctx context.Context, s scope.Scope) error {
		spawnLane(ctx, s, env, key, endpoint)
		first, err := waitForLane(ctx, env, key.Public(), utils.None[*laneClient]())
		if err != nil {
			return err
		}
		slow := s.Spawn1(func() (struct{}, error) {
			_, err := env.Router.EvmPendingNonce(ctx, address)
			if !errors.Is(err, abevm.ErrLaneUnavailable) {
				return struct{}{}, fmt.Errorf("slow call: err = %v, want ErrLaneUnavailable", err)
			}
			return struct{}{}, nil
		})
		if _, _, err := utils.RecvOrClosed(ctx, slowArrived); err != nil {
			return err
		}
		// The lane answers another call while the slow one is in flight.
		if _, err := env.Router.EvmPendingNonce(ctx, address); err != nil {
			return fmt.Errorf("fast call: %w", err)
		}
		if _, err := slow.Join(ctx); err != nil {
			return err
		}
		if lane, ok := env.common.evmProxy(address).Get(); !ok || lane != first {
			return fmt.Errorf("a slow call dropped a lane that answers")
		}
		return nil
	}))
}

func TestGigaEvmProxy_RedialsAfterServerDeath(t *testing.T) {
	rng := utils.TestRng()
	env := newLaneRecoveryEnv(t, rng, 1, 10*time.Millisecond, time.Hour)
	key := env.keys[0]
	address := common.Address{3}

	var nonce atomic.Uint64
	nonce.Store(11)
	newServer := func() *ethrpc.Server {
		srv := ethrpc.NewServer()
		require.NoError(t, srv.RegisterName("eth", &evmProxyTestService{
			getNonce: func(context.Context) (hexutil.Uint64, error) { return hexutil.Uint64(nonce.Load()), nil },
		}))
		t.Cleanup(srv.Stop)
		return srv
	}
	var active atomic.Pointer[ethrpc.Server]
	active.Store(newServer())
	var down atomic.Bool
	httpSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if down.Load() {
			http.Error(w, "unavailable", http.StatusServiceUnavailable)
			return
		}
		active.Load().WebsocketHandler([]string{"*"}).ServeHTTP(w, r)
	}))
	defer httpSrv.Close()

	require.NoError(t, scope.Run(t.Context(), func(ctx context.Context, s scope.Scope) error {
		spawnLane(ctx, s, env, key, wsURL(httpSrv))
		first, err := waitForLane(ctx, env, key.Public(), utils.None[*laneClient]())
		if err != nil {
			return err
		}
		if got, err := env.Router.EvmPendingNonce(ctx, address); err != nil || got != 11 {
			return fmt.Errorf("first call = %d, %v; want 11", got, err)
		}
		// The call timeout is an hour, so only the transport error can drop the lane.
		down.Store(true)
		active.Load().Stop()
		httpSrv.CloseClientConnections()
		if _, err := env.Router.EvmPendingNonce(ctx, address); !errors.Is(err, abevm.ErrLaneUnavailable) {
			return fmt.Errorf("call to a dead lane: err = %v, want ErrLaneUnavailable", err)
		}
		nonce.Store(99)
		active.Store(newServer())
		down.Store(false)
		if _, err := waitForLane(ctx, env, key.Public(), utils.Some(first)); err != nil {
			return err
		}
		if got, err := env.Router.EvmPendingNonce(ctx, address); err != nil || got != 99 {
			return fmt.Errorf("call to the redialed lane = %d, %v; want 99", got, err)
		}
		return nil
	}))
}

func TestGigaEvmProxy_DialsPeerIPInsteadOfAdvertisedHost(t *testing.T) {
	rng := utils.TestRng()
	env := newLaneRecoveryEnv(t, rng, 1, time.Hour, time.Hour)
	key := env.keys[0]
	_, endpoint, _ := startWSRPCServer(t, &evmProxyTestService{
		getNonce: func(context.Context) (hexutil.Uint64, error) { return 123, nil },
	})
	// The advertised host never resolves, so the dial reaches the server only through the peer IP.
	stale := endpoint
	stale.Host = "stale-validator.invalid:" + endpoint.Port()

	require.NoError(t, scope.Run(t.Context(), func(ctx context.Context, s scope.Scope) error {
		spawnLane(ctx, s, env, key, stale)
		if _, err := waitForLane(ctx, env, key.Public(), utils.None[*laneClient]()); err != nil {
			return err
		}
		if got, err := env.Router.EvmPendingNonce(ctx, common.Address{4}); err != nil || got != 123 {
			return fmt.Errorf("call = %d, %v; want 123", got, err)
		}
		return nil
	}))
}

func TestGigaEvmProxy_CapsCallsInFlightPerLane(t *testing.T) {
	rng := utils.TestRng()
	env := newLaneRecoveryEnv(t, rng, 1, time.Hour, 500*time.Millisecond)
	key := env.keys[0]

	var inFlight, peak atomic.Int64
	_, endpoint, _ := startWSRPCServer(t, &evmProxyTestService{
		getNonce: func(ctx context.Context) (hexutil.Uint64, error) {
			cur := inFlight.Add(1)
			defer inFlight.Add(-1)
			for prev := peak.Load(); cur > prev && !peak.CompareAndSwap(prev, cur); prev = peak.Load() {
			}
			return hangUntilCancel(ctx)
		},
	})

	require.NoError(t, scope.Run(t.Context(), func(ctx context.Context, s scope.Scope) error {
		spawnLane(ctx, s, env, key, endpoint)
		if _, err := waitForLane(ctx, env, key.Public(), utils.None[*laneClient]()); err != nil {
			return err
		}
		return scope.Run(ctx, func(ctx context.Context, flood scope.Scope) error {
			for range evmProxyMaxInFlight + 200 {
				flood.Spawn(func() error {
					if _, err := env.Router.EvmPendingNonce(ctx, common.Address{5}); !errors.Is(err, abevm.ErrLaneUnavailable) && !errors.Is(err, abevm.ErrPendingNonceUnavailable) {
						return fmt.Errorf("call to a hung lane: err = %v", err)
					}
					return nil
				})
			}
			return nil
		})
	}))
	require.True(t, peak.Load() <= evmProxyMaxInFlight)
}

func TestGigaEvmProxy_JSONRPCErrorKeepsLane(t *testing.T) {
	rng := utils.TestRng()
	env := newLaneRecoveryEnv(t, rng, 1, time.Hour, time.Hour)
	key := env.keys[0]
	tx := signedEVMStateTestTx(t, 0)
	raw := utils.OrPanic1(tx.MarshalBinary())
	sender := utils.OrPanic1(ethtypes.Sender(ethtypes.LatestSignerForChainID(tx.ChainId()), tx))
	_, endpoint, conns := startWSRPCServer(t, &evmProxyTestService{
		getNonce: func(context.Context) (hexutil.Uint64, error) { return 0, sendProxyError{} },
		sendTx:   func(context.Context) (common.Hash, error) { return common.Hash{}, sendProxyError{} },
	})

	require.NoError(t, scope.Run(t.Context(), func(ctx context.Context, s scope.Scope) error {
		spawnLane(ctx, s, env, key, endpoint)
		first, err := waitForLane(ctx, env, key.Public(), utils.None[*laneClient]())
		if err != nil {
			return err
		}
		if _, err := env.Router.EvmPendingNonce(ctx, sender); !isJSONRPCError(err) {
			return fmt.Errorf("EvmPendingNonce err = %v, want a JSON-RPC error", err)
		}
		if _, err := env.Router.InsertTx(ctx, raw); !isJSONRPCError(err) {
			return fmt.Errorf("InsertTx err = %v, want a JSON-RPC error", err)
		}
		if lane, ok := env.common.evmProxy(sender).Get(); !ok || lane != first {
			return fmt.Errorf("a JSON-RPC error dropped the lane")
		}
		return nil
	}))
	require.Equal(t, int64(1), conns.Load())
}

func isJSONRPCError(err error) bool {
	_, ok := errors.AsType[ethrpc.Error](err)
	return ok
}

func TestNextBackoff(t *testing.T) {
	require.Equal(t, 2*time.Second, nextBackoff(time.Second, 30*time.Second))
	require.Equal(t, 30*time.Second, nextBackoff(20*time.Second, 30*time.Second))
	require.Equal(t, 30*time.Second, nextBackoff(30*time.Second, 30*time.Second))
	require.Equal(t, time.Duration(math.MaxInt64), nextBackoff(time.Duration(math.MaxInt64), time.Duration(math.MaxInt64)))
}
