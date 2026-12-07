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

type evmProxyTestService struct {
	getNonce func(ctx context.Context, addr common.Address, block ethrpc.BlockNumberOrHash) (hexutil.Uint64, error)
	sendTx   func(ctx context.Context, input hexutil.Bytes) (common.Hash, error)
}

func (s *evmProxyTestService) GetTransactionCount(ctx context.Context, addr common.Address, block ethrpc.BlockNumberOrHash) (hexutil.Uint64, error) {
	if s.getNonce == nil {
		return 0, errors.New("unexpected GetTransactionCount")
	}
	return s.getNonce(ctx, addr, block)
}

func (s *evmProxyTestService) SendRawTransaction(ctx context.Context, input hexutil.Bytes) (common.Hash, error) {
	if s.sendTx == nil {
		return common.Hash{}, errors.New("unexpected SendRawTransaction")
	}
	return s.sendTx(ctx, input)
}

func waitForProxyClient(ctx context.Context, router *GigaRouterCommon, validator atypes.PublicKey, prev utils.Option[*evmProxyClient]) (*evmProxyClient, error) {
	prevClient, hasPrev := prev.Get()
	for {
		for proxies := range router.proxies.RLock() {
			if p, ok := proxies[validator]; ok && (!hasPrev || p != prevClient) {
				return p, nil
			}
		}
		if err := utils.Sleep(ctx, 5*time.Millisecond); err != nil {
			return nil, err
		}
	}
}

func newRecoveryProxyEnv(
	t *testing.T,
	rng utils.Rng,
	validator bool,
	address common.Address,
	dialInterval time.Duration,
	callTimeout time.Duration,
) (*gigaEvmTestFixture, atypes.SecretKey) {
	t.Helper()
	app := abevm.NewProxy(broadcastEVMApp{})
	env := newAutobahnRoutingEnv(t, rng, validator, app, newTestSigner(app.EvmChainID(), 0), utils.Some(address))
	env.common.cfg.AllowLocalAddrs = true
	env.common.cfg.DialInterval = dialInterval
	env.common.cfg.EvmProxyCallTimeout = utils.Some(callTimeout)
	return env, env.remoteOwnerKey.OrPanic("remote owner key")
}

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
	endpoint := *utils.OrPanic1(url.Parse("ws" + strings.TrimPrefix(httpSrv.URL, "http")))
	return httpSrv, endpoint, &conns
}

func TestGigaEvmProxy_RecoversAfterHang(t *testing.T) {
	for _, validator := range []bool{false, true} {
		t.Run(fmt.Sprintf("validator=%t", validator), func(t *testing.T) {
			rng := utils.TestRng()
			address := common.Address{1}
			const (
				dialInterval = 250 * time.Millisecond
				callTimeout  = 100 * time.Millisecond
			)
			env, ownerKey := newRecoveryProxyEnv(t, rng, validator, address, dialInterval, callTimeout)

			var hang atomic.Bool
			hang.Store(true)
			releaseHung := make(chan struct{})
			defer close(releaseHung)
			_, endpoint, dialCount := startWSRPCServer(t, &evmProxyTestService{
				getNonce: func(ctx context.Context, _ common.Address, _ ethrpc.BlockNumberOrHash) (hexutil.Uint64, error) {
					if hang.Load() {
						_, _, _ = utils.RecvOrClosed(ctx, releaseHung)
						return 0, ctx.Err()
					}
					return 42, nil
				},
			})

			hs := validatorHandshake{auth: ownerKey.Sign(atypes.Challenge{}), EVMRPC: endpoint}
			peerIP := netip.MustParseAddr("127.0.0.1")

			require.NoError(t, scope.Run(t.Context(), func(ctx context.Context, s scope.Scope) error {
				s.SpawnBg(func() error {
					return utils.IgnoreCancel(env.Router.runEvmProxy(ctx, hs, peerIP))
				})

				first, err := waitForProxyClient(ctx, env.Router, ownerKey.Public(), utils.None[*evmProxyClient]())
				if err != nil {
					return err
				}

				// Proxied call to hung endpoint fails fast with DeadlineExceeded.
				_, err = env.Router.EvmPendingNonce(ctx, address)
				if !errors.Is(err, context.DeadlineExceeded) {
					return fmt.Errorf("hung call err = %v, want DeadlineExceeded", err)
				}

				// While redialing (no client registered), callers see the missing-client path.
				if _, ok := env.Router.evmProxy(address).Get(); ok {
					return fmt.Errorf("hung proxy client was not evicted")
				}
				nonce, err := env.Router.EvmPendingNonce(ctx, address)
				if validator {
					// Validator falls back to local mempool (broadcastEVMApp returns 7).
					if err != nil {
						return fmt.Errorf("validator local fallback err = %v", err)
					}
					if nonce != 7 {
						return fmt.Errorf("validator local fallback nonce = %d, want 7", nonce)
					}
				} else if !errors.Is(err, abevm.ErrPendingNonceUnavailable) {
					return fmt.Errorf("fullnode missing-client err = %v, want ErrPendingNonceUnavailable", err)
				}

				// Endpoint recovers; runEvmProxy redials and subsequent calls succeed.
				hang.Store(false)
				if _, err := waitForProxyClient(ctx, env.Router, ownerKey.Public(), utils.Some(first)); err != nil {
					return err
				}
				nonce, err = env.Router.EvmPendingNonce(ctx, address)
				if err != nil {
					return fmt.Errorf("recovered call err = %v", err)
				}
				if nonce != 42 {
					return fmt.Errorf("recovered nonce = %d, want 42", nonce)
				}
				return nil
			}))
			require.True(t, dialCount.Load() >= 2)
		})
	}
}

func TestGigaEvmProxy_RecoversAfterServerDeath(t *testing.T) {
	rng := utils.TestRng()
	address := common.Address{2}
	env, ownerKey := newRecoveryProxyEnv(t, rng, false, address, 50*time.Millisecond, 200*time.Millisecond)

	var nonceVal atomic.Uint64
	nonceVal.Store(11)
	var activeSrv atomic.Pointer[ethrpc.Server]
	var httpSrv *httptest.Server

	rpcSrv1 := ethrpc.NewServer()
	require.NoError(t, rpcSrv1.RegisterName("eth", &evmProxyTestService{
		getNonce: func(context.Context, common.Address, ethrpc.BlockNumberOrHash) (hexutil.Uint64, error) {
			return hexutil.Uint64(nonceVal.Load()), nil
		},
	}))
	defer rpcSrv1.Stop()
	activeSrv.Store(rpcSrv1)

	var down atomic.Bool
	var wsConns atomic.Int64
	httpSrv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if down.Load() {
			http.Error(w, "unavailable", http.StatusServiceUnavailable)
			return
		}
		wsConns.Add(1)
		srv := activeSrv.Load()
		srv.WebsocketHandler([]string{"*"}).ServeHTTP(w, r)
	}))
	defer httpSrv.Close()
	endpoint := *utils.OrPanic1(url.Parse("ws" + strings.TrimPrefix(httpSrv.URL, "http")))

	hs := validatorHandshake{auth: ownerKey.Sign(atypes.Challenge{}), EVMRPC: endpoint}
	peerIP := netip.MustParseAddr("127.0.0.1")

	require.NoError(t, scope.Run(t.Context(), func(ctx context.Context, s scope.Scope) error {
		s.SpawnBg(func() error {
			return utils.IgnoreCancel(env.Router.runEvmProxy(ctx, hs, peerIP))
		})

		first, err := waitForProxyClient(ctx, env.Router, ownerKey.Public(), utils.None[*evmProxyClient]())
		if err != nil {
			return err
		}
		nonce, err := env.Router.EvmPendingNonce(ctx, address)
		if err != nil {
			return err
		}
		if nonce != 11 {
			return fmt.Errorf("initial nonce = %d, want 11", nonce)
		}

		// Kill the first RPC server and reject new dials until recovery.
		down.Store(true)
		rpcSrv1.Stop()
		httpSrv.CloseClientConnections()

		// Call on the dead client fails fast and evicts it.
		if _, err := env.Router.EvmPendingNonce(ctx, address); err == nil {
			return fmt.Errorf("expected error after server death")
		}
		if _, ok := env.Router.evmProxy(address).Get(); ok {
			return fmt.Errorf("dead proxy client was not evicted")
		}

		// Bring up the replacement RPC server; runEvmProxy redials and recovers.
		rpcSrv2 := ethrpc.NewServer()
		if err := rpcSrv2.RegisterName("eth", &evmProxyTestService{
			getNonce: func(context.Context, common.Address, ethrpc.BlockNumberOrHash) (hexutil.Uint64, error) {
				return hexutil.Uint64(nonceVal.Load()), nil
			},
		}); err != nil {
			return err
		}
		defer rpcSrv2.Stop()
		nonceVal.Store(99)
		activeSrv.Store(rpcSrv2)
		down.Store(false)

		if _, err := waitForProxyClient(ctx, env.Router, ownerKey.Public(), utils.Some(first)); err != nil {
			return err
		}
		nonce, err = env.Router.EvmPendingNonce(ctx, address)
		if err != nil {
			return fmt.Errorf("recovered call err = %v", err)
		}
		if nonce != 99 {
			return fmt.Errorf("recovered nonce = %d, want 99", nonce)
		}
		return nil
	}))
	require.True(t, wsConns.Load() >= 2)
}

func TestGigaEvmProxy_BindsDialToPeerIP(t *testing.T) {
	rng := utils.TestRng()
	address := common.Address{3}
	env, ownerKey := newRecoveryProxyEnv(t, rng, false, address, 50*time.Millisecond, time.Second)

	_, endpoint, _ := startWSRPCServer(t, &evmProxyTestService{
		getNonce: func(context.Context, common.Address, ethrpc.BlockNumberOrHash) (hexutil.Uint64, error) {
			return 123, nil
		},
	})

	// Advertise a stale/unresolvable hostname with the server's port; dialing must
	// connect to peerIP rather than resolving the advertised hostname.
	staleURL := endpoint
	staleURL.Host = fmt.Sprintf("stale-validator.invalid:%s", endpoint.Port())
	hs := validatorHandshake{auth: ownerKey.Sign(atypes.Challenge{}), EVMRPC: staleURL}
	peerIP := netip.MustParseAddr("127.0.0.1")

	require.NoError(t, scope.Run(t.Context(), func(ctx context.Context, s scope.Scope) error {
		s.SpawnBg(func() error {
			return utils.IgnoreCancel(env.Router.runEvmProxy(ctx, hs, peerIP))
		})
		if _, err := waitForProxyClient(ctx, env.Router, ownerKey.Public(), utils.None[*evmProxyClient]()); err != nil {
			return err
		}
		nonce, err := env.Router.EvmPendingNonce(ctx, address)
		if err != nil {
			return err
		}
		if nonce != 123 {
			return fmt.Errorf("nonce = %d, want 123", nonce)
		}
		return nil
	}))
}

func TestGigaEvmProxy_BoundsConcurrencyUnderFlood(t *testing.T) {
	rng := utils.TestRng()
	address := common.Address{4}
	const callTimeout = 200 * time.Millisecond
	env, ownerKey := newRecoveryProxyEnv(t, rng, false, address, time.Hour, callTimeout)

	releaseHung := make(chan struct{})
	defer close(releaseHung)
	var inFlight atomic.Int64
	var peakInFlight atomic.Int64

	_, endpoint, _ := startWSRPCServer(t, &evmProxyTestService{
		getNonce: func(ctx context.Context, _ common.Address, _ ethrpc.BlockNumberOrHash) (hexutil.Uint64, error) {
			cur := inFlight.Add(1)
			defer inFlight.Add(-1)
			for {
				prev := peakInFlight.Load()
				if cur <= prev || peakInFlight.CompareAndSwap(prev, cur) {
					break
				}
			}
			_, _, _ = utils.RecvOrClosed(ctx, releaseHung)
			return 0, ctx.Err()
		},
	})

	hs := validatorHandshake{auth: ownerKey.Sign(atypes.Challenge{}), EVMRPC: endpoint}
	peerIP := netip.MustParseAddr("127.0.0.1")

	const totalCalls = evmProxyMaxInFlight + 200
	var overloaded atomic.Int64
	var timedOutOrClosed atomic.Int64

	require.NoError(t, scope.Run(t.Context(), func(ctx context.Context, s scope.Scope) error {
		s.SpawnBg(func() error {
			return utils.IgnoreCancel(env.Router.runEvmProxy(ctx, hs, peerIP))
		})
		if _, err := waitForProxyClient(ctx, env.Router, ownerKey.Public(), utils.None[*evmProxyClient]()); err != nil {
			return err
		}

		// Flood the hung proxy concurrently.
		return scope.Run(ctx, func(ctx context.Context, flood scope.Scope) error {
			for range totalCalls {
				flood.Spawn(func() error {
					_, err := env.Router.EvmPendingNonce(ctx, address)
					if err == nil {
						return fmt.Errorf("expected error from hung proxy")
					}
					if errors.Is(err, errEvmProxyOverloaded) {
						overloaded.Add(1)
					} else {
						timedOutOrClosed.Add(1)
					}
					return nil
				})
			}
			return nil
		})
	}))

	require.True(t, peakInFlight.Load() <= evmProxyMaxInFlight)
	require.True(t, overloaded.Load() > 0)
	require.Equal(t, int64(totalCalls), overloaded.Load()+timedOutOrClosed.Load())
	_, stillPresent := env.Router.evmProxy(address).Get()
	require.False(t, stillPresent)
}

func TestGigaEvmProxy_JSONRPCErrorDoesNotEvictClient(t *testing.T) {
	rng := utils.TestRng()
	tx := signedEVMStateTestTx(t, 0)
	raw := utils.OrPanic1(tx.MarshalBinary())
	sender := utils.OrPanic1(ethtypes.Sender(ethtypes.LatestSignerForChainID(tx.ChainId()), tx))
	env, ownerKey := newRecoveryProxyEnv(t, rng, false, sender, 50*time.Millisecond, time.Second)

	var failNext atomic.Bool
	failNext.Store(true)
	_, endpoint, dialCount := startWSRPCServer(t, &evmProxyTestService{
		getNonce: func(context.Context, common.Address, ethrpc.BlockNumberOrHash) (hexutil.Uint64, error) {
			if failNext.Swap(false) {
				return 0, sendProxyError{}
			}
			return 55, nil
		},
		sendTx: func(context.Context, hexutil.Bytes) (common.Hash, error) {
			return common.Hash{}, sendProxyError{}
		},
	})

	hs := validatorHandshake{auth: ownerKey.Sign(atypes.Challenge{}), EVMRPC: endpoint}
	peerIP := netip.MustParseAddr("127.0.0.1")

	require.NoError(t, scope.Run(t.Context(), func(ctx context.Context, s scope.Scope) error {
		s.SpawnBg(func() error {
			return utils.IgnoreCancel(env.Router.runEvmProxy(ctx, hs, peerIP))
		})
		first, err := waitForProxyClient(ctx, env.Router, ownerKey.Public(), utils.None[*evmProxyClient]())
		if err != nil {
			return err
		}

		// Both EvmPendingNonce and InsertTx receive JSON-RPC errors; client stays intact.
		_, err = env.Router.EvmPendingNonce(ctx, sender)
		if _, ok := errors.AsType[ethrpc.Error](err); !ok {
			return fmt.Errorf("EvmPendingNonce err = %v, want ethrpc.Error", err)
		}
		_, err = env.Router.InsertTx(ctx, raw)
		if _, ok := errors.AsType[ethrpc.Error](err); !ok {
			return fmt.Errorf("InsertTx err = %v, want ethrpc.Error", err)
		}
		current, ok := env.Router.evmProxy(sender).Get()
		if !ok || current != first {
			return fmt.Errorf("JSON-RPC error evicted healthy proxy client")
		}

		nonce, err := env.Router.EvmPendingNonce(ctx, sender)
		if err != nil {
			return err
		}
		if nonce != 55 {
			return fmt.Errorf("nonce = %d, want 55", nonce)
		}
		return nil
	}))
	require.Equal(t, int64(1), dialCount.Load())
}

func TestNextBackoff(t *testing.T) {
	require.Equal(t, 2*time.Second, nextBackoff(time.Second, 30*time.Second))
	require.Equal(t, 30*time.Second, nextBackoff(20*time.Second, 30*time.Second))
	require.Equal(t, 30*time.Second, nextBackoff(30*time.Second, 30*time.Second))
	require.Equal(t, time.Duration(math.MaxInt64), nextBackoff(time.Duration(math.MaxInt64), time.Duration(math.MaxInt64)))
}
