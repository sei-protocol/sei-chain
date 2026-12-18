package giga

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
	"testing/synctest"

	abapp "github.com/sei-protocol/sei-chain/sei-tendermint/autobahn/app"

	abevm "github.com/sei-protocol/sei-chain/sei-tendermint/autobahn/evm"

	"github.com/sei-protocol/sei-chain/sei-tendermint/autobahn/blockstore"
	"github.com/sei-protocol/sei-chain/sei-tendermint/autobahn/types"
	"github.com/sei-protocol/sei-chain/sei-tendermint/internal/autobahn/data"
	"github.com/sei-protocol/sei-chain/sei-tendermint/internal/autobahn/epoch"
	"github.com/sei-protocol/sei-chain/sei-tendermint/internal/p2p/conn"
	pb "github.com/sei-protocol/sei-chain/sei-tendermint/internal/p2p/giga/pb"
	"github.com/sei-protocol/sei-chain/sei-tendermint/internal/p2p/mux"
	"github.com/sei-protocol/sei-chain/sei-tendermint/internal/p2p/rpc"
	"github.com/sei-protocol/sei-chain/sei-tendermint/libs/utils"
	"github.com/sei-protocol/sei-chain/sei-tendermint/libs/utils/require"
	"github.com/sei-protocol/sei-chain/sei-tendermint/libs/utils/scope"
	"github.com/sei-protocol/sei-chain/sei-tendermint/libs/utils/tcp"
)

// receiveOK admits ann to a and returns the error Receive returns.
func receiveOK(a *testAddrs, ann *types.Signed[types.ValidatorAddrAnnouncement]) error {
	return a.Receive(ann)
}

// testAddrs is a ValidatorAddrs.
type testAddrs = ValidatorAddrs

// testSnapshot is a snapshot of a testAddrs.
type testSnapshot = ValidatorAddrSnapshot

// newAddrsOn returns a ValidatorAddrs that reads its Anchor from anchor, admits local hosts, and holds
// anns once each is received without refusal.
func newAddrsOn(t *testing.T, anchor utils.AtomicRecv[data.Anchor], anns ...*types.Signed[types.ValidatorAddrAnnouncement]) *testAddrs {
	a := newValidatorAddrs(anchor, true)
	for _, ann := range anns {
		require.NoError(t, receiveOK(a, ann))
	}
	return a
}

// newAddrs returns a ValidatorAddrs whose first Anchor epoch has member as its only validator, and whose
// second epoch has a key drawn from rng. It admits local hosts.
func newAddrs(t *testing.T, rng utils.Rng, member types.SecretKey) *testAddrs {
	anchor := utils.NewAtomicSend(addrAnchor(addrEpoch(0, member), addrEpoch(1, types.GenSecretKey(rng))))
	return newAddrsOn(t, anchor.Subscribe())
}

// hasAddr reports whether a holds an announcement of validator.
func hasAddr(a *testAddrs, validator types.PublicKey) bool {
	_, ok := a.Subscribe().Load().Get(validator)
	return ok
}

// waitAddrs waits until a holds at least n announcements.
func waitAddrs(ctx context.Context, a *testAddrs, n int) error {
	_, err := a.Subscribe().Wait(ctx, func(s testSnapshot) bool { return s.Len() >= n })
	return err
}

func signedAddr(key types.SecretKey, version uint64) *types.Signed[types.ValidatorAddrAnnouncement] {
	return signedAddrAt(key, version, tcp.HostPort{Hostname: "validator.example", Port: 26656})
}

// signedAddrAt returns an announcement by key at version, pointing at hostPort.
func signedAddrAt(key types.SecretKey, version uint64, hostPort tcp.HostPort) *types.Signed[types.ValidatorAddrAnnouncement] {
	node := addrNodeKey(utils.TestRng())
	return key.Sign(types.ValidatorAddrAnnouncement{
		Version: version,
		ChainID: types.TestChainID,
		ValidatorAddr: types.ValidatorAddr{
			NodeKey:  node.Public(),
			HostPort: hostPort,
		},
	})
}

// addrEpoch returns the epoch with index whose committee is keys.
func addrEpoch(index types.EpochIndex, keys ...types.SecretKey) *types.Epoch {
	weights := map[types.PublicKey]uint64{}
	for _, key := range keys {
		weights[key.Public()] = 1
	}
	return types.NewEpoch(index, types.RoadHeight(index), utils.OrPanic1(types.NewCommittee(types.TestChainID, weights)), types.TestEpochParams(1))
}

// addrAnchor returns the Anchor of the epochs cur and next.
func addrAnchor(cur, next *types.Epoch) data.Anchor {
	return data.Anchor{Epochs: [2]*types.Epoch{cur, next}}
}

// addrState returns a data state of chainID whose Anchor is anchor.
func addrState(t *testing.T, anchor data.Anchor, chainID abevm.ChainID) *data.State {
	t.Helper()
	registry, err := epoch.TestGenesisRegistryWithParams(anchor.Epochs[0].Committee(), 1, types.DefaultEpochParams())
	require.NoError(t, err)
	state, err := data.NewState(&data.Config{App: abapp.TestEpochAppOnChain(registry, chainID)}, blockstore.NewTestStore(t))
	require.NoError(t, err)
	data.TestSetAnchor(state, anchor)
	return state
}

// addrService returns a Service whose Anchor is anchor and whose table verifies announcements as
// NewValidatorAddrs does, holding anns. Call it inside synctest.Test for a test that runs in one.
func addrService(t *testing.T, anchor data.Anchor, anns ...*types.Signed[types.ValidatorAddrAnnouncement]) *Service {
	t.Helper()
	state := addrState(t, anchor, types.TestChainID)
	addrs := NewValidatorAddrs(state, true)
	for _, ann := range anns {
		require.NoError(t, admit(addrs, anchor, ann))
	}
	return &Service{data: state, validatorAddrs: addrs}
}

// admit receives ann if anchor has its signer, and returns an error otherwise.
func admit(a *testAddrs, anchor data.Anchor, ann *types.Signed[types.ValidatorAddrAnnouncement]) error {
	if !InAnchor(anchor, ann.Key()) {
		return fmt.Errorf("signer %v is in neither epoch of the Anchor", ann.Key())
	}
	return a.Receive(ann)
}

// helloMsg is the message that opens the stream of epoch index.
func helloMsg(index types.EpochIndex) *pb.ValidatorAddrMsg {
	return ValidatorAddrMsgConv.Encode(ValidatorAddrMsg{Epoch: index})
}

// annMsg is the message that carries ann on the stream of epoch index.
func annMsg(index types.EpochIndex, ann *types.Signed[types.ValidatorAddrAnnouncement]) *pb.ValidatorAddrMsg {
	return ValidatorAddrMsgConv.Encode(ValidatorAddrMsg{Epoch: index, Announcement: utils.Some(ann)})
}

// pipe returns the server and client ends of an in-memory connection, both already running.
func pipe(ctx context.Context, s scope.Scope) (rpc.Server[API], rpc.Client[API]) {
	serverConn, clientConn := conn.NewTestConn()
	server := rpc.NewServer[API]()
	client := rpc.NewClient[API]()
	s.SpawnBg(func() error { return utils.IgnoreAfterCancel(ctx, server.Run(ctx, serverConn)) })
	s.SpawnBg(func() error { return utils.IgnoreAfterCancel(ctx, client.Run(ctx, clientConn)) })
	return server, client
}

// startStream connects a listener to a dialer.
func startStream(ctx context.Context, s scope.Scope, listener, dialer *Service) {
	server, client := pipe(ctx, s)
	s.SpawnBg(func() error {
		return utils.IgnoreAfterCancel(ctx, listener.serverStreamValidatorAddrs(ctx, server))
	})
	s.SpawnBg(func() error {
		return utils.IgnoreAfterCancel(ctx, dialer.clientStreamValidatorAddrs(ctx, client))
	})
}

// A peer holding a table for every possible member of every Anchor epoch is relayed in full.
func TestValidatorAddrStreamRelaysFullTable(t *testing.T) {
	ctx := t.Context()
	rng := utils.TestRng()
	keys0 := rng.GenSliceN(types.MaxValidators, types.GenSecretKey)
	keys1 := rng.GenSliceN(types.MaxValidators, types.GenSecretKey)
	var anns []*types.Signed[types.ValidatorAddrAnnouncement]
	for i, key := range append(keys0, keys1...) {
		anns = append(anns, signedAddr(key, uint64(i+1)))
	}
	anchor := addrAnchor(addrEpoch(0, keys0...), addrEpoch(1, keys1...))
	source := addrService(t, anchor, anns...)
	sink := addrService(t, anchor)
	err := scope.Run(ctx, func(ctx context.Context, s scope.Scope) error {
		startStream(ctx, s, source, sink)
		return waitAddrs(ctx, sink.validatorAddrs, len(anns))
	})
	require.NoError(t, err)
}

// A rejected announcement is dropped without ending the stream: a valid one sent after it still arrives.
func TestValidatorAddrStreamSurvivesRejectedAnnouncement(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx := t.Context()
		rng := utils.TestRng()
		first, bad, last := types.GenSecretKey(rng), types.GenSecretKey(rng), types.GenSecretKey(rng)
		anchor := addrAnchor(addrEpoch(0, first, bad, last), addrEpoch(1, types.GenSecretKey(rng)))
		source := addrService(t, anchor, signedAddr(first, 1))
		sink := addrService(t, anchor)
		// A table that does not admit local hosts refuses bad's loopback announcement.
		sink.validatorAddrs = newValidatorAddrs(sink.data.Anchor(), false)
		loopback := tcp.HostPort{Hostname: "127.0.0.1", Port: 26656}
		err := scope.Run(ctx, func(ctx context.Context, s scope.Scope) error {
			startStream(ctx, s, source, sink)
			if err := waitAddrs(ctx, sink.validatorAddrs, 1); err != nil {
				return err
			}
			if err := receiveOK(source.validatorAddrs, signedAddrAt(bad, 1, loopback)); err != nil {
				return err
			}
			if err := receiveOK(source.validatorAddrs, signedAddr(last, 1)); err != nil {
				return err
			}
			// The stream delivers in order, so last arriving also means bad was processed.
			return waitAddrs(ctx, sink.validatorAddrs, 2)
		})
		require.NoError(t, err)
		require.True(t, hasAddr(sink.validatorAddrs, last.Public()))
		require.False(t, hasAddr(sink.validatorAddrs, bad.Public()))
	})
}

// Every connection starts with the full table, so a peer that comes back after a network event
// is brought up to date.
func TestValidatorAddrStreamSendsFullTableOnEveryConnection(t *testing.T) {
	ctx := t.Context()
	rng := utils.TestRng()
	keys := rng.GenSliceN(3, types.GenSecretKey)
	var anns []*types.Signed[types.ValidatorAddrAnnouncement]
	for i, key := range keys {
		anns = append(anns, signedAddr(key, uint64(i+1)))
	}
	anchor := addrAnchor(addrEpoch(0, keys...), addrEpoch(1, types.GenSecretKey(rng)))
	source := addrService(t, anchor, anns...)
	for range 2 {
		sink := addrService(t, anchor)
		err := scope.Run(ctx, func(ctx context.Context, s scope.Scope) error {
			startStream(ctx, s, source, sink)
			return waitAddrs(ctx, sink.validatorAddrs, len(anns))
		})
		require.NoError(t, err)
		for _, ann := range anns {
			require.True(t, hasAddr(sink.validatorAddrs, ann.Key()))
		}
	}
}

// A peer that was offline during an update receives it on reconnect, including a validator it has
// never seen and a newer version of one it already held.
func TestValidatorAddrOfflinePeerReceivesMissedUpdatesOnReconnect(t *testing.T) {
	ctx := t.Context()
	rng := utils.TestRng()
	known, joiner := types.GenSecretKey(rng), types.GenSecretKey(rng)
	anchor := addrAnchor(addrEpoch(0, known, joiner), addrEpoch(1, types.GenSecretKey(rng)))
	source := addrService(t, anchor, signedAddr(known, 1))
	sink := addrService(t, anchor)
	err := scope.Run(ctx, func(ctx context.Context, s scope.Scope) error {
		startStream(ctx, s, source, sink)
		return waitAddrs(ctx, sink.validatorAddrs, 1)
	})
	require.NoError(t, err)
	require.Equal(t, uint64(1), versionOf(sink.validatorAddrs, known.Public()))

	// The sink is offline here: no stream connects it to the source.
	require.NoError(t, receiveOK(source.validatorAddrs, signedAddr(known, 2)))
	require.NoError(t, receiveOK(source.validatorAddrs, signedAddr(joiner, 1)))

	err = scope.Run(ctx, func(ctx context.Context, s scope.Scope) error {
		startStream(ctx, s, source, sink)
		_, err := sink.validatorAddrs.Subscribe().Wait(ctx, func(testSnapshot) bool {
			return versionOf(sink.validatorAddrs, known.Public()) == 2 && hasAddr(sink.validatorAddrs, joiner.Public())
		})
		return err
	})
	require.NoError(t, err)
	require.Equal(t, uint64(2), versionOf(sink.validatorAddrs, known.Public()))
}

// versionOf returns the held announcement version of validator in a, or 0 if a holds none.
func versionOf(a *testAddrs, validator types.PublicKey) uint64 {
	if ann, ok := a.Subscribe().Load().Get(validator); ok {
		return ann.Msg().Version
	}
	return 0
}

// Snapshots are the same when they hold the same announcements, whichever values hold them.
func TestValidatorAddrSnapshotSame(t *testing.T) {
	rng := utils.TestRng()
	a, b := types.GenSecretKey(rng), types.GenSecretKey(rng)
	node := addrNodeKey(rng)
	msg := types.ValidatorAddrAnnouncement{
		Version: 1,
		ChainID: types.TestChainID,
		ValidatorAddr: types.ValidatorAddr{
			NodeKey:  node.Public(),
			HostPort: tcp.HostPort{Hostname: "a.example", Port: 26656},
		},
	}
	newer := msg
	newer.Version = 2
	snapshot := func(anns ...*types.Signed[types.ValidatorAddrAnnouncement]) testSnapshot {
		s := emptyValidatorAddrSnapshot()
		for _, ann := range anns {
			s = s.with(ann)
		}
		return s
	}
	held := a.Sign(msg)
	for name, tc := range map[string]struct {
		other testSnapshot
		same  bool
	}{
		"same value":                    {other: snapshot(held), same: true},
		"equal announcement, new value": {other: snapshot(a.Sign(msg)), same: true},
		"higher version":                {other: snapshot(a.Sign(newer))},
		"extra validator":               {other: snapshot(held, b.Sign(msg))},
		"empty":                         {other: snapshot()},
	} {
		t.Run(name, func(t *testing.T) {
			require.Equal(t, tc.same, snapshot(held).Same(tc.other))
			require.Equal(t, tc.same, tc.other.Same(snapshot(held)))
		})
	}
}

// A stale announcement leaves the held snapshot unchanged.
func TestValidatorAddrsKeepNewestVersion(t *testing.T) {
	rng := utils.TestRng()
	key := types.GenSecretKey(rng)
	addrs := newAddrs(t, rng, key)
	require.NoError(t, receiveOK(addrs, signedAddr(key, 2)))
	before := addrs.Subscribe().Load()
	require.NoError(t, receiveOK(addrs, signedAddr(key, 1)))
	require.True(t, before.Same(addrs.Subscribe().Load()))
	require.Equal(t, uint64(2), versionOf(addrs, key.Public()))
}

// A table refuses an announcement of another chain as a violation and does not store it.
func TestValidatorAddrsRefuseAnnouncementOfAnotherChain(t *testing.T) {
	rng := utils.TestRng()
	member := types.GenSecretKey(rng)
	other := func(ep *types.Epoch) *types.Epoch { return types.TestEpochOnChain(ep, types.OtherTestChainID) }
	anchor := addrAnchor(other(addrEpoch(0, member)), other(addrEpoch(1, types.GenSecretKey(rng))))
	addrs := NewValidatorAddrs(addrState(t, anchor, types.OtherTestChainID), true)
	err := addrs.Receive(signedAddr(member, 1))
	require.ErrorIs(t, err, errValidatorAddrViolation)
	require.ErrorIs(t, err, types.ErrWrongChainID{Got: types.TestChainID, Want: types.OtherTestChainID})
	_, held := addrs.Get(member.Public())
	require.False(t, held)
}

// DropNonMembers drops the announcements of the validators in neither epoch of the Anchor, and publishes a new
// snapshot only then.
func TestValidatorAddrsDropNonMembers(t *testing.T) {
	rng := utils.TestRng()
	stay, leave, other := types.GenSecretKey(rng), types.GenSecretKey(rng), types.GenSecretKey(rng)
	anchors := utils.NewAtomicSend(addrAnchor(addrEpoch(0, stay, leave), addrEpoch(1, other)))
	addrs := newAddrsOn(t, anchors.Subscribe(), signedAddr(stay, 1), signedAddr(leave, 1))
	before := addrs.Subscribe().Load()
	addrs.DropNonMembers()
	require.True(t, before.Same(addrs.Subscribe().Load()))
	anchors.Store(addrAnchor(addrEpoch(0, stay), addrEpoch(1, other)))
	addrs.DropNonMembers()
	require.False(t, before.Same(addrs.Subscribe().Load()))
	require.True(t, hasAddr(addrs, stay.Public()))
	require.False(t, hasAddr(addrs, leave.Public()))
}

// Announcements flood across every pairing of roles that can connect: a validator dialing a validator,
// a full node dialing a validator, and a full node dialing a full node.
func TestValidatorAddrsReachValidatorsAndFullNodes(t *testing.T) {
	ctx := t.Context()
	rng := utils.TestRng()
	registry, keys := epoch.GenRegistry(rng, 2)
	env := newTestEnv(registry)
	v1, v2 := env.AddNode(t, keys[0]), env.AddNode(t, keys[1])
	validatorAddrs1 := newAddrsOn(t, v1.data.Anchor(), signedAddr(keys[0], 1))
	validatorAddrs2 := newAddrsOn(t, v2.data.Anchor(), signedAddr(keys[1], 1))
	v1.service = NewService(v1.consensus, validatorAddrs1)
	v2.service = NewService(v2.consensus, validatorAddrs2)
	newFullNode := func() (*data.State, *testAddrs, *Service) {
		dataState, err := data.NewState(&data.Config{App: abapp.TestEpochApp(registry)}, blockstore.NewTestStore(t))
		require.NoError(t, err)
		addrs := newAddrsOn(t, dataState.Anchor())
		return dataState, addrs, NewFullNodeService(dataState, addrs)
	}
	fullData1, fullAddrs1, full1 := newFullNode()
	fullData2, fullAddrs2, full2 := newFullNode()
	err := scope.Run(ctx, func(ctx context.Context, s scope.Scope) error {
		for _, run := range []func(context.Context) error{v1.Run, v2.Run, fullData1.Run, full1.Run, fullData2.Run, full2.Run} {
			s.SpawnBg(func() error { return utils.IgnoreAfterCancel(ctx, run(ctx)) })
		}
		connect := func(listener, dialer *Service, listenerIsCommittee bool) {
			server, client := pipe(ctx, s)
			s.SpawnBg(func() error {
				return utils.IgnoreAfterCancel(ctx, listener.RunServer(ctx, server, listenerIsCommittee))
			})
			s.SpawnBg(func() error {
				return utils.IgnoreAfterCancel(ctx, dialer.RunClient(ctx, client, keys[0].Public(), false))
			})
		}
		connect(v1.service, v2.service, true)
		connect(v1.service, full1, false)
		connect(full1, full2, false)
		for _, addrs := range []*testAddrs{validatorAddrs1, validatorAddrs2, fullAddrs1, fullAddrs2} {
			holdsAll := func(testSnapshot) bool {
				return hasAddr(addrs, keys[0].Public()) && hasAddr(addrs, keys[1].Public())
			}
			if _, err := addrs.Subscribe().Wait(ctx, holdsAll); err != nil {
				return err
			}
		}
		return nil
	})
	require.NoError(t, err)
}

// An announcement whose signer has left the Anchor is dropped without an error and not stored, so an
// entry cannot outlive the DropNonMembers that would have dropped it.
func TestValidatorAddrsDropsSignerThatLeftAnchor(t *testing.T) {
	rng := utils.TestRng()
	key, next := types.GenSecretKey(rng), types.GenSecretKey(rng)
	left := addrEpoch(0, key)
	anchors := utils.NewAtomicSend(addrAnchor(left, addrEpoch(1, next)))
	addrs := newValidatorAddrs(anchors.Subscribe(), true)
	anchors.Store(addrAnchor(addrEpoch(1, next), addrEpoch(2, types.GenSecretKey(rng))))
	addrs.DropNonMembers()
	require.NoError(t, addrs.Receive(signedAddr(key, 1)))
	require.False(t, hasAddr(addrs, key.Public()))
}

// A repeat of a held version is dropped before its signature is checked, so a forged repeat is not a
// violation and the held entry is kept.
func TestValidatorAddrsHeldVersionRepeatIsDropped(t *testing.T) {
	rng := utils.TestRng()
	member, other := types.GenSecretKey(rng), types.GenSecretKey(rng)
	anchors := utils.NewAtomicSend(addrAnchor(addrEpoch(0, member), addrEpoch(1, other)))
	addrs := newValidatorAddrs(anchors.Subscribe(), true)
	held := signedAddr(member, 1)
	require.NoError(t, addrs.Receive(held))

	forged := tamperedAddr(t, held, tcp.HostPort{Hostname: "evil.example", Port: 26656})
	require.NoError(t, addrs.Receive(forged))
	require.NoError(t, addrs.Receive(held))
	stored, ok := addrs.Subscribe().Load().Get(member.Public())
	require.True(t, ok)
	require.Equal(t, tcp.HostPort{Hostname: "validator.example", Port: 26656}, stored.Msg().HostPort)
}

// An entry the receiver dropped is not resent on the same stream, because the sender knows the peer
// held it. It returns once a new connection starts, which sends the full table.
func TestValidatorAddrDroppedEntryReturnsOnReconnect(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx := t.Context()
		rng := utils.TestRng()
		dropped, marker := types.GenSecretKey(rng), types.GenSecretKey(rng)
		anchor := addrAnchor(addrEpoch(0, dropped, marker), addrEpoch(1, types.GenSecretKey(rng)))
		source := addrService(t, anchor, signedAddr(dropped, 1))
		sink := addrService(t, anchor)
		// The sink's Anchor is moved on its own, so the stream's Anchor stays the same.
		sinkAnchors := utils.NewAtomicSend(anchor)
		sink.validatorAddrs = newValidatorAddrs(sinkAnchors.Subscribe(), true)
		var absentAfterMarker bool
		err := scope.Run(ctx, func(ctx context.Context, s scope.Scope) error {
			startStream(ctx, s, source, sink)
			if err := waitAddrs(ctx, sink.validatorAddrs, 1); err != nil {
				return err
			}
			// The sink's table drops dropped, which the Anchor below no longer admits. The stream's own Anchor is
			// unchanged, so the stream keeps running.
			sinkAnchors.Store(addrAnchor(addrEpoch(0, marker), addrEpoch(1, types.GenSecretKey(rng))))
			sink.validatorAddrs.DropNonMembers()
			// The stream delivers in order, so once the marker has arrived anything the source would
			// have resent before it has been received.
			if err := receiveOK(source.validatorAddrs, signedAddr(marker, 1)); err != nil {
				return err
			}
			if _, err := sink.validatorAddrs.Subscribe().Wait(ctx, func(testSnapshot) bool { return hasAddr(sink.validatorAddrs, marker.Public()) }); err != nil {
				return err
			}
			synctest.Wait()
			absentAfterMarker = !hasAddr(sink.validatorAddrs, dropped.Public())
			return nil
		})
		require.NoError(t, err)
		require.True(t, absentAfterMarker)

		// The sink's Anchor admits dropped again, so the entry the reconnect sends is accepted.
		sinkAnchors.Store(addrAnchor(addrEpoch(0, marker), addrEpoch(1, dropped)))
		err = scope.Run(ctx, func(ctx context.Context, s scope.Scope) error {
			startStream(ctx, s, source, sink)
			_, err := sink.validatorAddrs.Subscribe().Wait(ctx, func(testSnapshot) bool { return versionOf(sink.validatorAddrs, dropped.Public()) == 1 })
			return err
		})
		require.NoError(t, err)
	})
}

// A message the protocol does not allow is a violation: the server side returns it, which closes the
// connection.
func TestValidatorAddrViolationEndsServerStream(t *testing.T) {
	rng := utils.TestRng()
	member, joiner, outsider := types.GenSecretKey(rng), types.GenSecretKey(rng), types.GenSecretKey(rng)
	anchor := addrAnchor(addrEpoch(0, member), addrEpoch(1, joiner))
	badSig := types.SignedValidatorAddrAnnouncementConv.Encode(signedAddr(member, 1))
	badSig.Msg.Version = new(uint64(2))
	tooLong := types.SignedValidatorAddrAnnouncementConv.Encode(signedAddr(member, 1))
	tooLong.Msg.Addr.HostPort.Hostname = new(strings.Repeat("h", 254))
	badKeyLen := types.SignedValidatorAddrAnnouncementConv.Encode(signedAddr(member, 1))
	badKeyLen.Msg.Addr.NodeKey.Ed25519 = []byte("short")
	badPort := types.SignedValidatorAddrAnnouncementConv.Encode(signedAddr(member, 1))
	badPort.Msg.Addr.HostPort.Port = new(uint32(1 << 16))
	for _, tc := range []struct {
		name string
		msgs []*pb.ValidatorAddrMsg
	}{
		{name: "missing epoch", msgs: []*pb.ValidatorAddrMsg{{}}},
		{name: "first message carries an announcement", msgs: []*pb.ValidatorAddrMsg{annMsg(0, signedAddr(member, 1))}},
		{name: "announcement missing", msgs: []*pb.ValidatorAddrMsg{helloMsg(0), helloMsg(0)}},
		{name: "wrong epoch", msgs: []*pb.ValidatorAddrMsg{helloMsg(0), annMsg(1, signedAddr(member, 1))}},
		{name: "signer not in the epoch", msgs: []*pb.ValidatorAddrMsg{helloMsg(0), annMsg(0, signedAddr(outsider, 1))}},
		{name: "signer in the other epoch", msgs: []*pb.ValidatorAddrMsg{helloMsg(0), annMsg(0, signedAddr(joiner, 1))}},
		{name: "bad signature", msgs: []*pb.ValidatorAddrMsg{helloMsg(0), {Epoch: new(uint64(0)), Announcement: badSig}}},
		{name: "unmarshal failure", msgs: []*pb.ValidatorAddrMsg{helloMsg(0), {Epoch: new(uint64(0)), Announcement: tooLong}}},
		{name: "node key of the wrong length", msgs: []*pb.ValidatorAddrMsg{helloMsg(0), {Epoch: new(uint64(0)), Announcement: badKeyLen}}},
		{name: "port out of range", msgs: []*pb.ValidatorAddrMsg{helloMsg(0), {Epoch: new(uint64(0)), Announcement: badPort}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				ctx := t.Context()
				err := scope.Run(ctx, func(ctx context.Context, s scope.Scope) error {
					server, client := pipe(ctx, s)
					serverErr := utils.NewAtomicSend[error](nil)
					service := addrService(t, anchor)
					s.SpawnBg(func() error {
						serverErr.Store(service.serverStreamValidatorAddrs(ctx, server))
						return nil
					})
					stream, err := StreamValidatorAddrs.Call(ctx, client)
					if err != nil {
						return err
					}
					for _, msg := range tc.msgs {
						if err := stream.Send(ctx, msg); err != nil {
							return err
						}
					}
					// Once every goroutine is blocked the server has either failed the stream or is waiting for
					// a message that will not come.
					synctest.Wait()
					if err := serverErr.Load(); !errors.Is(err, errValidatorAddrViolation) {
						return fmt.Errorf("server stream ended with %v, want a violation", err)
					}
					return nil
				})
				require.NoError(t, err)
			})
		})
	}
}

// A server holds a stream for an epoch its Anchor does not have yet, and exchanges nothing on it until
// the Anchor does.
func TestValidatorAddrServerWaitsForItsAnchor(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx := t.Context()
		rng := utils.TestRng()
		now, next, future := types.GenSecretKey(rng), types.GenSecretKey(rng), types.GenSecretKey(rng)
		ep1, ep2 := addrEpoch(1, next), addrEpoch(2, future)
		server := addrService(t, addrAnchor(addrEpoch(0, now), ep1))
		err := scope.Run(ctx, func(ctx context.Context, s scope.Scope) error {
			serverEnd, client := pipe(ctx, s)
			serverErr := utils.NewAtomicSend[error](nil)
			s.SpawnBg(func() error {
				serverErr.Store(server.serverStreamValidatorAddrs(ctx, serverEnd))
				return nil
			})
			stream, err := StreamValidatorAddrs.Call(ctx, client)
			if err != nil {
				return err
			}
			if err := stream.Send(ctx, helloMsg(2)); err != nil {
				return err
			}
			if err := stream.Send(ctx, annMsg(2, signedAddr(future, 1))); err != nil {
				return err
			}
			synctest.Wait()
			if hasAddr(server.validatorAddrs, future.Public()) {
				return errors.New("the server admitted an announcement before its Anchor had the epoch")
			}
			if err := serverErr.Load(); err != nil {
				return err
			}

			data.TestSetAnchor(server.data, addrAnchor(ep1, ep2))
			synctest.Wait()
			if !hasAddr(server.validatorAddrs, future.Public()) {
				return errors.New("the server did not admit the announcement once its Anchor had the epoch")
			}
			return serverErr.Load()
		})
		require.NoError(t, err)
	})
}

// A server closes the stream of an epoch its Anchor has passed, without failing the connection.
func TestValidatorAddrServerClosesStreamOfPassedEpoch(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx := t.Context()
		rng := utils.TestRng()
		server := addrService(t, addrAnchor(addrEpoch(1, types.GenSecretKey(rng)), addrEpoch(2, types.GenSecretKey(rng))))
		err := scope.Run(ctx, func(ctx context.Context, s scope.Scope) error {
			serverEnd, client := pipe(ctx, s)
			serverErr := utils.NewAtomicSend[error](nil)
			s.SpawnBg(func() error {
				serverErr.Store(server.serverStreamValidatorAddrs(ctx, serverEnd))
				return nil
			})
			stream, err := StreamValidatorAddrs.Call(ctx, client)
			if err != nil {
				return err
			}
			if err := stream.Send(ctx, helloMsg(0)); err != nil {
				return err
			}
			_, err = stream.Recv(ctx)
			if !errors.Is(err, mux.ErrRemoteClosed) {
				return fmt.Errorf("client stream ended with %v, want %v", err, mux.ErrRemoteClosed)
			}
			synctest.Wait()
			return serverErr.Load()
		})
		require.NoError(t, err)
	})
}

// A peer that closes a stream before it sends the hello ends that stream only: the server does not fail
// the connection, and the peer's next stream on it still carries announcements.
func TestValidatorAddrServerSurvivesPeerClosingBeforeHello(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx := t.Context()
		rng := utils.TestRng()
		member := types.GenSecretKey(rng)
		anchor := addrAnchor(addrEpoch(0, member), addrEpoch(1, types.GenSecretKey(rng)))
		server := addrService(t, anchor, signedAddr(member, 1))
		err := scope.Run(ctx, func(ctx context.Context, s scope.Scope) error {
			serverEnd, client := pipe(ctx, s)
			serverErr := utils.NewAtomicSend[error](nil)
			s.SpawnBg(func() error {
				serverErr.Store(server.serverStreamValidatorAddrs(ctx, serverEnd))
				return nil
			})
			early, err := StreamValidatorAddrs.Call(ctx, client)
			if err != nil {
				return err
			}
			early.Close()
			synctest.Wait()
			if err := serverErr.Load(); err != nil {
				return fmt.Errorf("server ended the connection with %v, want it kept open", err)
			}

			stream, err := StreamValidatorAddrs.Call(ctx, client)
			if err != nil {
				return err
			}
			if err := stream.Send(ctx, helloMsg(0)); err != nil {
				return err
			}
			raw, err := stream.Recv(ctx)
			if err != nil {
				return fmt.Errorf("stream after the early close: %w", err)
			}
			msg, err := ValidatorAddrMsgConv.Decode(raw)
			if err != nil {
				return err
			}
			if ann, ok := msg.Announcement.Get(); !ok || ann.Key() != member.Public() {
				return fmt.Errorf("stream after the early close carried %v, want the announcement of %v", msg, member.Public())
			}
			return serverErr.Load()
		})
		require.NoError(t, err)
	})
}

// The streams follow the Anchor: a stream opens for an epoch that enters it, and the stream of an epoch
// that leaves it stops carrying announcements.
func TestValidatorAddrStreamsFollowAnchor(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx := t.Context()
		rng := utils.TestRng()
		a, b, c, d := types.GenSecretKey(rng), types.GenSecretKey(rng), types.GenSecretKey(rng), types.GenSecretKey(rng)
		// a is only in epoch 0, d only in epoch 2.
		ep0, ep1, ep2 := addrEpoch(0, a, b), addrEpoch(1, b, c), addrEpoch(2, c, d)
		source := addrService(t, addrAnchor(ep0, ep1), signedAddr(a, 1))
		sink := addrService(t, addrAnchor(ep0, ep1))
		err := scope.Run(ctx, func(ctx context.Context, s scope.Scope) error {
			startStream(ctx, s, source, sink)
			if err := waitAddrs(ctx, sink.validatorAddrs, 1); err != nil {
				return err
			}
			synctest.Wait()
			if hasAddr(sink.validatorAddrs, d.Public()) {
				return errors.New("the sink holds d before any stream carried it")
			}

			// The sink's Anchor passes epoch 0, so its stream for epoch 0 ends. The source still holds epoch 0,
			// so it admits a's new version, which the sink must not receive on that stream.
			data.TestSetAnchor(sink.data, addrAnchor(ep1, ep2))
			synctest.Wait()
			if err := receiveOK(source.validatorAddrs, signedAddr(a, 2)); err != nil {
				return err
			}
			synctest.Wait()
			if got := versionOf(sink.validatorAddrs, a.Public()); got != 1 {
				return fmt.Errorf("sink holds a at version %d after its epoch 0 stream ended, want 1", got)
			}

			// The source's Anchor passes epoch 0 and enters epoch 2, where d is a member.
			data.TestSetAnchor(source.data, addrAnchor(ep1, ep2))
			if err := admit(source.validatorAddrs, addrAnchor(ep1, ep2), signedAddr(d, 1)); err != nil {
				return err
			}
			if _, err := sink.validatorAddrs.Subscribe().Wait(ctx, func(testSnapshot) bool { return hasAddr(sink.validatorAddrs, d.Public()) }); err != nil {
				return err
			}
			synctest.Wait()
			return utils.TestDiff(uint64(1), versionOf(sink.validatorAddrs, a.Public()))
		})
		require.NoError(t, err)
	})
}

// A listener whose Anchor moves past an epoch closes that epoch's stream without failing the dialer, whose
// Anchor still holds the epoch. The dialer's other streams keep carrying announcements.
func TestValidatorAddrDialerSurvivesListenerPassingEpoch(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx := t.Context()
		rng := utils.TestRng()
		a, b, c := types.GenSecretKey(rng), types.GenSecretKey(rng), types.GenSecretKey(rng)
		ep0, ep1, ep2 := addrEpoch(0, a, b), addrEpoch(1, b, c), addrEpoch(2, c)
		source := addrService(t, addrAnchor(ep0, ep1), signedAddr(b, 1))
		sink := addrService(t, addrAnchor(ep0, ep1))
		dialerReturned := utils.NewAtomicSend(false)
		err := scope.Run(ctx, func(ctx context.Context, s scope.Scope) error {
			server, client := pipe(ctx, s)
			s.SpawnBg(func() error {
				return utils.IgnoreAfterCancel(ctx, source.serverStreamValidatorAddrs(ctx, server))
			})
			s.SpawnBg(func() error {
				_ = sink.clientStreamValidatorAddrs(ctx, client)
				dialerReturned.Store(true)
				return nil
			})
			if err := waitAddrs(ctx, sink.validatorAddrs, 1); err != nil {
				return err
			}

			data.TestSetAnchor(source.data, addrAnchor(ep1, ep2))
			synctest.Wait()
			if dialerReturned.Load() {
				return errors.New("the dialer ended its streams when the listener closed one")
			}

			if err := receiveOK(source.validatorAddrs, signedAddr(b, 2)); err != nil {
				return err
			}
			_, err := sink.validatorAddrs.Subscribe().Wait(ctx, func(testSnapshot) bool { return versionOf(sink.validatorAddrs, b.Public()) == 2 })
			return err
		})
		require.NoError(t, err)
	})
}

// peerMsg is one message a recording peer received: the hello that opened a stream, or an announcement.
type peerMsg struct {
	epoch     types.EpochIndex
	hello     bool
	validator types.PublicKey
	version   uint64
}

// recordingPeer serves the validator address streams of a dialing Service. Each stream must open with a
// hello, after which the peer sends the messages reply returns for the hello's epoch, and records every
// message it receives.
func recordingPeer(ctx context.Context, s scope.Scope, reply func(types.EpochIndex) []*pb.ValidatorAddrMsg) (*utils.AtomicSend[[]peerMsg], rpc.Client[API]) {
	received := utils.NewAtomicSend([]peerMsg{})
	// The streams of the peer record concurrently, so each append holds the lock across its Load and Store.
	guard := utils.NewMutex(&received)
	record := func(msg peerMsg) {
		for log := range guard.Lock() {
			log.Store(append(log.Load(), msg))
		}
	}
	server, client := pipe(ctx, s)
	s.SpawnBg(func() error {
		return utils.IgnoreAfterCancel(ctx, StreamValidatorAddrs.Serve(ctx, server, func(ctx context.Context, stream validatorAddrStream) error {
			raw, err := stream.Recv(ctx)
			if err != nil {
				return err
			}
			hello, err := ValidatorAddrMsgConv.Decode(raw)
			if err != nil {
				return err
			}
			if hello.Announcement.IsPresent() {
				return fmt.Errorf("the first message carries an announcement")
			}
			record(peerMsg{epoch: hello.Epoch, hello: true})
			for _, msg := range reply(hello.Epoch) {
				if err := stream.Send(ctx, msg); err != nil {
					return err
				}
			}
			for {
				raw, err := stream.Recv(ctx)
				if errors.Is(err, mux.ErrRemoteClosed) {
					return nil
				}
				if err != nil {
					return err
				}
				msg, err := ValidatorAddrMsgConv.Decode(raw)
				if err != nil {
					return err
				}
				ann, ok := msg.Announcement.Get()
				if !ok {
					return fmt.Errorf("announcement missing")
				}
				record(peerMsg{epoch: msg.Epoch, validator: ann.Key(), version: ann.Msg().Version})
			}
		}))
	})
	return &received, client
}

// helloEpochs returns the epochs of the hellos msgs holds, in order.
func helloEpochs(msgs []peerMsg) []types.EpochIndex {
	var epochs []types.EpochIndex
	for _, msg := range msgs {
		if msg.hello {
			epochs = append(epochs, msg.epoch)
		}
	}
	return epochs
}

// sameEpochs returns an error unless got holds the epochs of want, in any order.
func sameEpochs(want, got []types.EpochIndex) error {
	return utils.TestDiff(slices.Sorted(slices.Values(want)), slices.Sorted(slices.Values(got)))
}

// announcedVersions returns the versions of validator that msgs holds announcements of, in order.
func announcedVersions(msgs []peerMsg, validator types.PublicKey) []uint64 {
	var versions []uint64
	for _, msg := range msgs {
		if !msg.hello && msg.validator == validator {
			versions = append(versions, msg.version)
		}
	}
	return versions
}

// A dialer opens one stream for each epoch in its Anchor, and another when the Anchor moves to a new epoch.
func TestValidatorAddrDialerOpensOneStreamPerAnchorEpoch(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx := t.Context()
		rng := utils.TestRng()
		ep0, ep1, ep2 := addrEpoch(0, types.GenSecretKey(rng)), addrEpoch(1, types.GenSecretKey(rng)), addrEpoch(2, types.GenSecretKey(rng))
		dialer := addrService(t, addrAnchor(ep0, ep1))
		err := scope.Run(ctx, func(ctx context.Context, s scope.Scope) error {
			received, client := recordingPeer(ctx, s, func(types.EpochIndex) []*pb.ValidatorAddrMsg { return nil })
			s.SpawnBg(func() error {
				return utils.IgnoreAfterCancel(ctx, dialer.clientStreamValidatorAddrs(ctx, client))
			})
			if _, err := received.Subscribe().Wait(ctx, func(msgs []peerMsg) bool { return len(helloEpochs(msgs)) >= 2 }); err != nil {
				return err
			}
			synctest.Wait()
			if err := sameEpochs([]types.EpochIndex{0, 1}, helloEpochs(received.Load())); err != nil {
				return err
			}

			data.TestSetAnchor(dialer.data, addrAnchor(ep1, ep2))
			if _, err := received.Subscribe().Wait(ctx, func(msgs []peerMsg) bool { return len(helloEpochs(msgs)) >= 3 }); err != nil {
				return err
			}
			synctest.Wait()
			return sameEpochs([]types.EpochIndex{0, 1, 2}, helloEpochs(received.Load()))
		})
		require.NoError(t, err)
	})
}

// An announcement the peer sent us is echoed back to it once, and each newer version is sent once. The peer
// holds the echoed version already and drops it.
func TestValidatorAddrVersionIsSentOnce(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx := t.Context()
		rng := utils.TestRng()
		key := types.GenSecretKey(rng)
		anchor := addrAnchor(addrEpoch(0, key), addrEpoch(1, types.GenSecretKey(rng)))
		sink := addrService(t, anchor)
		err := scope.Run(ctx, func(ctx context.Context, s scope.Scope) error {
			received, client := recordingPeer(ctx, s, func(index types.EpochIndex) []*pb.ValidatorAddrMsg {
				if index != 0 {
					return nil
				}
				return []*pb.ValidatorAddrMsg{annMsg(0, signedAddr(key, 2))}
			})
			s.SpawnBg(func() error {
				return utils.IgnoreAfterCancel(ctx, sink.clientStreamValidatorAddrs(ctx, client))
			})
			if err := waitAddrs(ctx, sink.validatorAddrs, 1); err != nil {
				return err
			}
			if _, err := received.Subscribe().Wait(ctx, func(msgs []peerMsg) bool {
				return len(announcedVersions(msgs, key.Public())) >= 1
			}); err != nil {
				return err
			}
			if err := receiveOK(sink.validatorAddrs, signedAddr(key, 2)); err != nil {
				return err
			}
			if err := receiveOK(sink.validatorAddrs, signedAddr(key, 3)); err != nil {
				return err
			}
			if _, err := received.Subscribe().Wait(ctx, func(msgs []peerMsg) bool {
				return len(announcedVersions(msgs, key.Public())) >= 2
			}); err != nil {
				return err
			}
			synctest.Wait()
			return utils.TestDiff([]uint64{2, 3}, announcedVersions(received.Load(), key.Public()))
		})
		require.NoError(t, err)
	})
}

// A validator that is a member of both Anchor epochs is sent once on each epoch's stream, and no more.
func TestValidatorAddrMemberOfBothEpochsIsSentOnEachStream(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx := t.Context()
		rng := utils.TestRng()
		a, b, c := types.GenSecretKey(rng), types.GenSecretKey(rng), types.GenSecretKey(rng)
		anchor := addrAnchor(addrEpoch(0, a, b), addrEpoch(1, b, c))
		sink := addrService(t, anchor, signedAddr(a, 1), signedAddr(b, 1), signedAddr(c, 1))
		err := scope.Run(ctx, func(ctx context.Context, s scope.Scope) error {
			received, client := recordingPeer(ctx, s, func(types.EpochIndex) []*pb.ValidatorAddrMsg { return nil })
			s.SpawnBg(func() error {
				return utils.IgnoreAfterCancel(ctx, sink.clientStreamValidatorAddrs(ctx, client))
			})
			if _, err := received.Subscribe().Wait(ctx, func(msgs []peerMsg) bool { return len(msgs) >= 2+4 }); err != nil {
				return err
			}
			synctest.Wait()
			var epochsOfB, epochsOfA, epochsOfC []types.EpochIndex
			for _, msg := range received.Load() {
				switch {
				case msg.hello:
				case msg.validator == a.Public():
					epochsOfA = append(epochsOfA, msg.epoch)
				case msg.validator == b.Public():
					epochsOfB = append(epochsOfB, msg.epoch)
				case msg.validator == c.Public():
					epochsOfC = append(epochsOfC, msg.epoch)
				}
			}
			if err := utils.TestDiff([]types.EpochIndex{0}, epochsOfA); err != nil {
				return err
			}
			if err := sameEpochs([]types.EpochIndex{0, 1}, epochsOfB); err != nil {
				return err
			}
			return utils.TestDiff([]types.EpochIndex{1}, epochsOfC)
		})
		require.NoError(t, err)
	})
}

// A table entry is sent to the peer once, and is not repeated.
func TestValidatorAddrAnnouncementIsSentOnce(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx := t.Context()
		rng := utils.TestRng()
		key, other := types.GenSecretKey(rng), types.GenSecretKey(rng)
		anchor := addrAnchor(addrEpoch(0, key, other), addrEpoch(1, types.GenSecretKey(rng)))
		sink := addrService(t, anchor, signedAddr(key, 1))
		err := scope.Run(ctx, func(ctx context.Context, s scope.Scope) error {
			received, client := recordingPeer(ctx, s, func(types.EpochIndex) []*pb.ValidatorAddrMsg { return nil })
			s.SpawnBg(func() error {
				return utils.IgnoreAfterCancel(ctx, sink.clientStreamValidatorAddrs(ctx, client))
			})
			if _, err := received.Subscribe().Wait(ctx, func(msgs []peerMsg) bool { return len(announcedVersions(msgs, key.Public())) > 0 }); err != nil {
				return err
			}
			// A table change that leaves the entry as it was republishes the table, which must not resend it.
			if err := receiveOK(sink.validatorAddrs, signedAddr(other, 1)); err != nil {
				return err
			}
			if _, err := received.Subscribe().Wait(ctx, func(msgs []peerMsg) bool { return len(announcedVersions(msgs, other.Public())) > 0 }); err != nil {
				return err
			}
			synctest.Wait()
			return utils.TestDiff([]uint64{1}, announcedVersions(received.Load(), key.Public()))
		})
		require.NoError(t, err)
	})
}

// A peer that pushes beyond validatorAddrRate is held back, not cut off: its surplus is received as
// the rate refills, and the stream stays open.
func TestValidatorAddrSurplusIsHeldBackWithoutEndingStream(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx := t.Context()
		rng := utils.TestRng()
		key, marker := types.GenSecretKey(rng), types.GenSecretKey(rng)
		anchor := addrAnchor(addrEpoch(0, key, marker), addrEpoch(1, types.GenSecretKey(rng)))
		const flood = 2 * validatorAddrBurst
		sink := addrService(t, anchor)
		err := scope.Run(ctx, func(ctx context.Context, s scope.Scope) error {
			_, client := recordingPeer(ctx, s, func(index types.EpochIndex) []*pb.ValidatorAddrMsg {
				if index != 0 {
					return nil
				}
				var msgs []*pb.ValidatorAddrMsg
				for i := range flood {
					msgs = append(msgs, annMsg(0, signedAddr(key, uint64(i+1))))
				}
				return append(msgs, annMsg(0, signedAddr(marker, 1)))
			})
			s.SpawnBg(func() error {
				return utils.IgnoreAfterCancel(ctx, sink.clientStreamValidatorAddrs(ctx, client))
			})
			_, err := sink.validatorAddrs.Subscribe().Wait(ctx, func(testSnapshot) bool { return hasAddr(sink.validatorAddrs, marker.Public()) })
			return err
		})
		require.NoError(t, err)
		require.Equal(t, uint64(flood), versionOf(sink.validatorAddrs, key.Public()))
	})
}
