package types

import (
	"fmt"

	abevm "github.com/sei-protocol/sei-chain/sei-tendermint/autobahn/evm"

	"github.com/sei-protocol/sei-chain/sei-tendermint/internal/autobahn/pb"
	"github.com/sei-protocol/sei-chain/sei-tendermint/internal/protoutils"
	"github.com/sei-protocol/sei-chain/sei-tendermint/libs/utils"
)

// AppHash represents EVM state hash.
// We don't even know here how long the hash can be.
type AppHash []byte

// AppProposal .
type AppProposal struct {
	utils.ReadOnly
	chainID    abevm.ChainID
	epochIndex EpochIndex
	height     RoadHeight
	appHash    AppHash
}

// NewAppProposal creates a new AppProposal of chainID.
func NewAppProposal(chainID abevm.ChainID, view View, appHash AppHash) *AppProposal {
	return &AppProposal{
		chainID:    chainID,
		epochIndex: view.EpochIndex,
		height:     view.Height,
		appHash:    appHash,
	}
}

// ChainID returns the chain ID of the chain the proposal belongs to.
func (m *AppProposal) ChainID() abevm.ChainID { return m.chainID }

// Height returns the road height of the proposal.
func (m *AppProposal) Height() RoadHeight { return m.height }

// AppHash .
func (m *AppProposal) AppHash() AppHash { return m.appHash }

// EpochIndex returns the epoch this proposal belongs to.
func (m *AppProposal) EpochIndex() EpochIndex { return m.epochIndex }

// Verify checks the AppProposal against the chain ID of the committee c and against qc, the
// CommitQC of its height.
func (m *AppProposal) Verify(c *Committee, qc *CommitQC) error {
	if err := m.verifyChainID(c); err != nil {
		return err
	}
	return m.VerifyView(qc)
}

// VerifyView checks that the AppProposal is for the height and epoch of qc.
func (m *AppProposal) VerifyView(qc *CommitQC) error {
	if got, want := m.Height(), qc.Height(); got != want {
		return fmt.Errorf("Height() = %v, want %v", got, want)
	}
	if got, want := m.EpochIndex(), qc.View().EpochIndex; got != want {
		return fmt.Errorf("epoch_index = %d, want %d", got, want)
	}

	return nil
}

// verifyChainID checks the chain ID of the AppProposal against the committee c.
func (m *AppProposal) verifyChainID(c *Committee) error {
	if err := VerifyChainID(m.chainID, c.ChainID()); err != nil {
		return fmt.Errorf("chain_id: %w", err)
	}
	return nil
}

// AppProposalConv is a protobuf converter for AppProposal.
var AppProposalConv = protoutils.Conv[*AppProposal, *pb.AppProposal]{
	Encode: func(m *AppProposal) *pb.AppProposal {
		return &pb.AppProposal{
			Height:     new(uint64(m.height)),
			AppHash:    m.appHash,
			EpochIndex: new(uint64(m.epochIndex)),
			ChainId:    new(uint64(m.chainID)),
		}
	},
	Decode: func(m *pb.AppProposal) (*AppProposal, error) {
		if m.Height == nil {
			return nil, fmt.Errorf("height: missing")
		}
		if m.EpochIndex == nil {
			return nil, fmt.Errorf("epoch_index: missing")
		}
		if len(m.AppHash) == 0 {
			return nil, fmt.Errorf("app_hash: missing")
		}
		if m.ChainId == nil {
			return nil, fmt.Errorf("chain_id: missing")
		}
		return &AppProposal{
			chainID:    abevm.ChainID(*m.ChainId),
			epochIndex: EpochIndex(*m.EpochIndex),
			height:     RoadHeight(*m.Height),
			appHash:    AppHash(m.AppHash),
		}, nil
	},
}
