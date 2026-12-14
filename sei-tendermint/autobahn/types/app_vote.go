package types

import (
	"fmt"

	"github.com/sei-protocol/sei-chain/sei-tendermint/internal/autobahn/pb"
	"github.com/sei-protocol/sei-chain/sei-tendermint/internal/protoutils"
	"github.com/sei-protocol/sei-chain/sei-tendermint/libs/utils"
)

// AppVote .
type AppVote struct {
	utils.ReadOnly
	proposal *AppProposal
}

// NewAppVote creates a new AppVote.
func NewAppVote(proposal *AppProposal) *AppVote {
	return &AppVote{proposal: proposal}
}

// Proposal returns the state proposal.
func (m *AppVote) Proposal() *AppProposal { return m.proposal }

// Verify checks the vote against the committee of ep and against qc, the CommitQC of its height.
func (m *AppVote) Verify(ep *Epoch, qc *CommitQC) error {
	if err := m.proposal.VerifyChainID(ep.Committee()); err != nil {
		return err
	}
	return m.proposal.Verify(qc)
}

// AppVoteConv is the protobuf converter for AppVote.
var AppVoteConv = protoutils.Conv[*AppVote, *pb.AppProposal]{
	Encode: func(m *AppVote) *pb.AppProposal {
		return AppProposalConv.Encode(m.proposal)
	},
	Decode: func(m *pb.AppProposal) (*AppVote, error) {
		proposal, err := AppProposalConv.DecodeReq(m)
		if err != nil {
			return nil, fmt.Errorf("proposal: %w", err)
		}
		return &AppVote{proposal: proposal}, nil
	},
}
