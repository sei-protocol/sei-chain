package p2p

import (
	"context"
	"errors"
	"fmt"
	"math/big"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
	ethtypes "github.com/ethereum/go-ethereum/core/types"
	ethrpc "github.com/ethereum/go-ethereum/rpc"

	"github.com/sei-protocol/sei-chain/sei-tendermint/autobahn/blockstore"
	abevm "github.com/sei-protocol/sei-chain/sei-tendermint/autobahn/evm"
	atypes "github.com/sei-protocol/sei-chain/sei-tendermint/autobahn/types"
	apb "github.com/sei-protocol/sei-chain/sei-tendermint/internal/autobahn/pb"
	"github.com/sei-protocol/sei-chain/sei-tendermint/internal/p2p/giga"
	gigapb "github.com/sei-protocol/sei-chain/sei-tendermint/internal/p2p/giga/pb"
	"github.com/sei-protocol/sei-chain/sei-tendermint/internal/p2p/rpc"
	"github.com/sei-protocol/sei-chain/sei-tendermint/libs/utils"
	"github.com/sei-protocol/sei-chain/sei-tendermint/libs/utils/require"
	"github.com/sei-protocol/sei-chain/sei-tendermint/libs/utils/scope"
	"github.com/sei-protocol/sei-chain/sei-tendermint/libs/utils/tcp"
	"github.com/sei-protocol/sei-chain/sei-tendermint/types"
)

// TestGigaRouter_Fullnode covers the construction shape of the fullnode
// GigaRouter. Its evmProxy forwards each sender to the EVM RPC client of a
// reachable lane, the same one on every call, and nowhere when no lane has a
// client. It builds data and service but not consensus or producer, and its
// read-path methods take values from the local data.State and genesis doc.
func TestGigaRouter_Fullnode(t *testing.T) {
	rng := utils.TestRng()
	_, validatorKeys := atypes.GenCommittee(rng, 5)
	addrs := map[atypes.PublicKey]GigaNodeAddr{}
	urlByValidator := map[atypes.PublicKey]url.URL{}
	for i, validatorKey := range validatorKeys {
		nodeKey := makeKey(rng)
		rpcURL := *utils.OrPanic1(url.Parse(fmt.Sprintf("http://validator-%d.example.com:8545", i)))
		addrs[validatorKey.Public()] = GigaNodeAddr{
			Key:      nodeKey.Public(),
			HostPort: tcp.HostPort{Hostname: "127.0.0.1", Port: 26657},
		}
		urlByValidator[validatorKey.Public()] = rpcURL
	}
	cp := testGigaConsensusParams()
	cp.Block.MaxGas = 12345
	genDoc := &types.GenesisDoc{
		ChainID:         "giga-router-fullnode-test",
		InitialHeight:   1,
		AppState:        testAppStateJSON(rng),
		ConsensusParams: cp,
	}
	require.NoError(t, genDoc.ValidateAndComplete())

	app := newTestApp(genDoc.AppState)
	proxyApp := abevm.NewProxy(app)

	dir := t.TempDir()
	// Same resolve path as config.AutobahnBlockDBConfig{}.LittBlockConfig
	// (zero overrides); p2p can't import config (import cycle).
	littCfg, err := blockstore.DefaultConfig(filepath.Join(dir, "blockdb"))
	require.NoError(t, err)
	littCfg.Litt.Fsync = true
	blockStore, err := blockstore.New(littCfg)
	require.NoError(t, err)
	t.Cleanup(func() { _ = blockStore.Close() })
	cfg := &GigaRouterCommonConfig{
		DialInterval:       time.Second,
		ValidatorAddrs:     addrs,
		PersistentStateDir: dir,
		App:                proxyApp,
		AppHashBuilder:     newPublishingAppHashBuilder(),
		GenDoc:             genDoc,
	}
	registry := testGenesisEpochs(t, genDoc, addrs)
	dataState, err := BuildDataState(cfg, blockStore, abevm.TestEpochApp(registry), genDoc.GenesisTime)
	require.NoError(t, err)

	// Fullnodes have no validator key and no Producer config.
	// App is required for execution but isn't exercised by this test.
	router, err := NewGigaFullnodeRouter(cfg, makeKey(rng), dataState, newTestSigner(cfg.App.EvmChainID(), 0))
	require.NoError(t, err)
	senders := genSenders(rng, 200)
	// With no lane client yet, evmProxy forwards nowhere.
	require.False(t, router.evmProxy(senders[0]).IsPresent())

	// With a client for every lane but one, every sender resolves to one of
	// those clients, the same one on every call.
	late := validatorKeys[0].Public()
	expectedRemoteClients := map[*ethrpc.Client]struct{}{}
	for validator, rpcURL := range urlByValidator {
		if validator != late {
			expectedRemoteClients[registerEvmProxyForTest(t, router.GigaRouterCommon, validator, rpcURL)] = struct{}{}
		}
	}
	before := make([]*ethrpc.Client, len(senders))
	for i, sender := range senders {
		proxyClient, ok := router.evmProxy(sender).Get()
		require.True(t, ok)
		_, known := expectedRemoteClients[proxyClient]
		require.True(t, known, "evmProxy returned a client of no lane")
		again, ok := router.evmProxy(sender).Get()
		require.True(t, ok)
		require.Equal(t, proxyClient, again)
		before[i] = proxyClient
	}

	// When the client of the last lane arrives, the senders of that lane move to
	// it and every other sender keeps its client.
	lateClient := registerEvmProxyForTest(t, router.GigaRouterCommon, late, urlByValidator[late])
	expectedRemoteClients[lateClient] = struct{}{}
	returnedRemoteClients := map[*ethrpc.Client]struct{}{}
	for i, sender := range senders {
		proxyClient, ok := router.evmProxy(sender).Get()
		require.True(t, ok)
		if proxyClient != before[i] {
			require.Equal(t, lateClient, proxyClient)
		}
		returnedRemoteClients[proxyClient] = struct{}{}
	}
	// Sanity: 200 random senders mapped uniformly over 5 lanes hit every lane
	// at least once.
	require.Equal(t, expectedRemoteClients, returnedRemoteClients)

	// BlockByHash returns None for an unknown hash on both router roles.
	rb, err := router.BlockByHash(t.Context(), common.Hash{})
	require.NoError(t, err)
	require.False(t, rb.IsPresent())
}

// laneNumberService answers both forwarded EVM calls with the number of its
// lane, so a test can tell which lane a call reached. It counts the sends it gets.
type laneNumberService struct {
	lane  uint64
	sends atomic.Int64
}

func (s *laneNumberService) SendRawTransaction(context.Context, hexutil.Bytes) (common.Hash, error) {
	s.sends.Add(1)
	return common.BigToHash(new(big.Int).SetUint64(s.lane)), nil
}

func (s *laneNumberService) GetTransactionCount(context.Context, common.Address, ethrpc.BlockNumberOrHash) (hexutil.Uint64, error) {
	return hexutil.Uint64(s.lane), nil
}

func TestGigaFullnode_SendAndPendingNonceReachTheLaneOfTheSender(t *testing.T) {
	rng := utils.TestRng()
	app := abevm.NewProxy(broadcastEVMApp{})
	env := newAutobahnEnvWithCommittee(t, rng, false, app, newTestSigner(app.EvmChainID(), 0), 5)
	epoch := env.common.data.Anchor().Load().NextHeightEpoch()
	committee := epoch.Committee()
	// Every lane but the first has a client that answers with the lane's number.
	laneNumber := map[atypes.PublicKey]uint64{}
	services := map[atypes.PublicKey]*laneNumberService{}
	clients := map[atypes.PublicKey]*ethrpc.Client{}
	for i := 1; i < committee.Lanes().Len(); i++ {
		v := committee.Lanes().At(i).Validator
		laneNumber[v] = uint64(i)
		services[v] = &laneNumberService{lane: uint64(i)}
		clients[v] = newLaneProxy(t, services[v])
	}
	for proxies := range env.common.proxies.Lock() {
		for v, client := range clients {
			proxies[v] = client
		}
	}
	picker := env.common.lanePickers.OrPanic("a full node has lane pickers").ForEpoch(epoch)
	reachable := func(v atypes.PublicKey) bool { _, ok := clients[v]; return ok }
	signer := ethtypes.LatestSignerForChainID(big.NewInt(1))

	wantSends := map[atypes.PublicKey]int64{}
	for range 40 {
		tx := signedEVMStateTestTx(t, 0)
		sender := utils.OrPanic1(ethtypes.Sender(signer, tx))
		lane := picker.Pick(sender, reachable).OrPanic("no reachable lane")
		want := laneNumber[lane]
		wantSends[lane]++

		hash, err := env.Router.InsertTx(t.Context(), utils.OrPanic1(tx.MarshalBinary()))
		require.NoError(t, err)
		nonce, err := env.Router.EvmPendingNonce(t.Context(), sender)
		require.NoError(t, err)

		require.Equal(t, want, new(big.Int).SetBytes(hash[:]).Uint64())
		require.Equal(t, want, nonce)
	}
	// Each tx reached its sender's lane and no other lane.
	for v, service := range services {
		require.Equal(t, wantSends[v], service.sends.Load(), "sends to lane %d", service.lane)
	}
}

func TestGigaFullnode_EachRouterDrawsItsOwnLaneSeed(t *testing.T) {
	rng := utils.TestRng()
	first := newAutobahnFullnodeEnv(t, rng).common
	second := newAutobahnFullnodeEnv(t, rng).common
	committee, _ := atypes.GenCommittee(rng, 10)
	epoch := atypes.GenEpochWithCommittee(rng, committee)
	senders := genSenders(rng, 1000)

	firstLanes := pickLanes(first.lanePickers.OrPanic("a full node has lane pickers").ForEpoch(epoch), senders, allReachable)
	secondLanes := pickLanes(second.lanePickers.OrPanic("a full node has lane pickers").ForEpoch(epoch), senders, allReachable)

	// Routers with independent seeds agree on about 1/10 of the senders.
	same := 0
	for i := range senders {
		if firstLanes[i] == secondLanes[i] {
			same++
		}
	}
	require.Less(t, float64(same)/float64(len(senders)), 0.3)
}

func TestGigaFullnode_RPCConnectionsAndBlockSyncWithAllValidators(t *testing.T) {
	rng := utils.TestRng()
	committee, keys := atypes.GenCommittee(rng, 2)
	state, _ := testDataState(t, committee)
	opened := make(chan string, 2)
	closed := make(chan string, 2)
	rpcServer := ethrpc.NewServer()
	t.Cleanup(rpcServer.Stop)
	lanes := &sendProxyService{requests: make(chan hexutil.Bytes, 1)}
	require.NoError(t, rpcServer.RegisterName("eth", lanes))
	wsHandler := rpcServer.WebsocketHandler([]string{"*"})
	httpServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		opened <- r.URL.Path
		defer func() { closed <- r.URL.Path }()
		wsHandler.ServeHTTP(w, r)
	}))
	t.Cleanup(httpServer.Close)
	endpoint := *utils.OrPanic1(url.Parse("ws" + strings.TrimPrefix(httpServer.URL, "http")))
	addrs := map[atypes.PublicKey]GigaNodeAddr{}
	var listeners []*tcp.Listener
	var nodeKeys []NodeSecretKey
	var disconnect []chan struct{}
	for _, key := range keys {
		nodeKey := makeKey(rng)
		addr := tcp.TestReserveAddr()
		listener, err := tcp.Listen(addr)
		require.NoError(t, err)
		t.Cleanup(func() { require.NoError(t, listener.Close()) })
		listeners = append(listeners, listener)
		nodeKeys = append(nodeKeys, nodeKey)
		disconnect = append(disconnect, make(chan struct{}))
		addrs[key.Public()] = GigaNodeAddr{Key: nodeKey.Public(), HostPort: tcp.HostPort{Hostname: addr.Addr().String(), Port: addr.Port()}}
	}
	router, err := NewGigaFullnodeRouter(&GigaRouterCommonConfig{
		ValidatorAddrs:  addrs,
		AllowLocalAddrs: true,
		DialInterval:    time.Second,
		App:             abevm.NewProxy(newTestApp(testAppStateJSON(rng))),
	}, makeKey(rng), state, newTestSigner(1, 0))
	require.NoError(t, err)
	subscribed := make(chan int, 2)
	require.NoError(t, scope.Run(t.Context(), func(ctx context.Context, s scope.Scope) error {
		for i, listener := range listeners {
			s.SpawnBg(func() error {
				c, err := listener.AcceptOrClose(ctx)
				if err != nil {
					return err
				}
				return utils.IgnoreAfterCancel(ctx, utils.IgnoreCancel(scope.Run(ctx, func(ctx context.Context, peerScope scope.Scope) error {
					peerScope.SpawnBg(func() error { return utils.IgnoreAfterCancel(ctx, c.Run(ctx)) })
					peerURL := endpoint
					peerURL.Path = fmt.Sprintf("/%d", i)
					hConn, err := handshake(ctx, c, handshakeSpec{
						NodeKey: nodeKeys[i],
						Giga: utils.Some(gigaHandshakeSpec{
							ValidatorKey: utils.Some(keys[i]),
							EVMRPC:       peerURL,
						}),
						IsServer: true,
					})
					if err != nil {
						return err
					}
					server := rpc.NewServer[giga.API]()
					peerScope.SpawnBg(func() error { return utils.IgnoreAfterCancel(ctx, server.Run(ctx, hConn.conn)) })
					peerScope.SpawnBg(func() error {
						return giga.StreamFullCommitQCs.Serve(ctx, server, func(ctx context.Context, stream rpc.Stream[*apb.FullCommitQC, *gigapb.StreamFullCommitQCsReq]) error {
							if _, err := stream.Recv(ctx); err != nil {
								return err
							}
							if err := utils.Send(ctx, subscribed, i); err != nil {
								return err
							}
							<-ctx.Done()
							return ctx.Err()
						})
					})
					_, _, err = utils.RecvOrClosed(ctx, disconnect[i])
					return err
				})))
			})
		}
		s.SpawnBg(func() error { return utils.IgnoreCancel(router.runCommitteeConnections(ctx)) })
		for range keys {
			if _, err := utils.Recv(ctx, opened); err != nil {
				return err
			}
		}
		// A send reaches a validator through the lane client that the full node
		// dialed. The full node stores that client just after the endpoint opens and
		// signals nothing, so the send retries until a lane is reachable.
		raw := utils.OrPanic1(signedEVMStateTestTx(t, 0).MarshalBinary())
		sendCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
		defer cancel()
		for {
			_, err := router.InsertTx(sendCtx, raw)
			if err == nil {
				break
			}
			if !errors.Is(err, abevm.ErrLaneUnavailable) {
				return err
			}
			if err := utils.Sleep(sendCtx, 10*time.Millisecond); err != nil {
				return fmt.Errorf("no lane became reachable for the send: %w", err)
			}
		}
		got, err := utils.Recv(ctx, lanes.requests)
		if err != nil {
			return err
		}
		if err := utils.TestDiff(hexutil.Bytes(raw), got); err != nil {
			return err
		}
		first, err := utils.Recv(ctx, subscribed)
		if err != nil {
			return err
		}
		next, err := utils.Recv(ctx, subscribed)
		if err != nil {
			return err
		}
		if next == first {
			return fmt.Errorf("block-sync must run with both validators")
		}
		close(disconnect[first])
		path, err := utils.Recv(ctx, closed)
		if err != nil {
			return err
		}
		if path != fmt.Sprintf("/%d", first) {
			return fmt.Errorf("closed RPC endpoint %s, want /%d", path, first)
		}
		return nil
	}))
	_, err = utils.Recv(t.Context(), closed)
	require.NoError(t, err)
	for _, key := range keys {
		for proxies := range router.proxies.RLock() {
			_, present := proxies[key.Public()]
			require.False(t, present)
		}
	}
}
