package giga

import (
	"context"
	"fmt"
	"testing"
	"testing/synctest"
	"time"

	abevm "github.com/sei-protocol/sei-chain/sei-tendermint/autobahn/evm"

	"github.com/sei-protocol/sei-chain/sei-tendermint/autobahn/blockstore"

	dto "github.com/prometheus/client_model/go"
	"github.com/sei-protocol/sei-chain/sei-tendermint/autobahn/types"
	"github.com/sei-protocol/sei-chain/sei-tendermint/internal/autobahn/consensus"
	"github.com/sei-protocol/sei-chain/sei-tendermint/internal/autobahn/data"
	"github.com/sei-protocol/sei-chain/sei-tendermint/internal/autobahn/epoch"
	apb "github.com/sei-protocol/sei-chain/sei-tendermint/internal/autobahn/pb"
	"github.com/sei-protocol/sei-chain/sei-tendermint/internal/p2p/conn"
	"github.com/sei-protocol/sei-chain/sei-tendermint/internal/p2p/giga/pb"
	"github.com/sei-protocol/sei-chain/sei-tendermint/internal/p2p/mux"
	"github.com/sei-protocol/sei-chain/sei-tendermint/internal/p2p/rpc"
	"github.com/sei-protocol/sei-chain/sei-tendermint/internal/protoutils"
	"github.com/sei-protocol/sei-chain/sei-tendermint/libs/utils"
	tmprometheus "github.com/sei-protocol/sei-chain/sei-tendermint/libs/utils/prometheus"
	"github.com/sei-protocol/sei-chain/sei-tendermint/libs/utils/require"
	"github.com/sei-protocol/sei-chain/sei-tendermint/libs/utils/scope"
)

type testNode struct {
	data      *data.State
	consensus *consensus.State
	service   *Service
}

func newTestNode(t testing.TB, registry *epoch.TestRegistry, cfg *consensus.Config) *testNode {
	cfg.PersistentStateDir = utils.None[string]()
	cfg.Signer = abevm.NewChainSigner(uint64(types.TestChainID), 1024, 1)
	store := blockstore.NewTestStore(t)
	dataState, err := data.NewState(&data.Config{App: abevm.TestEpochApp(registry)}, store)
	if err != nil {
		panic(fmt.Sprintf("data.NewState: %v", err))
	}
	consensusState, err := consensus.NewState(cfg, dataState)
	if err != nil {
		panic(fmt.Sprintf("consensus.NewState(): %v", err))
	}
	return &testNode{
		data:      dataState,
		consensus: consensusState,
		service:   NewService(consensusState, newValidatorAddrs(dataState.Anchor(), true)),
	}
}

func (n *testNode) Run(ctx context.Context) error {
	return scope.Run(ctx, func(ctx context.Context, s scope.Scope) error {
		s.Spawn(func() error { return n.data.Run(ctx) })
		s.Spawn(func() error { return n.consensus.Run(ctx) })
		s.Spawn(func() error { return n.service.Run(ctx) })
		return nil
	})
}

type testEnv struct {
	registry *epoch.TestRegistry
	nodes    map[types.PublicKey]*testNode
}

func newTestEnv(registry *epoch.TestRegistry) *testEnv {
	return &testEnv{registry, map[types.PublicKey]*testNode{}}
}

// Call AddNode BEFORE Run.
func (e *testEnv) AddNode(t testing.TB, key types.SecretKey) *testNode {
	var n *testNode
	n = newTestNode(t, e.registry, &consensus.Config{
		SpecLimiter: func(ctx context.Context, spec types.ConsensusSpec) error {
			return n.consensus.Avail().TestWaitForLaneQCs(ctx, spec)
		},
		Key: key,
		ViewTimeout: func(ctx context.Context, spec types.ViewSpec) error {
			if _, ok := e.nodes[spec.Epoch.Committee().Leader(spec.View())]; ok {
				return consensus.TestViewTimeout(ctx, spec)
			}
			return nil
		},
	})
	e.nodes[key.Public()] = n
	return n
}

func (e *testEnv) Run(ctx context.Context) error {
	return utils.IgnoreAfterCancel(ctx, scope.Run(ctx, func(ctx context.Context, s scope.Scope) error {
		for xKey, x := range e.nodes {
			s.SpawnNamed("node", func() error { return x.Run(ctx) })
			for _, y := range e.nodes {
				xConn, yConn := conn.NewTestConn()
				server := rpc.NewServer[API]()
				client := rpc.NewClient[API]()
				s.SpawnNamed("mux server", func() error { return server.Run(ctx, xConn) })
				s.SpawnNamed("mux client", func() error { return client.Run(ctx, yConn) })
				s.SpawnNamed("RunServer", func() error { return x.service.RunServer(ctx, server, true) })
				s.SpawnNamed("RunClient", func() error { return y.service.RunClient(ctx, client, xKey, true) })
			}
		}
		return nil
	}))
}

func TestDataClientServer(t *testing.T) {
	ctx := t.Context()
	rng := utils.TestRng()
	registry, keys := epoch.GenRegistry(rng, 2)
	env := newTestEnv(registry)
	server := env.AddNode(t, keys[0])
	client := env.AddNode(t, keys[1])
	ep0 := registry.MustEpoch(0)
	firstBlock := ep0.RoadRange().First
	blockOK := fetchCount(resBlock, "ok")
	qcOK := fetchCount(resFullCommitQC, "ok")
	notFound := serveCount(resBlock, "not_found")
	unavailable := fetchCount(resBlock, "unavailable")
	if err := scope.Run(ctx, func(ctx context.Context, s scope.Scope) error {
		s.SpawnBg(func() error { return env.Run(ctx) })

		t.Logf("push data")
		prev := utils.None[*types.CommitQC]()
		for i := range 3 {
			t.Logf("iteration %v", i)
			qc, blocks := data.TestCommitQC(rng, ep0, keys, prev)
			if err := server.data.PushPartialBlock(ctx, qc, data.TestBlockMap(blocks)); err != nil {
				return fmt.Errorf("serverState.PushPartialBlock(): %w", err)
			}
			prev = utils.Some(qc.QC())
		}
		t.Logf("wait for replication")
		for n := firstBlock; n < server.data.NextQC(); n++ {
			want, err := server.data.RoadBlock(ctx, n)
			if err != nil {
				return fmt.Errorf("serverState.FinalBlock(): %w", err)
			}
			got, err := client.data.RoadBlock(ctx, n)
			if err != nil {
				return fmt.Errorf("clientState.FinalBlock(): %w", err)
			}
			if err := roadBlockDiff(want, got); err != nil {
				return err
			}

			wantQC, err := server.data.QC(ctx, n)
			if err != nil {
				return fmt.Errorf("serverState.CommitQC(): %w", err)
			}
			gotQC, err := client.data.QC(ctx, n)
			if err != nil {
				return fmt.Errorf("clientState.CommitQC(): %w", err)
			}
			if err := utils.TestDiff(wantQC, gotQC); err != nil {
				return fmt.Errorf("QC mismatch at block %d: %w", n, err)
			}
		}
		if fetchCount(resBlock, "ok") <= blockOK {
			return fmt.Errorf("fetch{block,ok} did not increase")
		}
		if fetchCount(resFullCommitQC, "ok") <= qcOK {
			return fmt.Errorf("fetch{full_commit_qc,ok} did not increase")
		}
		if fetchCount(resBlock, "unavailable") <= unavailable {
			return fmt.Errorf("fetch{block,unavailable} did not increase")
		}
		if serveCount(resBlock, "not_found") <= notFound {
			return fmt.Errorf("serve{block,not_found} did not increase")
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}

// serveFullCommitQCs serves one FullCommitQC stream on server. It reads the request, sends qcs exactly as given,
// and closes the stream. Unlike a real server, it ignores the requested index and may send QCs out of order.
func serveFullCommitQCs(ctx context.Context, server rpc.Server[API], qcs []*types.FullCommitQC) error {
	msgs := make([]*apb.FullCommitQC, 0, len(qcs))
	for _, qc := range qcs {
		msgs = append(msgs, types.FullCommitQCConv.Encode(qc))
	}
	return serveStream(ctx, server, StreamFullCommitQCs, msgs)
}

// serveAppQCs serves one AppQC stream on server. It reads the request, sends appQCs exactly as given,
// and closes the stream. Unlike a real server, it ignores the requested height and may send AppQCs out of order.
func serveAppQCs(ctx context.Context, server rpc.Server[API], appQCs []*types.AppQC) error {
	msgs := make([]*apb.AppQC, 0, len(appQCs))
	for _, appQC := range appQCs {
		msgs = append(msgs, types.AppQCConv.Encode(appQC))
	}
	return serveStream(ctx, server, StreamAppQCs, msgs)
}

// serveStream serves one stream of method on server. It reads the request, sends msgs in order, and closes the stream.
func serveStream[Req, Resp protoutils.Sized](ctx context.Context, server rpc.Server[API], method *rpc.RPC[API, Req, Resp], msgs []Resp) error {
	return utils.IgnoreAfterCancel(ctx, method.Serve(ctx, server, func(ctx context.Context, stream rpc.Stream[Resp, Req]) error {
		if _, err := stream.Recv(ctx); err != nil {
			return fmt.Errorf("stream.Recv(): %w", err)
		}
		for _, msg := range msgs {
			if err := stream.Send(ctx, msg); err != nil {
				return fmt.Errorf("stream.Send(): %w", err)
			}
		}
		// Returning closes the stream, so the client ends with ErrRemoteClosed instead of waiting for more messages.
		return nil
	}))
}

// testQCChain returns n consecutive FullCommitQCs of ep, starting at its first road index,
// and the lane blocks that each QC finalizes.
func testQCChain(rng utils.Rng, ep *types.Epoch, keys []types.SecretKey, n int) ([]*types.FullCommitQC, [][]*types.LaneBlock) {
	qcs := make([]*types.FullCommitQC, 0, n)
	blocks := make([][]*types.LaneBlock, 0, n)
	prev := utils.None[*types.CommitQC]()
	for range n {
		qc, bs := data.TestCommitQC(rng, ep, keys, prev)
		qcs = append(qcs, qc)
		blocks = append(blocks, bs)
		prev = utils.Some(qc.QC())
	}
	return qcs, blocks
}

func TestFullCommitQCStreamAcceptsSkippedIndexes(t *testing.T) {
	ctx := t.Context()
	rng := utils.TestRng()
	registry, keys := epoch.GenRegistry(rng, 1)
	// One real node. The test uses only its data state and its QC stream client.
	node := newTestEnv(registry).AddNode(t, keys[0])
	// qcs[0] to qcs[4] are consecutive, validly signed QCs.
	qcs, _ := testQCChain(rng, registry.MustEpoch(0), keys, 5)
	// The node holds qcs[0], so the client requests qcs[1].
	require.NoError(t, node.data.PushPartialBlock(ctx, qcs[0], nil))
	err := scope.Run(ctx, func(ctx context.Context, s scope.Scope) error {
		serverConn, clientConn := conn.NewTestConn()
		server := rpc.NewServer[API]()
		client := rpc.NewClient[API]()
		s.SpawnBg(func() error { return utils.IgnoreAfterCancel(ctx, server.Run(ctx, serverConn)) })
		s.SpawnBg(func() error { return utils.IgnoreAfterCancel(ctx, client.Run(ctx, clientConn)) })
		// The server sends qcs[1], the requested index, then qcs[2], the next index,
		// then qcs[4], which skips qcs[3].
		s.SpawnBg(func() error { return serveFullCommitQCs(ctx, server, []*types.FullCommitQC{qcs[1], qcs[2], qcs[4]}) })
		// Another peer fills the index that the stream skips. The push waits until qcs[2] is stored.
		s.Spawn(func() error { return node.data.PushPartialBlock(ctx, qcs[3], nil) })
		// The client under test.
		return node.service.clientStreamFullCommitQCs(ctx, client, keys[0].Public())
	})
	// The stream ended because the server closed it, not because the client rejected a QC.
	require.ErrorIs(t, err, mux.ErrRemoteClosed)
	// The node holds qcs[0] to qcs[4]. NextQC does not block, so a missing QC fails here instead of hanging below.
	require.Equal(t, qcs[4].Height()+1, node.data.NextQC())
	// Each stored QC is the one that was sent or pushed.
	for _, want := range qcs {
		got, err := node.data.QC(ctx, want.Height())
		require.NoError(t, err)
		require.NoError(t, utils.TestDiff(want, got))
	}
}

func TestFullCommitQCStreamReportsSkippedFullCommitQCsThatTheNodeNeeds(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx := t.Context()
		rng := utils.TestRng()
		registry, keys := epoch.GenRegistry(rng, 1)
		node := newTestEnv(registry).AddNode(t, keys[0])
		qcs, _ := testQCChain(rng, registry.MustEpoch(0), keys, 3)
		// The node holds qcs[0], so the client requests qcs[1].
		require.NoError(t, node.data.PushPartialBlock(ctx, qcs[0], nil))
		skipped := fetchCount(resFullCommitQC, "skipped")
		require.NoError(t, scope.Run(ctx, func(ctx context.Context, s scope.Scope) error {
			serverConn, clientConn := conn.NewTestConn()
			server := rpc.NewServer[API]()
			client := rpc.NewClient[API]()
			s.SpawnBg(func() error { return utils.IgnoreAfterCancel(ctx, server.Run(ctx, serverConn)) })
			s.SpawnBg(func() error { return utils.IgnoreAfterCancel(ctx, client.Run(ctx, clientConn)) })
			// The server sends qcs[2], as a peer that pruned qcs[1] does. No other peer sends qcs[1].
			s.SpawnBg(func() error { return serveFullCommitQCs(ctx, server, []*types.FullCommitQC{qcs[2]}) })
			// The client under test.
			s.SpawnBg(func() error {
				return utils.IgnoreAfterCancel(ctx, node.service.clientStreamFullCommitQCs(ctx, client, keys[0].Public()))
			})
			// Every task is blocked now, and the client is blocked on qcs[1].
			synctest.Wait()
			if got, want := fetchCount(resFullCommitQC, "skipped"), skipped+1; got != want {
				return fmt.Errorf("fetch{full_commit_qc,skipped} = %d, want %d", got, want)
			}
			// The node did not store qcs[2], because it still needs qcs[1].
			if got, want := node.data.NextQC(), qcs[1].Height(); got != want {
				return fmt.Errorf("NextQC() = %d, want %d", got, want)
			}
			return nil
		}))
	})
}

func TestFullCommitQCStreamDoesNotReportSkippedFullCommitQCsThatTheNodeHolds(t *testing.T) {
	ctx := t.Context()
	rng := utils.TestRng()
	registry, keys := epoch.GenRegistry(rng, 1)
	node := newTestEnv(registry).AddNode(t, keys[0])
	qcs, _ := testQCChain(rng, registry.MustEpoch(0), keys, 3)
	// The node holds qcs[0], so the client requests qcs[1].
	require.NoError(t, node.data.PushPartialBlock(ctx, qcs[0], nil))
	skipped := fetchCount(resFullCommitQC, "skipped")
	err := scope.Run(ctx, func(ctx context.Context, s scope.Scope) error {
		serverConn, clientConn := conn.NewTestConn()
		server := rpc.NewServer[API]()
		client := rpc.NewClient[API]()
		s.SpawnBg(func() error { return utils.IgnoreAfterCancel(ctx, server.Run(ctx, serverConn)) })
		s.SpawnBg(func() error { return utils.IgnoreAfterCancel(ctx, client.Run(ctx, clientConn)) })
		s.SpawnBg(func() error {
			return utils.IgnoreAfterCancel(ctx, StreamFullCommitQCs.Serve(ctx, server, func(ctx context.Context, stream rpc.Stream[*apb.FullCommitQC, *pb.StreamFullCommitQCsReq]) error {
				// The request shows that the client fixed qcs[1] as the next QC of this stream.
				if _, err := stream.Recv(ctx); err != nil {
					return fmt.Errorf("stream.Recv(): %w", err)
				}
				// Another peer sends qcs[1] before this stream sends a QC.
				if err := node.data.PushPartialBlock(ctx, qcs[1], nil); err != nil {
					return fmt.Errorf("PushPartialBlock(): %w", err)
				}
				// The stream skips qcs[1], which the node now holds. Returning closes the stream.
				return stream.Send(ctx, types.FullCommitQCConv.Encode(qcs[2]))
			}))
		})
		// The client under test.
		return node.service.clientStreamFullCommitQCs(ctx, client, keys[0].Public())
	})
	require.ErrorIs(t, err, mux.ErrRemoteClosed)
	require.Equal(t, qcs[2].Height()+1, node.data.NextQC())
	require.Equal(t, skipped, fetchCount(resFullCommitQC, "skipped"))
}

func TestFullCommitQCStreamRejectsOutOfOrderIndexes(t *testing.T) {
	for _, tc := range []struct {
		name string
		// pushed are the chain positions the client holds before it opens the stream.
		pushed []int
		// sent are the chain positions the server sends, in order.
		sent []int
		// wantStored is the number of chain positions, counted from qcs[0], that the node holds at the end.
		wantStored int
	}{
		// The client holds qcs[0] and qcs[1], so it asks for qcs[2]. qcs[1] is below that.
		{name: "first below requested", pushed: []int{0, 1}, sent: []int{1}, wantStored: 2},
		// qcs[0] is accepted. The second qcs[0] is not above it.
		{name: "repeated", sent: []int{0, 0}, wantStored: 1},
		// qcs[0] and qcs[1] are accepted. Then qcs[0] is below qcs[1].
		{name: "decreasing", sent: []int{0, 1, 0}, wantStored: 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			rng := utils.TestRng()
			registry, keys := epoch.GenRegistry(rng, 1)
			node := newTestEnv(registry).AddNode(t, keys[0])
			qcs, _ := testQCChain(rng, registry.MustEpoch(0), keys, 3)
			// These QCs move the node's NextQC(), so they set the index that the client requests.
			for _, i := range tc.pushed {
				require.NoError(t, node.data.PushPartialBlock(ctx, qcs[i], nil))
			}
			var sent []*types.FullCommitQC
			for _, i := range tc.sent {
				sent = append(sent, qcs[i])
			}
			err := scope.Run(ctx, func(ctx context.Context, s scope.Scope) error {
				serverConn, clientConn := conn.NewTestConn()
				server := rpc.NewServer[API]()
				client := rpc.NewClient[API]()
				s.SpawnBg(func() error { return utils.IgnoreAfterCancel(ctx, server.Run(ctx, serverConn)) })
				s.SpawnBg(func() error { return utils.IgnoreAfterCancel(ctx, client.Run(ctx, clientConn)) })
				s.SpawnBg(func() error { return serveFullCommitQCs(ctx, server, sent) })
				// The client under test.
				return node.service.clientStreamFullCommitQCs(ctx, client, keys[0].Public())
			})
			// The client rejects one QC and ends the stream.
			require.ErrorIs(t, err, types.ErrUnexpectedHeight)
			// The node stored the pushed QCs and the QCs accepted before the reject, and nothing after them.
			require.Equal(t, qcs[0].Height()+types.RoadHeight(tc.wantStored), node.data.NextQC())
		})
	}
}

// pushBlocksAndAppHashes makes node hold the blocks of qcs and an AppProposal for each of them,
// and returns the AppQC of each AppProposal. The node does not hold the returned AppQCs.
func pushBlocksAndAppHashes(t *testing.T, rng utils.Rng, node *testNode, keys []types.SecretKey, qcs []*types.FullCommitQC, blocks [][]*types.LaneBlock) []*types.AppQC {
	t.Helper()
	appQCs := make([]*types.AppQC, 0, len(qcs))
	require.NoError(t, scope.Run(t.Context(), func(ctx context.Context, s scope.Scope) error {
		// PushAppHash returns only after the persist loop of the data state wrote the AppProposal.
		s.SpawnBg(func() error { return utils.IgnoreCancel(node.data.Run(ctx)) })
		for i, qc := range qcs {
			if err := node.data.PushPartialBlock(ctx, qc, data.TestBlockMap(blocks[i])); err != nil {
				return fmt.Errorf("PushPartialBlock(): %w", err)
			}
			if err := node.data.PushAppHash(ctx, qc.Height(), types.GenAppHash(rng)); err != nil {
				return fmt.Errorf("PushAppHash(): %w", err)
			}
			vote, err := node.data.AppVote(ctx, qc.Height())
			if err != nil {
				return fmt.Errorf("AppVote(): %w", err)
			}
			appQCs = append(appQCs, data.TestAppQC(keys, vote.Proposal()))
		}
		return nil
	}))
	return appQCs
}

func TestAppQCStreamAcceptsHeldAndSkippedHeights(t *testing.T) {
	ctx := t.Context()
	rng := utils.TestRng()
	registry, keys := epoch.GenRegistry(rng, 1)
	node := newTestEnv(registry).AddNode(t, keys[0])
	qcs, blocks := testQCChain(rng, registry.MustEpoch(0), keys, 3)
	appQCs := pushBlocksAndAppHashes(t, rng, node, keys, qcs, blocks)
	err := scope.Run(ctx, func(ctx context.Context, s scope.Scope) error {
		serverConn, clientConn := conn.NewTestConn()
		server := rpc.NewServer[API]()
		client := rpc.NewClient[API]()
		s.SpawnBg(func() error { return utils.IgnoreAfterCancel(ctx, server.Run(ctx, serverConn)) })
		s.SpawnBg(func() error { return utils.IgnoreAfterCancel(ctx, client.Run(ctx, clientConn)) })
		s.SpawnBg(func() error {
			return utils.IgnoreAfterCancel(ctx, StreamAppQCs.Serve(ctx, server, func(ctx context.Context, stream rpc.Stream[*apb.AppQC, *pb.StreamAppQCsReq]) error {
				// The request shows that the client fixed appQCs[0] as the next AppQC of this stream.
				if _, err := stream.Recv(ctx); err != nil {
					return fmt.Errorf("stream.Recv(): %w", err)
				}
				// Another writer delivers appQCs[0] and appQCs[1] before this stream sends an AppQC.
				for _, appQC := range appQCs[:2] {
					if err := node.data.PushAppQC(ctx, appQC); err != nil {
						return fmt.Errorf("PushAppQC(): %w", err)
					}
				}
				// The stream sends appQCs[0], which the node now holds.
				if err := stream.Send(ctx, types.AppQCConv.Encode(appQCs[0])); err != nil {
					return fmt.Errorf("stream.Send(): %w", err)
				}
				// The stream skips appQCs[1]. Returning closes the stream.
				return stream.Send(ctx, types.AppQCConv.Encode(appQCs[2]))
			}))
		})
		// The client under test.
		return node.service.clientStreamAppQCs(ctx, client)
	})
	// The stream ended because the server closed it, not because the client rejected an AppQC.
	require.ErrorIs(t, err, mux.ErrRemoteClosed)
	// The node holds appQCs[0] to appQCs[2].
	require.Equal(t, qcs[2].Height()+1, node.data.NextAppQC())
}

func TestAppQCStreamRejectsOutOfOrderHeights(t *testing.T) {
	for _, tc := range []struct {
		name string
		// pushed are the chain positions of the AppQCs the client holds before it opens the stream.
		pushed []int
		// sent are the chain positions of the AppQCs the server sends, in order.
		sent []int
		// wantStored is the number of AppQCs, counted from appQCs[0], that the node holds at the end.
		wantStored int
	}{
		// The client holds appQCs[0] and appQCs[1], so it asks for appQCs[2]. appQCs[1] is below that.
		{name: "first below requested", pushed: []int{0, 1}, sent: []int{1}, wantStored: 2},
		// appQCs[0] is accepted. The second appQCs[0] is not above it.
		{name: "repeated", sent: []int{0, 0}, wantStored: 1},
		// appQCs[0] and appQCs[1] are accepted. Then appQCs[0] is below appQCs[1].
		{name: "decreasing", sent: []int{0, 1, 0}, wantStored: 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			rng := utils.TestRng()
			registry, keys := epoch.GenRegistry(rng, 1)
			node := newTestEnv(registry).AddNode(t, keys[0])
			qcs, blocks := testQCChain(rng, registry.MustEpoch(0), keys, 3)
			appQCs := pushBlocksAndAppHashes(t, rng, node, keys, qcs, blocks)
			// These AppQCs move the node's NextAppQC(), so they set the height that the client requests.
			for _, i := range tc.pushed {
				require.NoError(t, node.data.PushAppQC(ctx, appQCs[i]))
			}
			var sent []*types.AppQC
			for _, i := range tc.sent {
				sent = append(sent, appQCs[i])
			}
			err := scope.Run(ctx, func(ctx context.Context, s scope.Scope) error {
				serverConn, clientConn := conn.NewTestConn()
				server := rpc.NewServer[API]()
				client := rpc.NewClient[API]()
				s.SpawnBg(func() error { return utils.IgnoreAfterCancel(ctx, server.Run(ctx, serverConn)) })
				s.SpawnBg(func() error { return utils.IgnoreAfterCancel(ctx, client.Run(ctx, clientConn)) })
				s.SpawnBg(func() error { return serveAppQCs(ctx, server, sent) })
				// The client under test.
				return node.service.clientStreamAppQCs(ctx, client)
			})
			// The client rejects one AppQC and ends the stream.
			require.ErrorIs(t, err, types.ErrUnexpectedHeight)
			// The node stored the pushed AppQCs and the AppQCs accepted before the reject, and nothing after them.
			require.Equal(t, qcs[0].Height()+types.RoadHeight(tc.wantStored), node.data.NextAppQC())
		})
	}
}

func fetchCount(resource, reason string) int64 {
	return readCounter(Global.fetchAt(resource, reason))
}

func serveCount(resource, reason string) int64 {
	return readCounter(Global.serveAt(resource, reason))
}

func readCounter(c *tmprometheus.CounterInt) int64 {
	var m dto.Metric
	if err := c.Write(&m); err != nil {
		panic(err)
	}
	return int64(m.GetCounter().GetValue())
}

func TestBlockFetcherBoundsParallelismWithOvershoot(t *testing.T) {
	for _, tc := range []struct {
		validators int
		buffer     uint64
	}{{1, 100}, {3, 10}} {
		t.Run(fmt.Sprintf("validators=%d/buffer=%d", tc.validators, tc.buffer), func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				rng := utils.TestRng()
				params := utils.OrPanic1(types.EpochParamsBuilder{
					EpochLength:   108_000,
					ViewTimeout:   1500 * time.Millisecond,
					RoadInterval:  time.Second,
					LaneRangeCap:  10,
					LaneBufferCap: tc.buffer,
					MaxGas:        100_000_000,
					MaxGasWanted:  50_000_000,
					MaxTxs:        types.MaxTxsPerLaneBlock,
				}.Build())
				registry, keys := epoch.GenRegistryWithParams(rng, tc.validators, params)
				ep := registry.MustEpoch(0)
				limit := utils.Clamp[int](ep.TotalLaneBufferCap())
				state := utils.OrPanic1(data.NewState(&data.Config{App: abevm.TestEpochApp(registry)}, blockstore.NewTestStore(t)))
				service := NewFullNodeService(state, NewValidatorAddrs(state, true))
				prev := utils.None[*types.CommitQC]()
				blocks := map[types.LaneBlockPos]*types.LaneBlock{}
				// The final road takes the cached backlog above the fetch parallelism limit.
				for range limit/10 + 1 {
					qc, laneBlocks := data.TestCommitQC(rng, ep, keys, prev)
					require.NoError(t, state.PushPartialBlock(t.Context(), qc, nil))
					prev = utils.Some(qc.QC())
					for offset, block := range laneBlocks {
						blocks[types.LaneBlockPos{Height: qc.Height(), Offset: uint64(offset)}] = block
					}
				}
				require.Greater(t, len(blocks), limit)
				received := utils.NewWatch(new([]req))
				require.NoError(t, scope.Run(t.Context(), func(ctx context.Context, sc scope.Scope) error {
					sc.SpawnBg(func() error { return utils.IgnoreCancel(service.runBlockFetcher(ctx)) })
					sc.SpawnBg(func() error {
						for {
							request, err := utils.Recv(ctx, service.getBlockReqs)
							if err != nil {
								return utils.IgnoreCancel(err)
							}
							for requests, ctrl := range received.Lock() {
								*requests = append(*requests, request)
								ctrl.Updated()
							}
						}
					})
					for completed := range len(blocks) {
						target := min(limit+completed, len(blocks))
						for requests, ctrl := range received.Lock() {
							if err := ctrl.WaitUntil(ctx, func() bool { return len(*requests) >= target }); err != nil {
								return err
							}
						}
						synctest.Wait()
						var request req
						for requests := range received.Lock() {
							if len(*requests) != target {
								return fmt.Errorf("%d outstanding fetches, limit %d", len(*requests)-completed, limit)
							}
							request = (*requests)[completed]
						}
						// Each completion opens one slot, including for blocks in the overshoot road.
						if err := state.PushBlock(ctx, request.n, blocks[request.n]); err != nil {
							return err
						}
						close(request.done)
					}
					return nil
				}))
				require.Equal(t, state.NextQC(), state.NextFullBlock())
			})
		})
	}
}

func TestBlockFetcherDrainsBeforeUsingSmallerEpochLimit(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		rng := utils.TestRng()
		committee, keys := types.GenCommittee(rng, 2)
		params := utils.OrPanic1(types.EpochParamsBuilder{
			EpochLength:   108_000,
			ViewTimeout:   1500 * time.Millisecond,
			RoadInterval:  time.Second,
			LaneRangeCap:  1,
			LaneBufferCap: 1,
			MaxGas:        100_000_000,
			MaxGasWanted:  50_000_000,
			MaxTxs:        types.MaxTxsPerLaneBlock,
		}.Build())
		paramsBuilder := params.ToBuilder()
		paramsBuilder.EpochLength = 1
		params = utils.OrPanic1(paramsBuilder.Build())
		registry := utils.OrPanic1(epoch.TestGenesisRegistryWithParams(committee, 1, params))
		require.NoError(t, registry.PushEpoch(0, map[types.PublicKey]uint64{keys[0].Public(): 1}))
		state := utils.OrPanic1(data.NewState(&data.Config{App: abevm.TestEpochApp(registry)}, blockstore.NewTestStore(t)))
		service := NewFullNodeService(state, NewValidatorAddrs(state, true))
		lane := registry.MustEpoch(0).Committee().Lane(keys[0].Public()).OrPanic("lane")
		blocks := map[types.LaneBlockPos]*types.LaneBlock{}
		var qcs []*types.FullCommitQC
		prev := utils.None[*types.CommitQC]()
		for idx := range types.EpochIndex(2) {
			qc, laneBlocks := data.TestCommitQCOnLane(registry.MustEpoch(idx), keys, prev, lane)
			require.NoError(t, state.PushPartialBlock(t.Context(), qc, nil))
			qcs = append(qcs, qc)
			blocks[types.LaneBlockPos{Height: qc.Height()}] = laneBlocks[0]
			prev = utils.Some(qc.QC())
		}
		nextQC, nextBlocks := data.TestCommitQCOnLane(registry.MustEpoch(2), keys[:1], prev, lane)
		require.NoError(t, scope.Run(t.Context(), func(ctx context.Context, sc scope.Scope) error {
			sc.SpawnBg(func() error { return utils.IgnoreCancel(state.Run(ctx)) })
			sc.SpawnBg(func() error { return utils.IgnoreCancel(service.runBlockFetcher(ctx)) })
			var pending []req
			for range 2 {
				request, err := utils.Recv(ctx, service.getBlockReqs)
				if err != nil {
					return err
				}
				pending = append(pending, request)
				if err := state.PushBlock(ctx, request.n, blocks[request.n]); err != nil {
					return err
				}
			}
			// Certify the cached blocks while their fetch requests are still in flight.
			for _, qc := range qcs {
				hash := types.GenAppHash(rng)
				if err := state.PushAppHash(ctx, qc.Height(), hash); err != nil {
					return err
				}
				if err := state.PushAppQC(ctx, data.TestAppQC(keys, types.NewAppProposal(types.TestChainID, qc.QC().View(), hash))); err != nil {
					return err
				}
			}
			if err := state.PushPartialBlock(ctx, nextQC, nil); err != nil {
				return err
			}
			next := utils.NewAtomicSend(utils.None[req]())
			sc.Spawn(func() error {
				request, err := utils.Recv(ctx, service.getBlockReqs)
				if err != nil {
					return err
				}
				next.Store(utils.Some(request))
				return nil
			})
			synctest.Wait()
			if next.Load().IsPresent() {
				return fmt.Errorf("started a fetch before draining the previous epoch")
			}
			close(pending[0].done)
			synctest.Wait()
			if next.Load().IsPresent() {
				return fmt.Errorf("started a fetch while one request still fills the new limit")
			}
			close(pending[1].done)
			request, err := next.Wait(ctx, func(r utils.Option[req]) bool { return r.IsPresent() })
			if err != nil {
				return err
			}
			r := request.OrPanic("new epoch request")
			if r.n != (types.LaneBlockPos{Height: nextQC.Height()}) {
				return fmt.Errorf("unexpected fetch position: %v", r.n)
			}
			if err := state.PushBlock(ctx, r.n, nextBlocks[0]); err != nil {
				return err
			}
			close(r.done)
			return nil
		}))
		require.Equal(t, nextQC.Height()+1, state.NextFullBlock())
	})
}

func TestFetchBlockExponentialBackoff(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		rng := utils.TestRng()
		committee, keys := types.GenCommittee(rng, 2)
		registry := utils.OrPanic1(epoch.TestGenesisRegistry(committee, 1, 108_000))
		state := utils.OrPanic1(data.NewState(&data.Config{App: abevm.TestEpochApp(registry)}, blockstore.NewTestStore(t)))
		service := NewFullNodeService(state, NewValidatorAddrs(state, true))
		lane := registry.MustEpoch(0).Committee().Lane(keys[0].Public()).OrPanic("lane")
		qc, laneBlocks := data.TestCommitQCOnLane(registry.MustEpoch(0), keys, utils.None[*types.CommitQC](), lane)
		require.NoError(t, state.PushPartialBlock(t.Context(), qc, nil))

		wantDelays := []time.Duration{
			0,
			50 * time.Millisecond,
			100 * time.Millisecond,
			200 * time.Millisecond,
			400 * time.Millisecond,
			800 * time.Millisecond,
			1 * time.Second,
			1 * time.Second,
		}
		var gotDelays []time.Duration
		require.NoError(t, scope.Run(t.Context(), func(ctx context.Context, sc scope.Scope) error {
			sc.SpawnBg(func() error { return utils.IgnoreCancel(service.runBlockFetcher(ctx)) })
			last := time.Now()
			for i := range wantDelays {
				request, err := utils.Recv(ctx, service.getBlockReqs)
				if err != nil {
					return err
				}
				now := time.Now()
				gotDelays = append(gotDelays, now.Sub(last))
				last = now
				if i == len(wantDelays)-1 {
					if err := state.PushBlock(ctx, request.n, laneBlocks[0]); err != nil {
						return err
					}
				}
				close(request.done)
			}
			return nil
		}))
		require.Equal(t, wantDelays, gotDelays)
	})
}
