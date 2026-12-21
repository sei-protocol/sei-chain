package pex

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	atypes "github.com/sei-protocol/sei-chain/sei-tendermint/autobahn/types"
	"github.com/sei-protocol/sei-chain/sei-tendermint/crypto/ed25519"
	"github.com/sei-protocol/sei-chain/sei-tendermint/internal/p2p"
	"github.com/sei-protocol/sei-chain/sei-tendermint/libs/utils"
	"github.com/sei-protocol/sei-chain/sei-tendermint/libs/utils/require"
	pb "github.com/sei-protocol/sei-chain/sei-tendermint/proto/tendermint/p2p"
	"github.com/sei-protocol/sei-chain/sei-tendermint/types"
)

const (
	testSendInterval = 500 * time.Millisecond
	shortWait        = 5 * time.Second
)

func TestReactorBasic(t *testing.T) {
	ctx := t.Context()
	t.Log("start a network with one mock reactor and one \"real\" reactor")
	testNet := setupNetwork(t, testOptions{
		MockNodes:  1,
		TotalNodes: 2,
	})
	testNet.connectAll(t)
	testNet.start(ctx, t)

	t.Log("assert that the mock node receives a request from the real node")
	testNet.listenForRequest(ctx, t, 1, 0, shortWait)

	t.Log("assert that when a mock node sends a request it receives a response")
	testNet.sendRequest(t, 0, 1)
	testNet.listenForResponse(ctx, t, 1, 0, shortWait)
}

func TestReactorSkipsInvalidAddresses(t *testing.T) {
	for _, hostnameLen := range []int{254, 265} {
		t.Run(fmt.Sprint(hostnameLen), func(t *testing.T) {
			ctx := t.Context()
			testNet := setupNetwork(t, testOptions{MockNodes: 1, TotalNodes: 2})
			testNet.connectAll(t)
			testNet.start(ctx, t)
			senderID, receiverID := testNet.nodes[0], testNet.nodes[1]
			receiver := testNet.network.Node(receiverID)
			originalConn := receiver.WaitForConnAndGet(ctx, senderID)
			target := testNet.network.MakeNode(t, p2p.TestNodeOptions{})
			_, err := target.Router.OpenChannel(ChannelDescriptor())
			require.NoError(t, err)
			invalid := target.NodeAddress
			invalid.HostPort.Hostname = strings.Repeat("h", hostnameLen)
			require.LessOrEqual(t, len(invalid.String()), 320)
			testNet.pexChannels[senderID].Send(wrap(&pb.PexResponse{Addresses: []*pb.PexAddress{
				{Url: invalid.String()},
				{Url: target.NodeAddress.String()},
				{},
				{Url: "invalid"},
			}}), receiverID)
			require.NoError(t, receiver.WaitForConn(ctx, target.NodeID, true))
			require.Equal(t, originalConn, receiver.WaitForConnAndGet(ctx, senderID))
		})
	}
}

func TestReactorConnectFullNetwork(t *testing.T) {
	ctx := t.Context()

	testNet := setupNetwork(t, testOptions{
		TotalNodes: 4,
	})

	// make every node be only connected with one other node (it actually ends up
	// being two because of two way connections but oh well)
	testNet.seedAddrs(t)
	testNet.start(ctx, t)

	t.Logf("assert that all nodes add each other in the network")
	for idx := 0; idx < len(testNet.nodes); idx++ {
		testNet.requireNumberOfPeers(t, idx, len(testNet.nodes)-1)
	}
}

func TestReactorSendsRequestsTooOften(t *testing.T) {
	ctx := t.Context()
	testNet := setupNetwork(t, testOptions{
		MockNodes:  1,
		TotalNodes: 2,
	})
	testNet.connectAll(t)
	testNet.start(ctx, t)

	n0, n1 := testNet.checkNodePair(t, 0, 1)
	ch := testNet.pexChannels[n0]
	conn := testNet.peerConn(t, 1, 0)
	t.Log("Send request too many times.")
	for range maxPeerRecvBurst + 10 {
		ch.Send(wrap(&pb.PexRequest{}), n1)
	}
	t.Log("n1 should force disconnect.")
	testNet.listenForPeerDown(t, 1, conn)
}

func TestReactorSendsResponseWithoutRequest(t *testing.T) {
	t.Skip("This test needs updated https://github.com/tendermint/tendermint/issue/7634")
	ctx := t.Context()

	testNet := setupNetwork(t, testOptions{
		MockNodes:  1,
		TotalNodes: 3,
	})
	testNet.connectAll(t)
	testNet.start(ctx, t)

	conn := testNet.peerConn(t, 1, 0)
	// firstNode sends the secondNode an unrequested response
	// NOTE: secondNode will send a request by default during startup so we send
	// two responses to counter that.
	testNet.sendResponse(t, 0, 1, []int{2})
	testNet.sendResponse(t, 0, 1, []int{2})

	// secondNode should evict the firstNode
	testNet.listenForPeerDown(t, 1, conn)
}

func TestReactorErrorsOnReceivingTooManyPeers(t *testing.T) {
	ctx := t.Context()
	testNet := setupNetwork(t, testOptions{
		MockNodes:  1,
		TotalNodes: 2,
	})
	testNet.connectAll(t)
	testNet.start(ctx, t)

	n0, n1 := testNet.checkNodePair(t, 0, 1)
	ch := testNet.pexChannels[n0]
	conn := testNet.peerConn(t, 1, 0)

	t.Log("wait for a request")
	for {
		m, err := ch.Recv(ctx)
		require.NoError(t, err)
		require.Equal(t, n1, m.From)
		_, ok := m.Message.Sum.(*pb.PexMessage_PexRequest)
		if !ok {
			continue
		}
		break
	}

	t.Log("send a response with too many addresses")
	addresses := make([]*pb.PexAddress, 101)
	for i := range addresses {
		nodeAddress := p2p.NodeAddress{NodeID: randomNodeID()}
		addresses[i] = &pb.PexAddress{
			Url: nodeAddress.String(),
		}
	}
	ch.Send(wrap(&pb.PexResponse{Addresses: addresses}), n1)

	t.Log("n1 should force disconnect.")
	testNet.listenForPeerDown(t, 1, conn)
}

type reactorTestSuite struct {
	network *p2p.TestNetwork

	reactors    map[types.NodeID]*Reactor
	pexChannels map[types.NodeID]*p2p.Channel[*pb.PexMessage]

	nodes []types.NodeID
	mocks []types.NodeID
	total int
	opts  testOptions
}

type testOptions struct {
	MockNodes    int
	TotalNodes   int
	MaxConnected utils.Option[int]
}

// setup setups a test suite with a network of nodes. Mocknodes represent the
// hollow nodes that the test can listen and send on
func setupNetwork(t *testing.T, opts testOptions) *reactorTestSuite {
	t.Helper()

	require.Greater(t, opts.TotalNodes, opts.MockNodes)
	networkOpts := p2p.TestNetworkOptions{
		NumNodes: opts.TotalNodes,
		NodeOpts: p2p.TestNodeOptions{
			MaxConnected: opts.MaxConnected,
		},
	}
	realNodes := opts.TotalNodes - opts.MockNodes

	rts := &reactorTestSuite{
		network:     p2p.MakeTestNetwork(t, networkOpts),
		reactors:    make(map[types.NodeID]*Reactor, realNodes),
		pexChannels: make(map[types.NodeID]*p2p.Channel[*pb.PexMessage], opts.TotalNodes),
		total:       opts.TotalNodes,
		opts:        opts,
	}

	for idx, node := range rts.network.Nodes() {
		nodeID := node.NodeID

		// the first nodes in the array are always mock nodes
		if idx < opts.MockNodes {
			rts.mocks = append(rts.mocks, nodeID)
			var err error
			rts.pexChannels[nodeID], err = node.Router.OpenChannel(ChannelDescriptor())
			require.NoError(t, err)
		} else {
			reactor, err := NewReactor(
				node.Router,
				testSendInterval,
			)
			if err != nil {
				t.Fatalf("NewReactor(): %v", err)
			}
			rts.reactors[nodeID] = reactor
		}
		rts.nodes = append(rts.nodes, nodeID)
	}

	require.Len(t, rts.reactors, realNodes)

	return rts
}

// starts up the pex reactors for each node
func (r *reactorTestSuite) start(ctx context.Context, t *testing.T) {
	t.Helper()

	for name, reactor := range r.reactors {
		require.NoError(t, reactor.Start(ctx))
		require.True(t, reactor.IsRunning())
		t.Log("started", name)
	}
	t.Cleanup(func() {
		for _, reactor := range r.reactors {
			if reactor.IsRunning() {
				reactor.Wait()
				require.False(t, reactor.IsRunning())
			}
		}
	})
}

func (r *reactorTestSuite) listenFor(
	ctx context.Context,
	t *testing.T,
	node types.NodeID,
	conditional func(msg p2p.RecvMsg[*pb.PexMessage]) bool,
	assertion func(t *testing.T, msg p2p.RecvMsg[*pb.PexMessage]) bool,
	waitPeriod time.Duration,
) {
	ctx, cancel := context.WithTimeout(ctx, waitPeriod)
	defer cancel()
	for {
		m, err := r.pexChannels[node].Recv(ctx)
		if err != nil {
			break
		}
		if conditional(m) && assertion(t, m) {
			return
		}
	}

	if errors.Is(ctx.Err(), context.DeadlineExceeded) {
		require.Fail(t, "timed out waiting for message",
			"node=%v, waitPeriod=%s", node, waitPeriod)
	}

}

func (r *reactorTestSuite) listenForRequest(ctx context.Context, t *testing.T, fromNode, toNode int, waitPeriod time.Duration) {
	to, from := r.checkNodePair(t, toNode, fromNode)
	conditional := func(msg p2p.RecvMsg[*pb.PexMessage]) bool {
		return msg.Message.GetPexRequest() != nil && msg.From == from
	}
	assertion := func(t *testing.T, msg p2p.RecvMsg[*pb.PexMessage]) bool {
		require.Equal(t, wrap(&pb.PexRequest{}), msg.Message)
		return true
	}
	r.listenFor(ctx, t, to, conditional, assertion, waitPeriod)
}

func (r *reactorTestSuite) listenForResponse(
	ctx context.Context,
	t *testing.T,
	fromNode, toNode int,
	waitPeriod time.Duration,
) {
	to, from := r.checkNodePair(t, toNode, fromNode)
	conditional := func(msg p2p.RecvMsg[*pb.PexMessage]) bool {
		_, ok := msg.Message.Sum.(*pb.PexMessage_PexResponse)
		return ok && msg.From == from
	}
	assertion := func(t *testing.T, msg p2p.RecvMsg[*pb.PexMessage]) bool {
		_ = msg.Message.Sum.(*pb.PexMessage_PexResponse)
		return true
	}
	r.listenFor(ctx, t, to, conditional, assertion, waitPeriod)
}

// peerConn returns the connection onNode currently holds to withNode. Capture it before triggering a
// disconnect so listenForPeerDown can observe that connection's teardown even if the peer reconnects.
func (r *reactorTestSuite) peerConn(t *testing.T, onNode, withNode int) *p2p.ConnV2 {
	on, with := r.checkNodePair(t, onNode, withNode)
	return r.network.Node(on).WaitForConnAndGet(t.Context(), with)
}

func (r *reactorTestSuite) listenForPeerDown(
	t *testing.T,
	onNode int,
	conn *p2p.ConnV2,
) {
	r.network.Node(r.nodes[onNode]).WaitForDisconnect(t.Context(), conn)
}

func (r *reactorTestSuite) getAddressesFor(nodes []int) []*pb.PexAddress {
	addresses := make([]*pb.PexAddress, len(nodes))
	for idx, node := range nodes {
		nodeID := r.nodes[node]
		addresses[idx] = &pb.PexAddress{
			Url: r.network.Node(nodeID).NodeAddress.String(),
		}
	}
	return addresses
}

func (r *reactorTestSuite) sendRequest(t *testing.T, fromNode, toNode int) {
	t.Helper()
	to, from := r.checkNodePair(t, toNode, fromNode)
	r.pexChannels[from].Send(wrap(&pb.PexRequest{}), to)
}

func (r *reactorTestSuite) sendResponse(
	t *testing.T,
	fromNode, toNode int,
	withNodes []int,
) {
	t.Helper()
	from, to := r.checkNodePair(t, fromNode, toNode)
	addrs := r.getAddressesFor(withNodes)
	r.pexChannels[from].Send(wrap(&pb.PexResponse{Addresses: addrs}), to)
}

func (r *reactorTestSuite) requireNumberOfPeers(t *testing.T, nodeIndex, numPeers int) {
	r.network.Node(r.nodes[nodeIndex]).WaitForConns(t.Context(), numPeers)
}

func (r *reactorTestSuite) connectAll(t *testing.T) {
	r.network.Start(t)
}

// Adds enough addresses to peerManagers, so that all nodes are discoverable.
func (r *reactorTestSuite) seedAddrs(t *testing.T) {
	t.Helper()
	for i := range r.total - 1 {
		n1 := r.network.Node(r.nodes[i])
		n2 := r.network.Node(r.nodes[i+1])
		require.NoError(t, n1.Router.AddAddrs(n2.NodeID, utils.Slice(n2.NodeAddress)))
	}
}

func (r *reactorTestSuite) checkNodePair(t *testing.T, first, second int) (types.NodeID, types.NodeID) {
	require.NotEqual(t, first, second)
	require.Less(t, first, r.total)
	require.Less(t, second, r.total)
	return r.nodes[first], r.nodes[second]
}

func randomNodeID() types.NodeID {
	return types.NodeIDFromPubKey(atypes.NodeSecretKeyFromED25519(ed25519.GenerateSecretKey()).Public())
}
