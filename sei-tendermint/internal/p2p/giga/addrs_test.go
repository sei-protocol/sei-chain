package giga

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"
	"testing/synctest"

	abevm "github.com/sei-protocol/sei-chain/sei-tendermint/autobahn/evm"

	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/encoding/protowire"

	"github.com/sei-protocol/sei-chain/sei-tendermint/autobahn/blockstore"
	"github.com/sei-protocol/sei-chain/sei-tendermint/autobahn/types"
	"github.com/sei-protocol/sei-chain/sei-tendermint/internal/autobahn/data"
	"github.com/sei-protocol/sei-chain/sei-tendermint/internal/autobahn/epoch"
	apb "github.com/sei-protocol/sei-chain/sei-tendermint/internal/autobahn/pb"
	"github.com/sei-protocol/sei-chain/sei-tendermint/internal/p2p/conn"
	pb "github.com/sei-protocol/sei-chain/sei-tendermint/internal/p2p/giga/pb"
	"github.com/sei-protocol/sei-chain/sei-tendermint/internal/p2p/mux"
	"github.com/sei-protocol/sei-chain/sei-tendermint/internal/p2p/rpc"
	"github.com/sei-protocol/sei-chain/sei-tendermint/libs/utils"
	"github.com/sei-protocol/sei-chain/sei-tendermint/libs/utils/scope"
)

// acceptAll is a verify function that accepts every announcement.
func acceptAll(*types.SignedValidatorAddrAnnouncement) bool { return true }

// receiveOK stores ann in a and returns an error if a refuses it.
func receiveOK(a *testAddrs, ann *types.SignedValidatorAddrAnnouncement) error {
	if !a.Receive(ann) {
		return fmt.Errorf("refused announcement of %v", ann.Key())
	}
	return nil
}

// testAddrs is a ValidatorAddrs.
type testAddrs = ValidatorAddrs

// testSnapshot is a snapshot of a testAddrs.
type testSnapshot = ValidatorAddrSnapshot

// newAddrs returns a ValidatorAddrs that accepts every announcement, already holding anns.
func newAddrs(anns ...*types.SignedValidatorAddrAnnouncement) *testAddrs {
	a := newValidatorAddrs(acceptAll)
	for _, ann := range anns {
		_ = a.Receive(ann)
	}
	return a
}

// hasAddr reports whether a holds an announcement of validator.
func hasAddr(a *testAddrs, validator types.PublicKey) bool {
	_, ok := a.Watch().Load()[validator]
	return ok
}

// waitAddrs waits until a holds at least n announcements.
func waitAddrs(ctx context.Context, a *testAddrs, n int) error {
	_, err := a.Watch().Wait(ctx, func(s testSnapshot) bool { return len(s) >= n })
	return err
}

func signedAddr(key types.SecretKey, version uint64) *types.SignedValidatorAddrAnnouncement {
	return key.Sign(types.ValidatorAddrAnnouncement{
		Version:  version,
		NodeKey:  "node:ed25519:public:unused",
		HostPort: "validator.example:26656",
	})
}

// addrEpoch returns the epoch with index whose committee is keys.
func addrEpoch(index types.EpochIndex, keys ...types.SecretKey) *types.Epoch {
	weights := map[types.PublicKey]uint64{}
	for _, key := range keys {
		weights[key.Public()] = 1
	}
	roads := types.RoadRange{First: types.RoadHeight(index), Next: types.RoadHeight(index) + 1}
	return types.NewEpoch(index, roads, utils.OrPanic1(types.NewCommittee(weights)))
}

// addrAnchor returns the Anchor of the epochs cur and next.
func addrAnchor(cur, next *types.Epoch) data.Anchor {
	return data.Anchor{Epochs: [2]*types.Epoch{cur, next}}
}

// addrService returns a Service whose Anchor is anchor and whose table accepts every announcement,
// holding anns. Call it inside synctest.Test for a test that runs in one.
func addrService(t *testing.T, anchor data.Anchor, anns ...*types.SignedValidatorAddrAnnouncement) *Service {
	t.Helper()
	registry, err := epoch.TestGenesisRegistry(anchor.Epochs[0].Committee(), 1, epoch.DefaultEpochLength)
	require.NoError(t, err)
	state, err := data.NewState(&data.Config{App: abevm.TestEpochApp(registry)}, blockstore.NewTestStore(t))
	require.NoError(t, err)
	data.TestSetAnchor(state, anchor)
	return &Service{data: state, validatorAddrs: newAddrs(anns...)}
}

// helloMsg is the message that opens the stream of epoch index.
func helloMsg(index types.EpochIndex) *pb.ValidatorAddrMsg {
	return ValidatorAddrMsgConv.Encode(ValidatorAddrMsg{Epoch: index})
}

// annMsg is the message that carries ann on the stream of epoch index.
func annMsg(index types.EpochIndex, ann *types.SignedValidatorAddrAnnouncement) *pb.ValidatorAddrMsg {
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
	var anns []*types.SignedValidatorAddrAnnouncement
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
		rejections := utils.NewAtomicSend(0)
		sink := addrService(t, anchor)
		sink.validatorAddrs = newValidatorAddrs(func(ann *types.SignedValidatorAddrAnnouncement) bool {
			if ann.Key() != bad.Public() {
				return true
			}
			rejections.Store(rejections.Load() + 1)
			return false
		})
		err := scope.Run(ctx, func(ctx context.Context, s scope.Scope) error {
			startStream(ctx, s, source, sink)
			if err := waitAddrs(ctx, sink.validatorAddrs, 1); err != nil {
				return err
			}
			if err := receiveOK(source.validatorAddrs, signedAddr(bad, 1)); err != nil {
				return err
			}
			if _, err := rejections.Subscribe().Wait(ctx, func(n int) bool { return n > 0 }); err != nil {
				return err
			}
			if err := receiveOK(source.validatorAddrs, signedAddr(last, 1)); err != nil {
				return err
			}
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
	var anns []*types.SignedValidatorAddrAnnouncement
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
		_, err := sink.validatorAddrs.Watch().Wait(ctx, func(testSnapshot) bool {
			return versionOf(sink.validatorAddrs, known.Public()) == 2 && hasAddr(sink.validatorAddrs, joiner.Public())
		})
		return err
	})
	require.NoError(t, err)
	require.Equal(t, uint64(2), versionOf(sink.validatorAddrs, known.Public()))
}

// versionOf returns the held announcement version of validator in a, or 0 if a holds none.
func versionOf(a *testAddrs, validator types.PublicKey) uint64 {
	if ann, ok := a.Watch().Load()[validator]; ok {
		return ann.Msg().Version
	}
	return 0
}

// A stale announcement leaves the held snapshot unchanged.
func TestValidatorAddrsKeepNewestVersion(t *testing.T) {
	rng := utils.TestRng()
	key := types.GenSecretKey(rng)
	addrs := newAddrs()
	require.NoError(t, receiveOK(addrs, signedAddr(key, 2)))
	before := addrs.Watch().Load()
	require.NoError(t, receiveOK(addrs, signedAddr(key, 1)))
	require.True(t, before.Same(addrs.Watch().Load()))
	require.Equal(t, uint64(2), versionOf(addrs, key.Public()))
}

// Retain drops the announcements of the validators in neither epoch of the Anchor, and publishes a new
// snapshot only then.
func TestValidatorAddrsRetain(t *testing.T) {
	rng := utils.TestRng()
	stay, leave, other := types.GenSecretKey(rng), types.GenSecretKey(rng), types.GenSecretKey(rng)
	addrs := newAddrs(signedAddr(stay, 1), signedAddr(leave, 1))
	before := addrs.Watch().Load()
	anchors := utils.NewAtomicSend(addrAnchor(addrEpoch(0, stay, leave), addrEpoch(1, other)))
	addrs.Retain(anchors.Subscribe())
	require.True(t, before.Same(addrs.Watch().Load()))
	anchors.Store(addrAnchor(addrEpoch(0, stay), addrEpoch(1, other)))
	addrs.Retain(anchors.Subscribe())
	require.False(t, before.Same(addrs.Watch().Load()))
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
	validatorAddrs1 := newAddrs(signedAddr(keys[0], 1))
	validatorAddrs2 := newAddrs(signedAddr(keys[1], 1))
	v1.service = NewService(v1.consensus, validatorAddrs1)
	v2.service = NewService(v2.consensus, validatorAddrs2)
	newFullNode := func() (*data.State, *testAddrs, *Service) {
		dataState, err := data.NewState(&data.Config{App: abevm.TestEpochApp(registry)}, blockstore.NewTestStore(t))
		require.NoError(t, err)
		addrs := newAddrs()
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
			if _, err := addrs.Watch().Wait(ctx, holdsAll); err != nil {
				return err
			}
		}
		return nil
	})
	require.NoError(t, err)
}

// verify runs under the table lock, so Retain cannot run between an announcement's verification and its
// store. A Retain started during verification finishes only after the announcement is stored, and drops it.
func TestValidatorAddrsVerifiesUnderWriteLock(t *testing.T) {
	rng := utils.TestRng()
	key, other := types.GenSecretKey(rng), types.GenSecretKey(rng)
	// The Anchor admits neither key, so Retain drops whatever it finds in the table.
	anchors := utils.NewAtomicSend(addrAnchor(addrEpoch(0, other), addrEpoch(1, other)))
	retained := make(chan struct{})
	var addrs *ValidatorAddrs
	addrs = newValidatorAddrs(func(*types.SignedValidatorAddrAnnouncement) bool {
		// Retain waits for the lock held by this verification. Without the lock it reads the table
		// concurrently with the store below, which -race reports.
		go func() {
			addrs.Retain(anchors.Subscribe())
			close(retained)
		}()
		return true
	})
	require.NoError(t, receiveOK(addrs, signedAddr(key, 1)))
	<-retained
	require.False(t, hasAddr(addrs, key.Public()), "Retain ran before the store")
}

// A version already held is not verified again.
func TestValidatorAddrsSkipVerifyForHeldVersion(t *testing.T) {
	key := types.GenSecretKey(utils.TestRng())
	verified := 0
	addrs := newValidatorAddrs(func(*types.SignedValidatorAddrAnnouncement) bool {
		verified++
		return true
	})
	require.NoError(t, receiveOK(addrs, signedAddr(key, 1)))
	require.NoError(t, receiveOK(addrs, signedAddr(key, 1)))
	require.NoError(t, receiveOK(addrs, signedAddr(key, 1)))
	require.Equal(t, 1, verified)
	require.NoError(t, receiveOK(addrs, signedAddr(key, 2)))
	require.Equal(t, 2, verified)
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
		var absentAfterMarker bool
		err := scope.Run(ctx, func(ctx context.Context, s scope.Scope) error {
			startStream(ctx, s, source, sink)
			if err := waitAddrs(ctx, sink.validatorAddrs, 1); err != nil {
				return err
			}
			// The sink's table drops dropped, which the Anchor below no longer admits. The stream's own Anchor is
			// unchanged, so the stream keeps running.
			withoutDropped := utils.NewAtomicSend(addrAnchor(addrEpoch(0, marker), addrEpoch(1, types.GenSecretKey(rng))))
			sink.validatorAddrs.Retain(withoutDropped.Subscribe())
			// The stream delivers in order, so once the marker has arrived anything the source would
			// have resent before it has been received.
			if err := receiveOK(source.validatorAddrs, signedAddr(marker, 1)); err != nil {
				return err
			}
			if _, err := sink.validatorAddrs.Watch().Wait(ctx, func(testSnapshot) bool { return hasAddr(sink.validatorAddrs, marker.Public()) }); err != nil {
				return err
			}
			synctest.Wait()
			absentAfterMarker = !hasAddr(sink.validatorAddrs, dropped.Public())
			return nil
		})
		require.NoError(t, err)
		require.True(t, absentAfterMarker)

		err = scope.Run(ctx, func(ctx context.Context, s scope.Scope) error {
			startStream(ctx, s, source, sink)
			_, err := sink.validatorAddrs.Watch().Wait(ctx, func(testSnapshot) bool { return versionOf(sink.validatorAddrs, dropped.Public()) == 1 })
			return err
		})
		require.NoError(t, err)
	})
}

// A message the protocol does not allow is a violation: the server side returns it, which closes the
// connection.
func TestValidatorAddrViolationEndsServerStream(t *testing.T) {
	rng := utils.TestRng()
	member, outsider := types.GenSecretKey(rng), types.GenSecretKey(rng)
	anchor := addrAnchor(addrEpoch(0, member), addrEpoch(1, types.GenSecretKey(rng)))
	badSig := types.SignedValidatorAddrAnnouncementConv.Encode(signedAddr(member, 1))
	badSig.Msg.GetValidatorAddrAnnouncement().Version = new(uint64(2))
	tooLong := types.SignedValidatorAddrAnnouncementConv.Encode(signedAddr(member, 1))
	tooLong.Msg.GetValidatorAddrAnnouncement().HostPort = new(strings.Repeat("h", 261))
	// A Msg variant that a newer version defines: this version cannot read it.
	unknownVariant := types.SignedValidatorAddrAnnouncementConv.Encode(signedAddr(member, 1))
	unknownVariant.Msg = &apb.Msg{}
	unknownVariant.Msg.ProtoReflect().SetUnknown(protowire.AppendVarint(protowire.AppendTag(nil, 99, protowire.VarintType), 7))
	for _, tc := range []struct {
		name string
		msgs []*pb.ValidatorAddrMsg
	}{
		{name: "missing epoch", msgs: []*pb.ValidatorAddrMsg{{}}},
		{name: "first message carries an announcement", msgs: []*pb.ValidatorAddrMsg{annMsg(0, signedAddr(member, 1))}},
		{name: "announcement missing", msgs: []*pb.ValidatorAddrMsg{helloMsg(0), helloMsg(0)}},
		{name: "wrong epoch", msgs: []*pb.ValidatorAddrMsg{helloMsg(0), annMsg(1, signedAddr(member, 1))}},
		{name: "signer not in the epoch", msgs: []*pb.ValidatorAddrMsg{helloMsg(0), annMsg(0, signedAddr(outsider, 1))}},
		{name: "bad signature", msgs: []*pb.ValidatorAddrMsg{helloMsg(0), {Epoch: new(uint64(0)), Announcement: badSig}}},
		{name: "unmarshal failure", msgs: []*pb.ValidatorAddrMsg{helloMsg(0), {Epoch: new(uint64(0)), Announcement: tooLong}}},
		{name: "unknown message variant", msgs: []*pb.ValidatorAddrMsg{helloMsg(0), {Epoch: new(uint64(0)), Announcement: unknownVariant}}},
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
					require.ErrorIs(t, serverErr.Load(), errValidatorAddrViolation)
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
			require.False(t, hasAddr(server.validatorAddrs, future.Public()))
			require.NoError(t, serverErr.Load())

			data.TestSetAnchor(server.data, addrAnchor(ep1, ep2))
			synctest.Wait()
			require.True(t, hasAddr(server.validatorAddrs, future.Public()))
			require.NoError(t, serverErr.Load())
			return nil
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
			require.ErrorIs(t, err, mux.ErrRemoteClosed)
			synctest.Wait()
			require.NoError(t, serverErr.Load())
			return nil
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
		source := addrService(t, addrAnchor(ep0, ep1), signedAddr(a, 1), signedAddr(d, 1))
		sink := addrService(t, addrAnchor(ep0, ep1))
		err := scope.Run(ctx, func(ctx context.Context, s scope.Scope) error {
			startStream(ctx, s, source, sink)
			if err := waitAddrs(ctx, sink.validatorAddrs, 1); err != nil {
				return err
			}
			synctest.Wait()
			require.False(t, hasAddr(sink.validatorAddrs, d.Public()))

			data.TestSetAnchor(source.data, addrAnchor(ep1, ep2))
			data.TestSetAnchor(sink.data, addrAnchor(ep1, ep2))
			if _, err := sink.validatorAddrs.Watch().Wait(ctx, func(testSnapshot) bool { return hasAddr(sink.validatorAddrs, d.Public()) }); err != nil {
				return err
			}

			if err := receiveOK(source.validatorAddrs, signedAddr(a, 2)); err != nil {
				return err
			}
			synctest.Wait()
			require.Equal(t, uint64(1), versionOf(sink.validatorAddrs, a.Public()))
			return nil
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
			require.False(t, dialerReturned.Load(), "the dialer ended its streams when the listener closed one")

			if err := receiveOK(source.validatorAddrs, signedAddr(b, 2)); err != nil {
				return err
			}
			_, err := sink.validatorAddrs.Watch().Wait(ctx, func(testSnapshot) bool { return versionOf(sink.validatorAddrs, b.Public()) == 2 })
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
	var mu sync.Mutex
	received := utils.NewAtomicSend([]peerMsg{})
	record := func(msg peerMsg) {
		mu.Lock()
		defer mu.Unlock()
		received.Store(append(received.Load(), msg))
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
			require.ElementsMatch(t, []types.EpochIndex{0, 1}, helloEpochs(received.Load()))

			data.TestSetAnchor(dialer.data, addrAnchor(ep1, ep2))
			if _, err := received.Subscribe().Wait(ctx, func(msgs []peerMsg) bool { return len(helloEpochs(msgs)) >= 3 }); err != nil {
				return err
			}
			synctest.Wait()
			require.ElementsMatch(t, []types.EpochIndex{0, 1, 2}, helloEpochs(received.Load()))
			return nil
		})
		require.NoError(t, err)
	})
}

// An announcement the peer sent us is not sent back to it, but a newer version of it is, and each version
// is sent once.
func TestValidatorAddrIsNotSentBackToPeer(t *testing.T) {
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
			synctest.Wait()
			require.Empty(t, announcedVersions(received.Load(), key.Public()))

			if err := receiveOK(sink.validatorAddrs, signedAddr(key, 2)); err != nil {
				return err
			}
			if err := receiveOK(sink.validatorAddrs, signedAddr(key, 3)); err != nil {
				return err
			}
			_, err := received.Subscribe().Wait(ctx, func(msgs []peerMsg) bool { return len(announcedVersions(msgs, key.Public())) > 0 })
			if err != nil {
				return err
			}
			synctest.Wait()
			require.Equal(t, []uint64{3}, announcedVersions(received.Load(), key.Public()))
			return nil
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
			require.Equal(t, []types.EpochIndex{0}, epochsOfA)
			require.ElementsMatch(t, []types.EpochIndex{0, 1}, epochsOfB)
			require.Equal(t, []types.EpochIndex{1}, epochsOfC)
			return nil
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
			require.Equal(t, []uint64{1}, announcedVersions(received.Load(), key.Public()))
			return nil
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
			_, err := sink.validatorAddrs.Watch().Wait(ctx, func(testSnapshot) bool { return hasAddr(sink.validatorAddrs, marker.Public()) })
			return err
		})
		require.NoError(t, err)
		require.Equal(t, uint64(flood), versionOf(sink.validatorAddrs, key.Public()))
	})
}
