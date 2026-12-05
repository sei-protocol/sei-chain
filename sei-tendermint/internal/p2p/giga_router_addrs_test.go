package p2p

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"testing/synctest"
	"time"

	atypes "github.com/sei-protocol/sei-chain/sei-tendermint/autobahn/types"
	"github.com/sei-protocol/sei-chain/sei-tendermint/crypto/ed25519"
	"github.com/sei-protocol/sei-chain/sei-tendermint/internal/autobahn/data"
	"github.com/sei-protocol/sei-chain/sei-tendermint/internal/p2p/giga"
	"github.com/sei-protocol/sei-chain/sei-tendermint/libs/utils"
	"github.com/sei-protocol/sei-chain/sei-tendermint/libs/utils/require"
	"github.com/sei-protocol/sei-chain/sei-tendermint/libs/utils/scope"
	"github.com/sei-protocol/sei-chain/sei-tendermint/libs/utils/tcp"
	tmtypes "github.com/sei-protocol/sei-chain/sei-tendermint/types"
)

// testValidatorAddrs returns an empty address store that reads its Anchor from state.
func testValidatorAddrs(state *data.State) *giga.ValidatorAddrs {
	return giga.NewValidatorAddrs(state, false)
}

// testReceive admits ann to table on the first epoch of state's Anchor that has its signer, the epoch
// the signer's announcement arrives on. It returns an error if no epoch of the Anchor has the signer.
func testReceive(table *giga.ValidatorAddrs, state *data.State, ann *atypes.SignedValidatorAddrAnnouncement) error {
	for _, epoch := range state.Anchor().Load().Epochs {
		if epoch != nil && epoch.Committee().HasReplica(ann.Key()) {
			return table.Receive(epoch, ann)
		}
	}
	return fmt.Errorf("signer %v is in neither epoch of the Anchor", ann.Key())
}

// gossipedAddr returns the dial address of validator that addrs holds, as the dial loop sees it.
func gossipedAddr(addrs *giga.ValidatorAddrs, validator atypes.PublicKey) (GigaNodeAddr, bool) {
	return (&GigaRouterCommon{cfg: &GigaRouterCommonConfig{}, validatorAddrs: addrs}).validatorAddr(validator)
}

// testAddrAnnouncement returns a valid announcement of key at version, pointing at host:port.
func testAddrAnnouncement(rng utils.Rng, key atypes.SecretKey, version uint64, hostPort string) *atypes.SignedValidatorAddrAnnouncement {
	node := makeKey(rng)
	return key.SignValidatorAddr(atypes.ValidatorAddrAnnouncement{
		Version: version,
		ValidatorAddr: atypes.ValidatorAddr{
			Key:      ed25519.PublicKey(node.Public()),
			HostPort: utils.OrPanic1(tcp.ParseHostPort(hostPort)),
		},
	}, ed25519.SecretKey(node))
}

func TestValidatorAddrGossipTakesPrecedenceOverBook(t *testing.T) {
	rng := utils.TestRng()
	member := atypes.GenSecretKey(rng)
	epochs := newSettledEpochs(t, testEpoch(1, map[atypes.PublicKey]uint64{member.Public(): 1}))
	table := testValidatorAddrs(epochs.state)
	require.NoError(t, testReceive(table, epochs.state, testAddrAnnouncement(rng, member, 1, "gossip.example:26656")))
	book := GigaNodeAddr{Key: makeKey(rng).Public(), HostPort: tcp.HostPort{Hostname: "book.example", Port: 26656}}
	router := &GigaRouterCommon{
		cfg:            &GigaRouterCommonConfig{ValidatorAddrs: map[atypes.PublicKey]GigaNodeAddr{member.Public(): book}},
		validatorAddrs: table,
	}
	got, ok := router.validatorAddr(member.Public())
	require.True(t, ok)
	require.Equal(t, tcp.HostPort{Hostname: "gossip.example", Port: 26656}, got.HostPort)
}

func TestValidatorAddrPersistentPeerBookWinsOverGossip(t *testing.T) {
	rng := utils.TestRng()
	member := atypes.GenSecretKey(rng)
	epochs := newSettledEpochs(t, testEpoch(1, map[atypes.PublicKey]uint64{member.Public(): 1}))
	table := testValidatorAddrs(epochs.state)
	require.NoError(t, testReceive(table, epochs.state, testAddrAnnouncement(rng, member, 1, "gossip.example:26656")))
	nodeKey := makeKey(rng)
	book := GigaNodeAddr{Key: nodeKey.Public(), HostPort: tcp.HostPort{Hostname: "book.example", Port: 26656}}
	router := &GigaRouterCommon{
		cfg: &GigaRouterCommonConfig{
			ValidatorAddrs:    map[atypes.PublicKey]GigaNodeAddr{member.Public(): book},
			PersistentPeerIDs: map[tmtypes.NodeID]struct{}{nodeKey.Public().NodeID(): {}},
		},
		validatorAddrs: table,
	}
	got, ok := router.validatorAddr(member.Public())
	require.True(t, ok)
	require.NoError(t, utils.TestDiff(book, got))
}

// An announcement refused before the Anchor admits its signer is learned when it is received again.
func TestValidatorAddrRefusedBeforeAnchorAdmissionIsLearnedWhenReceivedAgain(t *testing.T) {
	rng := utils.TestRng()
	stay := atypes.GenSecretKey(rng)
	joiner := atypes.GenSecretKey(rng)
	epochs := newSettledEpochs(t, testEpoch(1, map[atypes.PublicKey]uint64{stay.Public(): 1}))
	addrs := testValidatorAddrs(epochs.state)
	ann := testAddrAnnouncement(rng, joiner, 1, "joiner.example:26656")
	require.Error(t, testReceive(addrs, epochs.state, ann))
	_, ok := gossipedAddr(addrs, joiner.Public())
	require.False(t, ok)

	epochs.store(testEpoch(2, map[atypes.PublicKey]uint64{stay.Public(): 1, joiner.Public(): 1}))
	require.NoError(t, testReceive(addrs, epochs.state, ann))
	addr, ok := gossipedAddr(addrs, joiner.Public())
	require.True(t, ok)
	require.Equal(t, "joiner.example", addr.HostPort.Hostname)
}

// A member whose address arrives by gossip is dialed at that address. When the member leaves
// the committee its session stops and its gossiped entry is dropped.
func TestGigaRouterCommon_RunPerCommitteeMemberDialsGossipedMember(t *testing.T) {
	rng := utils.TestRng()
	keyA := atypes.GenSecretKey(rng)
	keyB := atypes.GenSecretKey(rng)
	a, b := keyA.Public(), keyB.Public()
	epochs := newSettledEpochs(t, testEpoch(1, map[atypes.PublicKey]uint64{a: 1, b: 1}))
	validatorAddrs := testValidatorAddrs(epochs.state)
	router := &GigaRouterCommon{cfg: &GigaRouterCommonConfig{}, data: epochs.state, validatorAddrs: validatorAddrs}
	dialed := make(chan GigaNodeAddr, 4)
	stopped := make(chan struct{}, 4)
	err := scope.Run(t.Context(), func(ctx context.Context, s scope.Scope) error {
		s.SpawnBg(func() error {
			return utils.IgnoreCancel(router.runPerCommitteeMember(ctx, false, func(ctx context.Context, validator atypes.PublicKey, addr GigaNodeAddr) error {
				if validator == b {
					dialed <- addr
					<-ctx.Done()
					stopped <- struct{}{}
				}
				return ctx.Err()
			}))
		})
		if err := testReceive(validatorAddrs, epochs.state, testAddrAnnouncement(rng, keyB, 1, "b.example:26656")); err != nil {
			return err
		}
		addr := <-dialed
		if err := utils.TestDiff(tcp.HostPort{Hostname: "b.example", Port: 26656}, addr.HostPort); err != nil {
			return err
		}

		epochs.store(testEpoch(2, map[atypes.PublicKey]uint64{a: 1}))
		<-stopped
		// The entry is dropped after the session stops.
		_, err := validatorAddrs.Subscribe().Wait(ctx, func(held giga.ValidatorAddrSnapshot) bool {
			_, ok := held.Get(b)
			return !ok
		})
		return err
	})
	require.NoError(t, err)
}

// A member whose gossiped address changes is stopped and redialed at the new address.
func TestGigaRouterCommon_RunPerCommitteeMemberRedialsChangedAddress(t *testing.T) {
	rng := utils.TestRng()
	keyB := atypes.GenSecretKey(rng)
	b := keyB.Public()
	epochs := newSettledEpochs(t, testEpoch(1, map[atypes.PublicKey]uint64{b: 1}))
	validatorAddrs := testValidatorAddrs(epochs.state)
	router := &GigaRouterCommon{cfg: &GigaRouterCommonConfig{}, data: epochs.state, validatorAddrs: validatorAddrs}
	dialed := make(chan GigaNodeAddr, 4)
	stopped := make(chan struct{}, 4)
	err := scope.Run(t.Context(), func(ctx context.Context, s scope.Scope) error {
		s.SpawnBg(func() error {
			return utils.IgnoreCancel(router.runPerCommitteeMember(ctx, false, func(ctx context.Context, validator atypes.PublicKey, addr GigaNodeAddr) error {
				dialed <- addr
				<-ctx.Done()
				stopped <- struct{}{}
				return ctx.Err()
			}))
		})
		if err := testReceive(validatorAddrs, epochs.state, testAddrAnnouncement(rng, keyB, 1, "b1.example:26656")); err != nil {
			return err
		}
		if err := utils.TestDiff("b1.example", (<-dialed).HostPort.Hostname); err != nil {
			return err
		}

		if err := testReceive(validatorAddrs, epochs.state, testAddrAnnouncement(rng, keyB, 2, "b2.example:26656")); err != nil {
			return err
		}
		<-stopped
		return utils.TestDiff("b2.example", (<-dialed).HostPort.Hostname)
	})
	require.NoError(t, err)
}

// A member that announces a new address in quick succession is dialed again no sooner than DialInterval
// after its first dial, and not at every address it announced.
func TestGigaRouterCommon_RunPerCommitteeMemberPacesRedials(t *testing.T) {
	rng := utils.TestRng()
	keyB := atypes.GenSecretKey(rng)
	b := keyB.Public()
	epochs := newSettledEpochs(t, testEpoch(1, map[atypes.PublicKey]uint64{b: 1}))
	validatorAddrs := testValidatorAddrs(epochs.state)
	const interval = 500 * time.Millisecond
	router := &GigaRouterCommon{cfg: &GigaRouterCommonConfig{DialInterval: interval}, data: epochs.state, validatorAddrs: validatorAddrs}
	type dial struct {
		host string
		at   time.Time
	}
	dialed := make(chan dial, 8)
	err := scope.Run(t.Context(), func(ctx context.Context, s scope.Scope) error {
		s.SpawnBg(func() error {
			return utils.IgnoreCancel(router.runPerCommitteeMember(ctx, false, func(ctx context.Context, _ atypes.PublicKey, addr GigaNodeAddr) error {
				dialed <- dial{host: addr.HostPort.Hostname, at: time.Now()}
				<-ctx.Done()
				return ctx.Err()
			}))
		})
		// The first session starts after this instant, so no later dial can precede start+interval.
		start := time.Now()
		if err := testReceive(validatorAddrs, epochs.state, testAddrAnnouncement(rng, keyB, 1, "b1.example:26656")); err != nil {
			return err
		}
		if err := utils.TestDiff("b1.example", (<-dialed).host); err != nil {
			return err
		}
		for version := uint64(2); version <= 4; version++ {
			if err := testReceive(validatorAddrs, epochs.state, testAddrAnnouncement(rng, keyB, version, fmt.Sprintf("b%d.example:26656", version))); err != nil {
				return err
			}
		}
		second := <-dialed
		if gap := second.at.Sub(start); gap < interval {
			return fmt.Errorf("second dial %v after the first session started, want at least %v", gap, interval)
		}
		// The member settles on the latest address. The flips arrive inside the first window and the
		// cancelled sessions hand their slot on, so the last dial is one interval after the first, not
		// one per flip.
		last := second
		for last.host != "b4.example" {
			last = <-dialed
		}
		if gap := last.at.Sub(start); gap >= 2*interval {
			return fmt.Errorf("last dial %v after the first session started, want less than %v", gap, 2*interval)
		}
		return nil
	})
	require.NoError(t, err)
}

func TestPacedSessionStart(t *testing.T) {
	now := time.Now()
	const interval = 10 * time.Second
	for name, tc := range map[string]struct{ prev, want time.Time }{
		"no previous session":                  {prev: time.Time{}, want: now},
		"previous began long ago":              {prev: now.Add(-time.Hour), want: now},
		"previous began just now":              {prev: now.Add(-time.Second), want: now.Add(9 * time.Second)},
		"previous began exactly one interval":  {prev: now.Add(-interval), want: now},
		"previous has not begun, slot passes":  {prev: now.Add(3 * time.Second), want: now.Add(3 * time.Second)},
		"previous begins now, next is delayed": {prev: now, want: now.Add(interval)},
	} {
		t.Run(name, func(t *testing.T) {
			require.Equal(t, tc.want, pacedSessionStart(tc.prev, now, interval))
		})
	}
}

// testPublishingRouter returns a validator router that publishes key's announcement of nodeKey at hp into table.
func testPublishingRouter(t *testing.T, state *data.State, table *giga.ValidatorAddrs, key atypes.SecretKey, nodeKey NodeSecretKey, hp tcp.HostPort) *gigaValidatorRouter {
	t.Helper()
	return &gigaValidatorRouter{
		GigaRouterCommon: &GigaRouterCommon{
			cfg:            &GigaRouterCommonConfig{},
			data:           state,
			validatorAddrs: table,
			key:            nodeKey,
			validatorKey:   utils.Some(key.Public()),
			selfAddr:       utils.Some(NodeAddress{NodeID: nodeKey.Public().NodeID(), Hostname: hp.Hostname, Port: hp.Port}),
			gigaSpec:       gigaHandshakeSpec{ValidatorKey: utils.Some(key), EVMRPC: testEVMRPCURL()},
		},
	}
}

// A validator's own announcement is verified like a peer's: one that peers would drop is refused, not stored.
func TestGigaValidatorRouter_PublishValidatorAddrIsVerified(t *testing.T) {
	rng := utils.TestRng()
	key := atypes.GenSecretKey(rng)
	epochs := newSettledEpochs(t, testEpoch(1, map[atypes.PublicKey]uint64{key.Public(): 1}))
	nodeKey := makeKey(rng)
	hp := tcp.HostPort{Hostname: "self.example", Port: 26656}

	table := testValidatorAddrs(epochs.state)
	router := testPublishingRouter(t, epochs.state, table, key, nodeKey, hp)
	router.publishValidatorAddr(1)
	addr, ok := gossipedAddr(table, key.Public())
	require.True(t, ok)
	require.NoError(t, utils.TestDiff(GigaNodeAddr{Key: nodeKey.Public(), HostPort: hp}, addr))

	// A key outside every Anchor epoch is refused, as it would be by any peer's table.
	outsider := atypes.GenSecretKey(rng)
	table = testValidatorAddrs(epochs.state)
	router = testPublishingRouter(t, epochs.state, table, outsider, nodeKey, hp)
	router.publishValidatorAddr(1)
	_, ok = gossipedAddr(table, outsider.Public())
	require.False(t, ok)
}

// A validator outside every Anchor epoch publishes nothing until it enters one.
func TestGigaValidatorRouter_RunPublishValidatorAddrWaitsForAnchorMembership(t *testing.T) {
	rng := utils.TestRng()
	key := atypes.GenSecretKey(rng)
	other := atypes.GenSecretKey(rng).Public()
	epochs := newSettledEpochs(t, testEpoch(1, map[atypes.PublicKey]uint64{other: 1}))
	table := testValidatorAddrs(epochs.state)
	nodeKey := makeKey(rng)
	hp := tcp.HostPort{Hostname: "self.example", Port: 26656}
	router := testPublishingRouter(t, epochs.state, table, key, nodeKey, hp)
	err := scope.Run(t.Context(), func(ctx context.Context, s scope.Scope) error {
		s.SpawnBg(func() error { return utils.IgnoreCancel(router.runPublishValidatorAddr(ctx)) })
		epochs.store(testEpoch(2, map[atypes.PublicKey]uint64{other: 1, key.Public(): 1}))
		_, err := table.Subscribe().Wait(ctx, func(held giga.ValidatorAddrSnapshot) bool { return held.Len() > 0 })
		return err
	})
	require.NoError(t, err)
	addr, ok := gossipedAddr(table, key.Public())
	require.True(t, ok)
	require.NoError(t, utils.TestDiff(GigaNodeAddr{Key: nodeKey.Public(), HostPort: hp}, addr))
}

// A peer that sends back a higher version of this validator's own announcement, as after a restart,
// makes the validator publish again above it.
func TestGigaValidatorRouter_RepublishesAboveHigherOwnVersion(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		rng := utils.TestRng()
		key := atypes.GenSecretKey(rng)
		epochs := newSettledEpochs(t, testEpoch(1, map[atypes.PublicKey]uint64{key.Public(): 1}))
		table := testValidatorAddrs(epochs.state)
		router := testPublishingRouter(t, epochs.state, table, key, makeKey(rng), tcp.HostPort{Hostname: "self.example", Port: 26656})
		const stale = uint64(1) << 62
		err := scope.Run(t.Context(), func(ctx context.Context, s scope.Scope) error {
			s.SpawnBg(func() error { return utils.IgnoreCancel(router.runPublishValidatorAddr(ctx)) })
			synctest.Wait()
			if testReceive(table, epochs.state, testAddrAnnouncement(rng, key, stale, "old.example:26656")) != nil {
				return errors.New("table refused a verified announcement")
			}
			synctest.Wait()
			ann, ok := table.Subscribe().Load().Get(key.Public())
			if !ok || ann.Msg().Version <= stale {
				return fmt.Errorf("own version after republish = %d, %v; want above %d", ann.Msg().Version, ok, stale)
			}
			addr, ok := gossipedAddr(table, key.Public())
			if !ok || addr.HostPort.Hostname != "self.example" {
				return fmt.Errorf("own address after republish = %v, %v; want self.example", addr.HostPort, ok)
			}
			return nil
		})
		require.NoError(t, err)
	})
}

// A validator whose announcement nothing supersedes publishes a higher version once ownAddrRefresh passes.
func TestGigaValidatorRouter_RefreshesOwnAddrAfterInterval(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		rng := utils.TestRng()
		key := atypes.GenSecretKey(rng)
		epochs := newSettledEpochs(t, testEpoch(1, map[atypes.PublicKey]uint64{key.Public(): 1}))
		table := testValidatorAddrs(epochs.state)
		router := testPublishingRouter(t, epochs.state, table, key, makeKey(rng), tcp.HostPort{Hostname: "self.example", Port: 26656})
		err := scope.Run(t.Context(), func(ctx context.Context, s scope.Scope) error {
			s.SpawnBg(func() error { return utils.IgnoreCancel(router.runPublishValidatorAddr(ctx)) })
			start := time.Now()
			held, err := table.Subscribe().Wait(ctx, func(held giga.ValidatorAddrSnapshot) bool {
				_, ok := held.Get(key.Public())
				return ok
			})
			if err != nil {
				return err
			}
			firstAnn, _ := held.Get(key.Public())
			first := firstAnn.Msg().Version
			held, err = table.Subscribe().Wait(ctx, func(held giga.ValidatorAddrSnapshot) bool {
				ann, ok := held.Get(key.Public())
				return ok && ann.Msg().Version > first
			})
			if err != nil {
				return err
			}
			if elapsed := time.Since(start); elapsed != 10*time.Minute {
				return fmt.Errorf("refresh after %v, want 10m0s", elapsed)
			}
			refreshed, _ := held.Get(key.Public())
			if got := refreshed.Msg().Version; got <= first {
				return fmt.Errorf("refreshed version = %d, want above %d", got, first)
			}
			return nil
		})
		require.NoError(t, err)
	})
}

// A validator that leaves an Anchor and enters again publishes a higher version the second time.
func TestGigaValidatorRouter_RunPublishValidatorAddrVersionRisesOnReentry(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		rng := utils.TestRng()
		key := atypes.GenSecretKey(rng)
		other := atypes.GenSecretKey(rng).Public()
		epochs := newSettledEpochs(t, testEpoch(1, map[atypes.PublicKey]uint64{key.Public(): 1}))
		table := testValidatorAddrs(epochs.state)
		router := testPublishingRouter(t, epochs.state, table, key, makeKey(rng), tcp.HostPort{Hostname: "self.example", Port: 26656})
		heldVersion := func() (uint64, bool) {
			ann, ok := table.Subscribe().Load().Get(key.Public())
			return ann.Msg().Version, ok
		}
		err := scope.Run(t.Context(), func(ctx context.Context, s scope.Scope) error {
			s.SpawnBg(func() error { return utils.IgnoreCancel(router.runPublishValidatorAddr(ctx)) })
			// Run also starts the committee pass, which drops this validator's entry once it leaves the Anchor.
			s.SpawnBg(func() error { return utils.IgnoreCancel(router.runPerCommitteeMember(ctx, false)) })
			// synctest.Wait returns once the router is durably blocked, so each step below is observed in order.
			synctest.Wait()
			first, ok := heldVersion()
			if !ok {
				return errors.New("no announcement published on entry")
			}
			epochs.store(testEpoch(2, map[atypes.PublicKey]uint64{other: 1}))
			synctest.Wait()
			epochs.store(testEpoch(3, map[atypes.PublicKey]uint64{key.Public(): 1}))
			synctest.Wait()
			second, ok := heldVersion()
			if !ok || second <= first {
				return fmt.Errorf("version after re-entry = %d, %v; want above %d", second, ok, first)
			}
			return nil
		})
		require.NoError(t, err)
	})
}
