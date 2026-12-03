package statesync

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/fortytw2/leaktest"
	"github.com/stretchr/testify/assert"

	"github.com/sei-protocol/sei-chain/sei-tendermint/internal/p2p"
	"github.com/sei-protocol/sei-chain/sei-tendermint/internal/test/factory"
	"github.com/sei-protocol/sei-chain/sei-tendermint/libs/utils"
	"github.com/sei-protocol/sei-chain/sei-tendermint/libs/utils/require"
	"github.com/sei-protocol/sei-chain/sei-tendermint/libs/utils/scope"
	pb "github.com/sei-protocol/sei-chain/sei-tendermint/proto/tendermint/statesync"
	tmproto "github.com/sei-protocol/sei-chain/sei-tendermint/proto/tendermint/types"
	"github.com/sei-protocol/sei-chain/sei-tendermint/types"
)

type dispatcherTestSuite struct {
	network    *p2p.TestNetwork
	node       *p2p.TestNode
	dispatcher *Dispatcher
}

func dispatcherSetup(t *testing.T) *dispatcherTestSuite {
	t.Helper()

	network := p2p.MakeTestNetwork(t, p2p.TestNetworkOptions{
		NumNodes: 1,
		NodeOpts: p2p.TestNodeOptions{
			MaxConnected: utils.Some(100),
		},
	})
	n := network.Nodes()[0]
	ch, err := n.Router.OpenChannel(GetLightBlockChannelDescriptor())
	if err != nil {
		panic(err)
	}
	network.Start(t)
	t.Cleanup(leaktest.Check(t))

	return &dispatcherTestSuite{
		network:    network,
		node:       n,
		dispatcher: NewDispatcher(ch),
	}
}

type DispatcherNode struct {
	*p2p.TestNode
	blockCh *p2p.Channel[*pb.Message]
}

func (ts *dispatcherTestSuite) AddPeer(t *testing.T) *DispatcherNode {
	testNode := ts.network.MakeNode(t, p2p.TestNodeOptions{
		MaxConnected: utils.Some(1),
	})
	blockCh, err := testNode.Router.OpenChannel(GetLightBlockChannelDescriptor())
	if err != nil {
		panic(err)
	}
	n := &DispatcherNode{
		TestNode: testNode,
		blockCh:  blockCh,
	}
	require.NoError(t, ts.node.Connect(t.Context(), testNode))
	return n
}

// handleRequests is a helper function usually run in a separate go routine to
// imitate the expected responses of the reactor wired to the dispatcher
func (n *DispatcherNode) handleRequests(ctx context.Context, d *Dispatcher) error {
	for {
		req, err := n.blockCh.Recv(ctx)
		if err != nil {
			return nil
		}
		height := req.Message.Sum.(*pb.Message_LightBlockRequest).LightBlockRequest.Height
		resp := mockLBResp(ctx, n.NodeID, int64(height), time.Now())
		block, _ := resp.block.ToProto()
		if err := d.Respond(ctx, block, n.NodeID); err != nil {
			return fmt.Errorf("d.Respond(): %w", err)
		}
	}
}

func TestDispatcherBasic(t *testing.T) {
	const numPeers = 5
	ctx := t.Context()
	ts := dispatcherSetup(t)

	err := scope.Run(ctx, func(ctx context.Context, s scope.Scope) error {
		var peers []*DispatcherNode
		for range numPeers {
			n := ts.AddPeer(t)
			s.SpawnBg(func() error { return n.handleRequests(ctx, ts.dispatcher) })
			peers = append(peers, n)
		}

		// make a bunch of async requests and require that the correct responses are
		// given
		for i, peer := range peers {
			s.Spawn(func() error {
				height := int64(i + 1)
				lb, err := ts.dispatcher.LightBlock(ctx, height, peer.NodeID)
				if err != nil {
					return fmt.Errorf("LightBlock(%v): %w", height, err)
				}
				if lb.Height != height {
					return fmt.Errorf("expected height %v, got %v", height, lb.Height)
				}
				return nil
			})
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	// assert that all calls were responded to
	for calls := range ts.dispatcher.calls.Lock() {
		assert.Empty(t, calls)
	}
}

func TestDispatcherReturnsNoBlock(t *testing.T) {
	ts := dispatcherSetup(t)
	peer := ts.AddPeer(t)
	err := scope.Run(t.Context(), func(ctx context.Context, s scope.Scope) error {
		s.SpawnBg(func() error {
			for {
				_, err := peer.blockCh.Recv(ctx)
				if err != nil {
					return nil
				}
				if err := ts.dispatcher.Respond(ctx, nil, peer.NodeID); err != nil {
					return fmt.Errorf("d.Respond(): %w", err)
				}
			}
		})
		lb, err := ts.dispatcher.LightBlock(ctx, 1, peer.NodeID)
		if err != nil {
			return fmt.Errorf("LightBlock: %w", err)
		}
		if lb != nil {
			return fmt.Errorf("expected no light block, got %v", lb)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
}

func TestDispatcherDeliversOneResponsePerRequest(t *testing.T) {
	ts := dispatcherSetup(t)
	peer := ts.AddPeer(t)
	for height := range int64(20) {
		err := scope.Run(t.Context(), func(ctx context.Context, s scope.Scope) error {
			callCtx, cancel := context.WithCancel(ctx)
			defer cancel()
			call := s.Spawn1(func() (struct{}, error) {
				lb, err := ts.dispatcher.LightBlock(callCtx, height+1, peer.NodeID)
				if err != nil && !errors.Is(err, context.Canceled) {
					return struct{}{}, fmt.Errorf("LightBlock(): %w", err)
				}
				if err != nil {
					return struct{}{}, nil
				}
				if lb == nil || lb.Height != height+1 {
					return struct{}{}, fmt.Errorf("LightBlock() = %v, want block at height %v", lb, height+1)
				}
				return struct{}{}, nil
			})
			if _, err := peer.blockCh.Recv(ctx); err != nil {
				return fmt.Errorf("blockCh.Recv(): %w", err)
			}
			block, err := mockLBResp(ctx, peer.NodeID, height+1, time.Now()).block.ToProto()
			if err != nil {
				return fmt.Errorf("ToProto(): %w", err)
			}
			if err := ts.dispatcher.Respond(ctx, block, peer.NodeID); err != nil {
				return fmt.Errorf("first Respond(): %w", err)
			}
			cancel()
			if _, err := call.Join(ctx); err != nil {
				return fmt.Errorf("LightBlock() join: %w", err)
			}
			if err := ts.dispatcher.Respond(ctx, block, peer.NodeID); !errors.Is(err, ErrUnsolicitedResponse) {
				return fmt.Errorf("second Respond() = %v, want %v", err, ErrUnsolicitedResponse)
			}
			return nil
		})
		require.NoError(t, err)
	}
}

func TestDispatcherCleanupKeepsNewerCall(t *testing.T) {
	ts := dispatcherSetup(t)
	peer := ts.AddPeer(t)
	err := scope.Run(t.Context(), func(ctx context.Context, s scope.Scope) error {
		older := s.Spawn1(func() (*types.LightBlock, error) {
			return ts.dispatcher.LightBlock(ctx, 1, peer.NodeID)
		})
		if _, err := peer.blockCh.Recv(ctx); err != nil {
			return fmt.Errorf("blockCh.Recv(): %w", err)
		}
		// Claim the older call as Respond does, so that its cleanup runs after the newer call is dispatched.
		olderCall, ok := ts.dispatcher.pendingCall(peer.NodeID)
		if !ok || !ts.dispatcher.takeCall(peer.NodeID, olderCall) {
			return errors.New("takeCall(): no pending call")
		}
		newer := s.Spawn1(func() (*types.LightBlock, error) {
			return ts.dispatcher.LightBlock(ctx, 2, peer.NodeID)
		})
		if _, err := peer.blockCh.Recv(ctx); err != nil {
			return fmt.Errorf("blockCh.Recv(): %w", err)
		}
		if err := utils.Send(ctx, olderCall.answerCh, mockLBResp(ctx, peer.NodeID, 1, time.Now()).block); err != nil {
			return fmt.Errorf("Send(): %w", err)
		}
		if lb, err := older.Join(ctx); err != nil {
			return fmt.Errorf("older LightBlock() join: %w", err)
		} else if lb == nil || lb.Height != 1 {
			return fmt.Errorf("older LightBlock() = %v, want block at height 1", lb)
		}
		block, err := mockLBResp(ctx, peer.NodeID, 2, time.Now()).block.ToProto()
		if err != nil {
			return fmt.Errorf("ToProto(): %w", err)
		}
		if err := ts.dispatcher.Respond(ctx, block, peer.NodeID); err != nil {
			return fmt.Errorf("Respond(): %w", err)
		}
		lb, err := newer.Join(ctx)
		if err != nil {
			return fmt.Errorf("newer LightBlock() join: %w", err)
		}
		if lb == nil || lb.Height != 2 {
			return fmt.Errorf("newer LightBlock() = %v, want block at height 2", lb)
		}
		return nil
	})
	require.NoError(t, err)
}

func TestDispatcherRejectsResponseForReplacedCall(t *testing.T) {
	ts := dispatcherSetup(t)
	peer := ts.AddPeer(t)
	block, err := mockLBResp(t.Context(), peer.NodeID, 2, time.Now()).block.ToProto()
	require.NoError(t, err)
	var olderErr error
	newer, err := scope.Run1(t.Context(), func(ctx context.Context, s scope.Scope) (*types.LightBlock, error) {
		olderCtx, cancelOlder := context.WithCancel(ctx)
		defer cancelOlder()
		older := s.Spawn1(func() (struct{}, error) {
			_, olderErr = ts.dispatcher.LightBlock(olderCtx, 1, peer.NodeID)
			return struct{}{}, nil
		})
		if _, err := peer.blockCh.Recv(ctx); err != nil {
			return nil, err
		}
		// The older request times out while Respond decodes its response, and a newer request replaces it.
		olderCall, ok := ts.dispatcher.pendingCall(peer.NodeID)
		if !ok {
			return nil, errors.New("pendingCall(): no pending call")
		}
		cancelOlder()
		if _, err := older.Join(ctx); err != nil {
			return nil, err
		}
		newer := s.Spawn1(func() (*types.LightBlock, error) {
			return ts.dispatcher.LightBlock(ctx, 2, peer.NodeID)
		})
		if _, err := peer.blockCh.Recv(ctx); err != nil {
			return nil, err
		}
		if ts.dispatcher.takeCall(peer.NodeID, olderCall) {
			return nil, errors.New("the older response took the newer call")
		}
		if err := ts.dispatcher.Respond(ctx, block, peer.NodeID); err != nil {
			return nil, err
		}
		return newer.Join(ctx)
	})
	require.NoError(t, err)
	assert.ErrorIs(t, olderErr, context.Canceled)
	if assert.NotNil(t, newer) {
		assert.Equal(t, int64(2), newer.Height)
	}
}

func TestDispatcherRejectsLateResponseForEndedCall(t *testing.T) {
	ts := dispatcherSetup(t)
	peer := ts.AddPeer(t)
	late, err := mockLBResp(t.Context(), peer.NodeID, 1, time.Now()).block.ToProto()
	require.NoError(t, err)
	block, err := mockLBResp(t.Context(), peer.NodeID, 2, time.Now()).block.ToProto()
	require.NoError(t, err)
	var olderErr, lateErr error
	newer, err := scope.Run1(t.Context(), func(ctx context.Context, s scope.Scope) (*types.LightBlock, error) {
		olderCtx, cancelOlder := context.WithCancel(ctx)
		defer cancelOlder()
		older := s.Spawn1(func() (struct{}, error) {
			_, olderErr = ts.dispatcher.LightBlock(olderCtx, 1, peer.NodeID)
			return struct{}{}, nil
		})
		if _, err := peer.blockCh.Recv(ctx); err != nil {
			return nil, err
		}
		cancelOlder()
		if _, err := older.Join(ctx); err != nil {
			return nil, err
		}
		newer := s.Spawn1(func() (*types.LightBlock, error) {
			return ts.dispatcher.LightBlock(ctx, 2, peer.NodeID)
		})
		if _, err := peer.blockCh.Recv(ctx); err != nil {
			return nil, err
		}
		// The response to the older call arrives only after the newer call was dispatched.
		lateErr = ts.dispatcher.Respond(ctx, late, peer.NodeID)
		if err := ts.dispatcher.Respond(ctx, block, peer.NodeID); err != nil {
			return nil, err
		}
		return newer.Join(ctx)
	})
	require.NoError(t, err)
	assert.ErrorIs(t, olderErr, context.Canceled)
	assert.ErrorIs(t, lateErr, ErrUnsolicitedResponse)
	if assert.NotNil(t, newer) {
		assert.Equal(t, int64(2), newer.Height)
	}
}

func TestDispatcherKeepsCallAfterMalformedResponse(t *testing.T) {
	ts := dispatcherSetup(t)
	peer := ts.AddPeer(t)
	err := scope.Run(t.Context(), func(ctx context.Context, s scope.Scope) error {
		s.Spawn(func() error {
			if _, err := peer.blockCh.Recv(ctx); err != nil {
				return fmt.Errorf("blockCh.Recv(): %w", err)
			}
			if err := ts.dispatcher.Respond(ctx, &tmproto.LightBlock{}, peer.NodeID); err == nil || errors.Is(err, ErrUnsolicitedResponse) {
				return fmt.Errorf("malformed Respond() = %v, want a decoding error", err)
			}
			block, err := mockLBResp(ctx, peer.NodeID, 1, time.Now()).block.ToProto()
			if err != nil {
				return fmt.Errorf("ToProto(): %w", err)
			}
			if err := ts.dispatcher.Respond(ctx, block, peer.NodeID); err != nil {
				return fmt.Errorf("valid Respond(): %w", err)
			}
			return nil
		})
		lb, err := ts.dispatcher.LightBlock(ctx, 1, peer.NodeID)
		if err != nil {
			return fmt.Errorf("LightBlock(): %w", err)
		}
		if lb == nil || lb.Height != 1 {
			return fmt.Errorf("LightBlock() = %v, want block at height 1", lb)
		}
		return nil
	})
	require.NoError(t, err)
}

func TestDispatcherTimeOutWaitingOnLightBlock(t *testing.T) {
	ts := dispatcherSetup(t)
	peer := factory.NodeID(t, "a")

	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	_, err := ts.dispatcher.LightBlock(ctx, 1, peer)
	if !errors.Is(err, ErrDisconnected) {
		t.Fatalf("expected context.Canceled error, got %v", err)
	}
}

func TestDispatcherProviders(t *testing.T) {
	ctx := t.Context()
	ts := dispatcherSetup(t)
	var peers []*DispatcherNode
	for range 5 {
		n := ts.AddPeer(t)
		go n.handleRequests(ctx, ts.dispatcher)
		peers = append(peers, n)
	}
	chainID := "test-chain"
	for _, peer := range peers {
		p := NewBlockProvider(peer.NodeID, chainID, ts.dispatcher)
		assert.Equal(t, string(peer.NodeID), p.String())
		lb, err := p.LightBlock(ctx, 10)
		assert.NoError(t, err)
		assert.NotNil(t, lb)
	}
}

func TestPeerListBasic(t *testing.T) {
	t.Cleanup(leaktest.Check(t))

	ctx := t.Context()

	peerList := NewPeerList()
	assert.Zero(t, peerList.Len())
	numPeers := 10
	peerSet := createPeerSet(numPeers)

	for _, peer := range peerSet {
		peerList.Append(peer)
	}

	for idx, peer := range peerList.All() {
		assert.Equal(t, peer, peerSet[idx])
	}

	assert.Equal(t, numPeers, peerList.Len())

	half := numPeers / 2
	for i := range half {
		assert.Equal(t, peerSet[i], peerList.Pop(ctx))
	}
	assert.Equal(t, half, peerList.Len())

	// removing a peer that doesn't exist should not change the list
	peerList.Remove(types.NodeID("lp"))
	assert.Equal(t, half, peerList.Len())

	// removing a peer that exists should decrease the list size by one
	peerList.Remove(peerSet[half])
	assert.Equal(t, numPeers-half-1, peerList.Len())

	// popping the next peer should work as expected
	assert.Equal(t, peerSet[half+1], peerList.Pop(ctx))
	assert.Equal(t, numPeers-half-2, peerList.Len())

	// append the two peers back
	peerList.Append(peerSet[half])
	peerList.Append(peerSet[half+1])
	assert.Equal(t, half, peerList.Len())
}

func TestPeerListAllReturnsSnapshot(t *testing.T) {
	peerList := NewPeerList()
	peerSet := createPeerSet(2)
	for _, peer := range peerSet {
		peerList.Append(peer)
	}

	peers := peerList.All()
	require.Len(t, peers, 2)

	// Mutating the returned list must not mutate the internal peer list.
	peers[0] = peerSet[1]
	peers = peerList.All()
	require.Equal(t, peerSet[0], peers[0])
	require.Equal(t, peerSet[1], peers[1])
}

func TestPeerListBlocksWhenEmpty(t *testing.T) {
	t.Cleanup(leaktest.Check(t))
	peerList := NewPeerList()
	require.Zero(t, peerList.Len())
	doneCh := make(chan struct{})
	ctx := t.Context()
	go func() {
		peerList.Pop(ctx)
		close(doneCh)
	}()
	select {
	case <-doneCh:
		t.Error("empty peer list should not have returned result")
	case <-time.After(100 * time.Millisecond):
	}
}

func TestEmptyPeerListReturnsWhenContextCanceled(t *testing.T) {
	t.Cleanup(leaktest.Check(t))
	peerList := NewPeerList()
	require.Zero(t, peerList.Len())
	doneCh := make(chan struct{})

	ctx := t.Context()

	wrapped, cancel := context.WithCancel(ctx)
	go func() {
		peerList.Pop(wrapped)
		close(doneCh)
	}()
	select {
	case <-doneCh:
		t.Error("empty peer list should not have returned result")
	case <-time.After(100 * time.Millisecond):
	}

	cancel()

	select {
	case <-doneCh:
	case <-time.After(100 * time.Millisecond):
		t.Error("peer list should have returned after context canceled")
	}
}

func TestPeerListConcurrent(t *testing.T) {
	t.Cleanup(leaktest.Check(t))
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()

	peerList := NewPeerList()
	numPeers := 10

	wg := sync.WaitGroup{}
	// we run a set of goroutines requesting the next peer in the list. As the
	// peer list hasn't been populated each these go routines should block
	for i := 0; i < numPeers/2; i++ {
		go func() {
			_ = peerList.Pop(ctx)
			wg.Done()
		}()
	}

	// now we add the peers to the list, this should allow the previously
	// blocked go routines to unblock
	for _, peer := range createPeerSet(numPeers) {
		wg.Add(1)
		peerList.Append(peer)
	}

	// we request the second half of the peer set
	for i := 0; i < numPeers/2; i++ {
		go func() {
			_ = peerList.Pop(ctx)
			wg.Done()
		}()
	}

	// we use a context with cancel and a separate go routine to wait for all
	// the other goroutines to close.
	go func() { wg.Wait(); cancel() }()

	select {
	case <-time.After(time.Second):
		// not all of the blocked go routines waiting on peers have closed after
		// one second. This likely means the list got blocked.
		t.Failed()
	case <-ctx.Done():
		// there should be no peers remaining
		require.Equal(t, 0, peerList.Len())
	}
}

func TestPeerListRemove(t *testing.T) {
	peerList := NewPeerList()
	numPeers := 10

	peerSet := createPeerSet(numPeers)
	for _, peer := range peerSet {
		peerList.Append(peer)
	}

	for _, peer := range peerSet {
		peerList.Remove(peer)
		for _, p := range peerList.All() {
			require.NotEqual(t, p, peer)
		}
		numPeers--
		require.Equal(t, numPeers, peerList.Len())
	}
}

func createPeerSet(num int) []types.NodeID {
	peers := make([]types.NodeID, num)
	for i := range num {
		peers[i], _ = types.NewNodeID(strings.Repeat(fmt.Sprintf("%d", i), 2*types.NodeIDByteLength))
	}
	return peers
}

const testAppVersion = 9

func mockLBResp(ctx context.Context, peer types.NodeID, height int64, time time.Time) lightBlockResponse {
	vals, pv := factory.ValidatorSet(ctx, 3, 10)
	_, _, lb := mockLB(ctx, height, time, factory.MakeBlockID(), vals, pv)
	return lightBlockResponse{
		block: lb,
		peer:  peer,
	}
}

func mockLB(ctx context.Context, height int64, time time.Time, lastBlockID types.BlockID,
	currentVals *types.ValidatorSet, currentPrivVals []types.PrivValidator,
) (*types.ValidatorSet, []types.PrivValidator, *types.LightBlock) {
	header := factory.MakeHeader(&types.Header{
		Height:      height,
		LastBlockID: lastBlockID,
		Time:        time,
	})
	header.Version.App = testAppVersion

	nextVals, nextPrivVals := factory.ValidatorSet(ctx, 3, 10)
	header.ValidatorsHash = currentVals.Hash()
	header.NextValidatorsHash = nextVals.Hash()
	header.ConsensusHash = types.DefaultConsensusParams().HashConsensusParams()
	lastBlockID = factory.MakeBlockIDWithHash(header.Hash())
	voteSet := types.NewVoteSet(factory.DefaultTestChainID, height, 0, tmproto.PrecommitType, currentVals)
	commit, err := factory.MakeCommit(ctx, lastBlockID, height, 0, voteSet, currentPrivVals, time)
	if err != nil {
		panic(fmt.Errorf("factory.MakeCommit(): %w", err))
	}
	return nextVals, nextPrivVals, &types.LightBlock{
		SignedHeader: &types.SignedHeader{
			Header: header,
			Commit: commit,
		},
		ValidatorSet: currentVals,
	}
}
