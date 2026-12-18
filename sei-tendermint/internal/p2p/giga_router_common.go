package p2p

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/netip"
	"net/url"
	"path/filepath"
	"time"

	tmtypes "github.com/sei-protocol/sei-chain/sei-tendermint/types"

	ethrpc "github.com/ethereum/go-ethereum/rpc"
	"github.com/gorilla/websocket"

	ablockstore "github.com/sei-protocol/sei-chain/sei-tendermint/autobahn/blockstore"
	abevm "github.com/sei-protocol/sei-chain/sei-tendermint/autobahn/evm"
	atypes "github.com/sei-protocol/sei-chain/sei-tendermint/autobahn/types"
	"github.com/sei-protocol/sei-chain/sei-tendermint/internal/autobahn/data"
	"github.com/sei-protocol/sei-chain/sei-tendermint/internal/autobahn/producer"
	"github.com/sei-protocol/sei-chain/sei-tendermint/internal/p2p/giga"
	"github.com/sei-protocol/sei-chain/sei-tendermint/internal/p2p/rpc"
	"github.com/sei-protocol/sei-chain/sei-tendermint/libs/utils"
	"github.com/sei-protocol/sei-chain/sei-tendermint/libs/utils/scope"
	"github.com/sei-protocol/sei-chain/sei-tendermint/libs/utils/tcp"
)

// maxInboundFullnodePeers caps GigaRouterCommonConfig.MaxInboundFullnodePeers.
// Per-peer cost (~50-100 KB resident + ~8 goroutines + 1 fd) and NIC
// bandwidth bind well before this. Shard via an edge-fullnode tier if
// you need more.
const maxInboundFullnodePeers = 10000

var errGigaMembershipChanged = errors.New("inbound giga peer changed committee membership")

// errInboundFullnodeLimit is returned when a fullnode outside PersistentPeerIDs
// is refused because inboundFullnodeCap is already reached.
var errInboundFullnodeLimit = errors.New("inbound fullnode peer limit reached")

// GigaRouterCommon provides shared Autobahn networking and EVM RPC services.
type GigaRouterCommon struct {
	cfg             *GigaRouterCommonConfig
	key             atypes.NodeSecretKey
	data            *data.State
	service         *giga.Service
	poolIn          *giga.Pool[atypes.NodePublicKey, rpc.Server[giga.API]]
	poolInCommittee *giga.Pool[atypes.PublicKey, rpc.Server[giga.API]]
	poolOut         *giga.Pool[atypes.PublicKey, rpc.Client[giga.API]]
	proxies         utils.RWMutex[map[atypes.PublicKey]*laneClient]
	// laneRings returns the laneRing that evmProxy uses for each committee. It is
	// None on a validator, which admits every EVM tx into its own mempool.
	laneRings      utils.Option[*laneRingCache]
	validatorKey   utils.Option[atypes.PublicKey]
	mempool        utils.Option[*producer.State]
	signer         *abevm.Signer
	gigaSpec       gigaHandshakeSpec
	selfAddr       utils.Option[NodeAddress]
	validatorAddrs *giga.ValidatorAddrs

	// inboundFullnodeCount tracks inbound connections currently served the
	// block-sync subset. Persistent and block-sync peers do not consume it.
	inboundFullnodeCount utils.Mutex[*int64]
	inboundFullnodeCap   int64
}

// Common returns the shared router services.
func (r *GigaRouterCommon) Common() *GigaRouterCommon { return r }

// PeerCount returns the number of remote nodes this node holds a Giga connection with: each committee
// member other than this validator, dialled or dialling in, and each other node dialling in.
func (r *GigaRouterCommon) PeerCount() int {
	members := map[atypes.PublicKey]struct{}{}
	for _, member := range r.poolOut.Keys() {
		members[member] = struct{}{}
	}
	for _, member := range r.poolInCommittee.Keys() {
		members[member] = struct{}{}
	}
	if self, ok := r.validatorKey.Get(); ok {
		// A validator dials itself as a committee member.
		delete(members, self)
	}
	return len(members) + len(r.poolIn.Keys())
}

func (r *GigaRouterCommon) fillInboundHandshake(spec handshakeSpec) handshakeSpec {
	spec.Giga = utils.Some(r.gigaSpec)
	if r.selfAddr.IsPresent() {
		spec.SelfAddr = r.selfAddr
	}
	return spec
}

// BuildDataState validates the common config and returns an initialised data.State backed by
// blockStore. app supplies the epoch window and the chain ID, and genesisTimestamp is the
// timestamp of the first proposal.
//
// Whoever opened blockStore must close it after giga.Run returns, or immediately
// if construction of the GigaRouter fails. data.State never closes it.
func BuildDataState(
	cfg *GigaRouterCommonConfig,
	blockStore *ablockstore.Store,
	app *abevm.Proxy,
	genesisTimestamp time.Time,
) (*data.State, error) {
	if err := cfg.Verify(); err != nil {
		return nil, err
	}
	ds, err := data.NewState(&data.Config{App: app, GenesisTimestamp: genesisTimestamp}, blockStore)
	if err != nil {
		return nil, fmt.Errorf("data.NewState: %w", err)
	}
	return ds, nil
}

// runPushAppHashes pushes the app hash of each executed block to the data layer,
// in road order from its next app proposal. It waits on the app hash builder for
// each one, so it never runs ahead of execution.
func (r *GigaRouterCommon) runPushAppHashes(ctx context.Context) error {
	for n := r.data.NextAppProposal(); ; n++ {
		entry, err := r.cfg.AppHashBuilder.GetAppHash(ctx, uint64(n))
		if err != nil {
			return fmt.Errorf("AppHashBuilder.GetAppHash(%v): %w", n, err)
		}
		appHash := entry.AppHash()
		if err := r.data.PushAppHash(ctx, n, appHash[:]); err != nil {
			return fmt.Errorf("r.data.PushAppHash(%v): %w", n, err)
		}
	}
}

const (
	defaultEvmProxyCallTimeout = 2 * time.Second
	evmProxyDialTimeout        = 5 * time.Second
	evmProxyMaxBackoff         = 30 * time.Second
	evmProxyMaxInFlight        = 256
)

// evmProxyDialTarget returns the address at which to dial evmRPC on peerIP.
func evmProxyDialTarget(evmRPC url.URL, peerIP netip.Addr) string {
	port := evmRPC.Port()
	if port == "" {
		port = "80"
		if evmRPC.Scheme == "wss" {
			port = "443"
		}
	}
	return net.JoinHostPort(peerIP.Unmap().String(), port)
}

// dialEvmProxy dials the WebSocket EVM RPC evmRPC on peerIP, keeping the host
// of evmRPC for the HTTP Host header and TLS server name.
func dialEvmProxy(ctx context.Context, evmRPC url.URL, peerIP netip.Addr) (*ethrpc.Client, error) {
	target := evmProxyDialTarget(evmRPC, peerIP)
	var netDialer net.Dialer
	wsDialer := websocket.Dialer{
		ReadBufferSize:  1024,
		WriteBufferSize: 1024,
		NetDialContext: func(ctx context.Context, network, _ string) (net.Conn, error) {
			return netDialer.DialContext(ctx, network, target)
		},
	}
	return utils.WithTimeout1(ctx, evmProxyDialTimeout, func(ctx context.Context) (*ethrpc.Client, error) {
		return ethrpc.DialOptions(ctx, evmRPC.String(), ethrpc.WithWebsocketDialer(wsDialer))
	})
}

// nextBackoff doubles cur, capped at maxBackoff.
func nextBackoff(cur, maxBackoff time.Duration) time.Duration {
	if cur >= maxBackoff/2 {
		return maxBackoff
	}
	return cur * 2
}

// runEvmProxy maintains an EVM RPC client of validator's lane for the lifetime
// of its Giga connection. It dials the advertised EVM RPC port on peerIP, the
// address of the authenticated peer, and redials whenever callLane drops the client.
func (r *GigaRouterCommon) runEvmProxy(ctx context.Context, validator validatorHandshake, peerIP netip.Addr) error {
	if !r.cfg.AllowLocalAddrs && utils.IsLoopbackOrLinkLocalURL(validator.EVMRPC) {
		logger.Error("committee member advertised an unroutable EVM RPC; not learning its address",
			"validator", validator.auth.Key(), "evmRPC", validator.EVMRPC.String())
		return nil
	}
	key := validator.auth.Key()
	backoff := r.cfg.DialInterval
	for {
		client, err := dialEvmProxy(ctx, validator.EVMRPC, peerIP)
		if err != nil {
			logger.Info("evm proxy dial failed", "url", validator.EVMRPC.String(), "peerIP", peerIP, "err", err)
		} else {
			lane := newLaneClient(key, client)
			if err := r.runLane(ctx, lane); err != nil {
				return err
			}
			logger.Info("evm proxy client dropped; redialing", "validator", key, "url", validator.EVMRPC.String(), "peerIP", peerIP)
			// A lane that answered before it failed is redialed at once; one that never
			// answered is redialed with backoff, so a lane that accepts connections but
			// answers nothing is not redialed in a loop.
			if lane.answered() {
				backoff = r.cfg.DialInterval
				continue
			}
		}
		if err := utils.Sleep(ctx, backoff); err != nil {
			return err
		}
		backoff = nextBackoff(backoff, max(r.cfg.DialInterval, evmProxyMaxBackoff))
	}
}

// runLane registers lane as the EVM RPC client of its validator until callLane
// drops it or ctx is done, then closes it.
func (r *GigaRouterCommon) runLane(ctx context.Context, lane *laneClient) error {
	defer lane.client.Close()
	defer r.dropLane(lane)
	for proxies := range r.proxies.Lock() {
		proxies[lane.validator] = lane
	}
	return lane.dropped.Recv(ctx)
}

// RestoreMarkerFile returns the path of the marker file that a state sync restore
// writes in the persistent state dir psd.
func RestoreMarkerFile(psd string) string {
	return filepath.Join(psd, "state-sync-restore-pending")
}

// RestoreProofFile returns the path of the state sync proof file of the checkpoint that a
// state sync restore installs in the persistent state dir psd.
func RestoreProofFile(psd string) string {
	return filepath.Join(psd, "state-sync-proof")
}

// dialAndRunConn dials a peer, handshakes as a SeiGiga connection,
// registers the rpc client in poolOut, and runs runClient with the peer's
// validator handshake and IP for the connection's lifetime. It verifies the
// p2p node key against the selected address, requires a validator claim for
// expectedValidatorKey, and registers the client under that validator.
func (r *GigaRouterCommon) dialAndRunConn(
	ctx context.Context,
	expectedValidatorKey atypes.PublicKey,
	expectedNodeKey atypes.NodePublicKey,
	hp tcp.HostPort,
	runClient func(ctx context.Context, client rpc.Client[giga.API], validator validatorHandshake, peerIP netip.Addr) error,
) error {
	addrs, err := hp.Resolve(ctx)
	if err != nil {
		return fmt.Errorf("%v.Resolve(): %w", hp, err)
	}
	if len(addrs) == 0 {
		return fmt.Errorf("%v.Resolve() = []", hp)
	}
	return scope.Run(ctx, func(ctx context.Context, s scope.Scope) error {
		tcpConn, err := tcp.Dial(ctx, addrs[0])
		if err != nil {
			return fmt.Errorf("tcp.Dial(%v): %w", addrs[0], err)
		}
		s.SpawnBg(func() error { return tcpConn.Run(ctx) })
		hConn, err := utils.WithOptTimeout1(ctx, r.cfg.HandshakeTimeout, func(ctx context.Context) (*handshakedConn, error) {
			gigaSpec := r.gigaSpec
			gigaSpec.ExpectedNodeKey = utils.Some(expectedNodeKey)
			gigaSpec.ExpectedValidator = utils.Some(expectedValidatorKey)
			return handshake(ctx, tcpConn, handshakeSpec{
				NodeKey:  r.key,
				IsServer: false,
				SelfAddr: r.selfAddr,
				Giga:     utils.Some(gigaSpec),
			})
		})
		if err != nil {
			return fmt.Errorf("handshake(): %w", err)
		}
		gigaHS, ok := hConn.msg.Giga.Get()
		if !ok {
			return fmt.Errorf("not a sei giga connection")
		}
		peerKey := hConn.msg.NodeAuth.Key()
		if peerKey != expectedNodeKey {
			return fmt.Errorf("peer node key = %v, want %v", peerKey, expectedNodeKey)
		}
		validator, ok := gigaHS.Validator.Get()
		if !ok {
			return fmt.Errorf("committee member %v: %w", expectedValidatorKey, errMissingValidatorAuth)
		}
		if validator.auth.Key() != expectedValidatorKey {
			return fmt.Errorf("peer validator key = %v, want %v", validator.auth.Key(), expectedValidatorKey)
		}
		client := rpc.NewClient[giga.API]()
		return r.poolOut.InsertAndRun(ctx, expectedValidatorKey, client, func(ctx context.Context) error {
			return scope.Run(ctx, func(ctx context.Context, s scope.Scope) error {
				s.Spawn(func() error { return client.Run(ctx, hConn.conn) })
				Global.gigaNewConnsAt("out").Add(1)
				Global.gigaConnsAt("out").Add(1)
				defer Global.gigaConnsAt("out").Add(-1)
				return runClient(ctx, client, validator, tcpConn.RemoteAddr().Addr())
			})
		})
	})
}

// committeeMemberTask is work for one reachable committee member. It must run
// until ctx is cancelled; otherwise it is not restarted while the member stays
// in the committee.
type committeeMemberTask func(ctx context.Context, validator atypes.PublicKey, addr atypes.ValidatorAddr) error

// validatorAddr returns the dial address of a validator: the configured address if its node is a
// persistent peer, otherwise the gossiped address, otherwise the configured address.
func (r *GigaRouterCommon) validatorAddr(validator atypes.PublicKey) (atypes.ValidatorAddr, bool) {
	configured, hasConfigured := r.cfg.ValidatorAddrs[validator]
	if hasConfigured {
		// The operator pinned a persistent peer by node ID, so its address stands even when the
		// validator announces another.
		if _, persistent := r.cfg.PersistentPeerIDs[tmtypes.NodeIDFromPubKey(configured.NodeKey)]; persistent {
			return configured, true
		}
	}
	if ann, ok := r.validatorAddrs.Get(validator); ok {
		return ann.Msg().ValidatorAddr, true
	}
	return configured, hasConfigured
}

// memberEpochs returns the epochs of anchor whose members runPerCommitteeMember serves.
func memberEpochs(anchor data.Anchor, currentCommitteeOnly bool) []*atypes.Epoch {
	if currentCommitteeOnly {
		return []*atypes.Epoch{anchor.NextHeightEpoch()}
	}
	return anchor.Epochs[:]
}

// hasLane reports whether any epoch in epochs includes lane.
func hasLane(epochs []*atypes.Epoch, lane atypes.LaneID) bool {
	for _, ep := range epochs {
		if ep == nil || !ep.Committee().HasReplica(lane.Validator) {
			continue
		}
		for l := range ep.Committee().Lanes().All() {
			if l == lane {
				return true
			}
		}
	}
	return false
}

// runPerCommitteeMember runs tasks for each reachable member of the Anchor
// epochs, or of the commit epoch when currentCommitteeOnly is set.
func (r *GigaRouterCommon) runPerCommitteeMember(ctx context.Context, currentCommitteeOnly bool, tasks ...committeeMemberTask) error {
	type memberRunner struct {
		cancel context.CancelFunc
		done   chan struct{}
	}
	return scope.Run(ctx, func(ctx context.Context, s scope.Scope) error {
		spawned := map[atypes.LaneID]memberRunner{}
		// Anchor is republished on every persist batch, so the wait compares
		// the epoch indices it depends on rather than the Anchor value.
		epochOf := func(a data.Anchor) atypes.EpochIndex { return a.Epochs[0].EpochIndex() }

		for ctx.Err() == nil {
			anchor := r.data.Anchor().Load()
			commitEpoch := anchor.NextHeightEpoch()
			// A member of Epochs[0] may hold the only copy of a lane block, or of
			// the headers a CommitQC needs. Epochs[1] is the next committee while
			// the commit epoch is Epochs[0].
			epochs := memberEpochs(anchor, currentCommitteeOnly)
			// Gossiped addresses are kept only for Anchor members, so entries for
			// departed members are dropped even when no session was ever started.
			r.validatorAddrs.DropNonMembers()
			var departing []memberRunner
			for lane, runner := range spawned {
				if !hasLane(epochs, lane) {
					runner.cancel()
					departing = append(departing, runner)
					delete(spawned, lane)
				}
			}
			for _, runner := range departing {
				<-runner.done
			}
			for _, ep := range epochs {
				for lane := range ep.Committee().Lanes().All() {
					if _, ok := spawned[lane]; ok {
						continue
					}
					laneCtx, cancel := context.WithCancel(ctx)
					done := make(chan struct{})
					spawned[lane] = memberRunner{cancel: cancel, done: done}
					s.SpawnNamed(lane.Validator.String(), func() error {
						defer close(done)
						defer cancel()
						return r.runCommitteeMember(laneCtx, lane, currentCommitteeOnly, tasks...)
					})
				}
			}
			if _, err := r.data.Anchor().Wait(ctx, func(a data.Anchor) bool {
				return a.NextHeightEpoch().EpochIndex() != commitEpoch.EpochIndex() ||
					epochOf(a) != epochOf(anchor)
			}); err != nil {
				return err
			}
		}
		return ctx.Err()
	})
}

// runCommitteeMember runs tasks for lane until ctx is canceled or lane leaves the
// served epochs, restarting tasks when the member's dial address changes and
// pacing restarts by DialInterval.
func (r *GigaRouterCommon) runCommitteeMember(ctx context.Context, lane atypes.LaneID, currentCommitteeOnly bool, tasks ...committeeMemberTask) error {
	addrSub := r.validatorAddrs.Subscribe()
	var nextStart time.Time
	unaddressedLogged := false
	// The pass cancels ctx when lane leaves, but only after it observes the
	// Anchor change. Checking membership here stops a dial in that gap.
	inEpochs := func() bool {
		return hasLane(memberEpochs(r.data.Anchor().Load(), currentCommitteeOnly), lane)
	}
	for ctx.Err() == nil {
		if !inEpochs() {
			return nil
		}
		addr, ok := r.validatorAddr(lane.Validator)
		if !ok {
			if !unaddressedLogged {
				logger.Warn("committee member has no known address; not dialing yet", "validator", lane.Validator)
				unaddressedLogged = true
			}
			if _, err := addrSub.Wait(ctx, func(giga.ValidatorAddrSnapshot) bool {
				_, ok := r.validatorAddr(lane.Validator)
				return ok
			}); err != nil {
				return utils.IgnoreCancel(err)
			}
			continue
		}
		unaddressedLogged = false
		if err := utils.SleepUntil(ctx, nextStart); err != nil {
			return utils.IgnoreCancel(err)
		}
		if !inEpochs() {
			return nil
		}
		// Re-read the address after sleeping so rapid flips settle on the latest one.
		addr, ok = r.validatorAddr(lane.Validator)
		if !ok {
			continue
		}
		nextStart = time.Now().Add(r.cfg.DialInterval)
		addrChanged := false
		if err := utils.IgnoreCancel(scope.Run(ctx, func(ctx context.Context, ms scope.Scope) error {
			ms.SpawnBg(func() error {
				if _, err := addrSub.Wait(ctx, func(giga.ValidatorAddrSnapshot) bool {
					cur, ok := r.validatorAddr(lane.Validator)
					return !ok || cur != addr
				}); err != nil {
					return err
				}
				addrChanged = true
				ms.Cancel(nil)
				return nil
			})
			for _, task := range tasks {
				ms.Spawn(func() error { return task(ctx, lane.Validator, addr) })
			}
			return nil
		})); err != nil {
			return err
		}
		if !addrChanged {
			if _, err := addrSub.Wait(ctx, func(giga.ValidatorAddrSnapshot) bool {
				cur, ok := r.validatorAddr(lane.Validator)
				return !ok || cur != addr
			}); err != nil {
				return utils.IgnoreCancel(err)
			}
		}
	}
	return nil
}

// runUntilMembershipChange runs f until validator leaves all Anchor epochs.
// It returns errGigaMembershipChanged when a leave ends f.
func (r *GigaRouterCommon) runUntilMembershipChange(
	ctx context.Context,
	validator atypes.PublicKey,
	f func(ctx context.Context) error,
) error {
	return scope.Run(ctx, func(ctx context.Context, s scope.Scope) error {
		s.SpawnBg(func() error {
			if _, err := r.data.Anchor().Wait(ctx, func(anchor data.Anchor) bool {
				return !giga.InAnchor(anchor, validator)
			}); err != nil {
				return utils.IgnoreCancel(err)
			}
			return errGigaMembershipChanged
		})
		return f(ctx)
	})
}

// runInboundConn serves an inbound giga connection. A peer proving membership
// of an Anchor epoch is served as a validator; every other peer is served
// as a fullnode for the life of this socket.
func (r *GigaRouterCommon) runInboundConn(ctx context.Context, hConn *handshakedConn) error {
	gigaHS, ok := hConn.msg.Giga.Get()
	if !ok {
		return fmt.Errorf("not a SeiGiga connection")
	}
	if validator, ok := gigaHS.Validator.Get(); ok && giga.InAnchor(r.data.Anchor().Load(), validator.auth.Key()) {
		return r.runInboundValidator(ctx, hConn, validator)
	}
	return r.runInboundFullnode(ctx, hConn)
}

func (r *GigaRouterCommon) runInboundFullnode(ctx context.Context, hConn *handshakedConn) error {
	key := hConn.msg.NodeAuth.Key()
	server := rpc.NewServer[giga.API]()
	// Acquired before InsertAndRun, which evicts any live connection for this key.
	// A persistent or block-sync peer does not consume the cap.
	if _, skip := r.cfg.PersistentPeerIDs[tmtypes.NodeIDFromPubKey(key)]; !skip {
		for count := range r.inboundFullnodeCount.Lock() {
			if *count >= r.inboundFullnodeCap {
				return fmt.Errorf("%w (%d)", errInboundFullnodeLimit, r.inboundFullnodeCap)
			}
			*count++
		}
		defer func() {
			for count := range r.inboundFullnodeCount.Lock() {
				*count--
			}
		}()
	}
	return r.poolIn.InsertAndRun(ctx, key, server, func(ctx context.Context) error {
		return r.runInboundMux(ctx, server, hConn, func(ctx context.Context) error {
			return r.service.RunServer(ctx, server, false)
		})
	})
}

func (r *GigaRouterCommon) runInboundValidator(ctx context.Context, hConn *handshakedConn, validator validatorHandshake) error {
	key := hConn.msg.NodeAuth.Key()
	member := validator.auth.Key()
	server := rpc.NewServer[giga.API]()
	if err := r.poolInCommittee.InsertAndRun(ctx, member, server, func(ctx context.Context) error {
		return r.runUntilMembershipChange(ctx, member, func(ctx context.Context) error {
			return r.runInboundMux(ctx, server, hConn, func(ctx context.Context) error {
				return r.service.RunServer(ctx, server, true)
			})
		})
	}); err != nil {
		return fmt.Errorf("validator %s, node %s: %w", member, key, err)
	}
	return nil
}

func (r *GigaRouterCommon) runInboundMux(
	ctx context.Context,
	server rpc.Server[giga.API],
	hConn *handshakedConn,
	serve func(ctx context.Context) error,
) error {
	return scope.Run(ctx, func(ctx context.Context, s scope.Scope) error {
		// Background: a membership change must cancel the mux. Spawn would
		// keep this scope alive until the peer closes the socket.
		s.SpawnBg(func() error { return server.Run(ctx, hConn.conn) })
		Global.gigaNewConnsAt("in").Add(1)
		Global.gigaConnsAt("in").Add(1)
		defer Global.gigaConnsAt("in").Add(-1)
		if err := serve(ctx); err != nil {
			return fmt.Errorf("inbound from %v: %w", hConn.msg.NodeAuth.Key(), err)
		}
		return nil
	})
}
