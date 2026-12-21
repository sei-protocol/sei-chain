package evidence

import (
	"testing"

	dbm "github.com/tendermint/tm-db"

	"github.com/sei-protocol/sei-chain/sei-tendermint/internal/p2p"
	"github.com/sei-protocol/sei-chain/sei-tendermint/internal/test/factory"
	"github.com/sei-protocol/sei-chain/sei-tendermint/libs/utils/require"
	pb "github.com/sei-protocol/sei-chain/sei-tendermint/proto/tendermint/types"
	"github.com/sei-protocol/sei-chain/sei-tendermint/types"
)

// TestReactorRejectsEvidenceWithExcessiveValidatorSetPower checks that the reactor returns
// ErrTotalVotingPowerOverflow for an evidence message whose conflicting block carries a validator
// set of excessive total voting power.
func TestReactorRejectsEvidenceWithExcessiveValidatorSetPower(t *testing.T) {
	network := p2p.MakeTestNetwork(t, p2p.TestNetworkOptions{NumNodes: 2})
	nodeIDs := network.NodeIDs()
	reactor, err := NewReactor(network.Node(nodeIDs[0]).Router, NewPool(dbm.NewMemDB(), nil, nil, nil))
	require.NoError(t, err)
	ev := factory.ExcessivePowerEvidence(t)
	msg := p2p.RecvMsg[*pb.Evidence]{Message: &ev, From: nodeIDs[1]}

	// The router evicts the peer on any error, so only the handler result shows the error identity.
	err = reactor.handleEvidenceMessage(t.Context(), msg)
	require.ErrorIs(t, err, types.ErrTotalVotingPowerOverflow)
}
