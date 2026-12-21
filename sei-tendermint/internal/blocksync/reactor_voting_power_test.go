package blocksync

import (
	"testing"
	"time"

	"github.com/sei-protocol/sei-chain/sei-tendermint/config"
	"github.com/sei-protocol/sei-chain/sei-tendermint/internal/p2p"
	sf "github.com/sei-protocol/sei-chain/sei-tendermint/internal/state/test/factory"
	"github.com/sei-protocol/sei-chain/sei-tendermint/internal/test/factory"
	"github.com/sei-protocol/sei-chain/sei-tendermint/libs/utils/require"
	pb "github.com/sei-protocol/sei-chain/sei-tendermint/proto/tendermint/blocksync"
	tmproto "github.com/sei-protocol/sei-chain/sei-tendermint/proto/tendermint/types"
	"github.com/sei-protocol/sei-chain/sei-tendermint/types"
)

// TestReactorRejectsBlockResponseWithExcessiveValidatorSetPower checks that the reactor returns
// ErrTotalVotingPowerOverflow for a block response whose block carries evidence with a validator
// set of excessive total voting power.
func TestReactorRejectsBlockResponseWithExcessiveValidatorSetPower(t *testing.T) {
	ctx := t.Context()

	cfg, err := config.ResetTestRoot(t.TempDir(), "block_sync_excessive_power")
	require.NoError(t, err)
	valSet, _ := factory.ValidatorSet(ctx, 1, 30)
	genDoc := factory.GenesisDoc(cfg, time.Now(), valSet.Validators, factory.ConsensusParams())
	network := p2p.MakeTestNetwork(t, p2p.TestNetworkOptions{NumNodes: 2})
	nodeIDs := network.NodeIDs()
	syncID, peerID := nodeIDs[0], nodeIDs[1]

	reactor, _ := makeReactor(ctx, t, genDoc, network.Node(syncID).Router, true, func() {}, config.DefaultSelfRemediationConfig())
	peer := p2p.TestMakeChannelNoCleanup(t, network.Node(peerID), GetChannelDescriptor())

	state, err := reactor.stateStore.Load()
	require.NoError(t, err)
	blockProto, err := sf.MakeBlock(state, 1, &types.Commit{}).ToProto()
	require.NoError(t, err)
	blockProto.Evidence = tmproto.EvidenceList{Evidence: []tmproto.Evidence{factory.ExcessivePowerEvidence(t)}}
	msg := p2p.RecvMsg[*pb.Message]{Message: wrap(&pb.BlockResponse{Block: blockProto}), From: peerID}

	require.NoError(t, reactor.Start(ctx))
	t.Cleanup(reactor.Wait)
	network.Start(t)

	// The reactor sends a status request to a new peer only after it starts its block pool, which
	// the reactor needs to decode a block response.
	statusRequest, err := peer.Recv(ctx)
	require.NoError(t, err)
	_, ok := statusRequest.Message.Sum.(*pb.Message_StatusRequest)
	require.True(t, ok)

	// The router evicts the peer on any error, so only the handler result shows the error identity.
	err = reactor.handleMessage(msg)
	require.ErrorIs(t, err, types.ErrTotalVotingPowerOverflow)
}
