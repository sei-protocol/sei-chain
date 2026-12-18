package types

import (
	"errors"
	"fmt"

	abevm "github.com/sei-protocol/sei-chain/sei-tendermint/autobahn/evm"

	"github.com/sei-protocol/sei-chain/sei-tendermint/internal/autobahn/pb"
	"github.com/sei-protocol/sei-chain/sei-tendermint/internal/protoutils"
	"github.com/sei-protocol/sei-chain/sei-tendermint/libs/utils"
)

// TimeoutVote .
type TimeoutVote struct {
	utils.ReadOnly
	chainID         abevm.ChainID
	view            View
	latestPrepareQC utils.Option[ViewNumber]
}

// NewTimeoutVote creates a new TimeoutVote of chainID.
func NewTimeoutVote(chainID abevm.ChainID, view View, latestPrepareQC utils.Option[ViewNumber]) *TimeoutVote {
	return &TimeoutVote{
		chainID:         chainID,
		view:            view,
		latestPrepareQC: latestPrepareQC,
	}
}

// View .
func (m *TimeoutVote) View() View {
	return m.view
}

// EpochIndex returns the epoch this vote belongs to.
func (m *TimeoutVote) EpochIndex() EpochIndex { return m.view.EpochIndex }

// Verify checks the chain ID, epoch binding and road range validity of the vote.
func (m *TimeoutVote) Verify(ep *Epoch) error {
	if err := VerifyChainID(m.chainID, ep.Committee().ChainID()); err != nil {
		return fmt.Errorf("chain_id: %w", err)
	}
	return m.view.Verify(ep)
}

// latestPrepareQCView is the highest view number for which a PrepareQC was observed by the node.
func (m *TimeoutVote) latestPrepareQCView() utils.Option[View] {
	return m.latestPrepareQC.Map(func(n ViewNumber) View {
		return View{Height: m.view.Height, Number: n, EpochIndex: m.view.EpochIndex}
	})
}

// FullTimeoutVote .
type FullTimeoutVote struct {
	utils.ReadOnly
	vote            *Signed[*TimeoutVote]
	latestPrepareQC utils.Option[*PrepareQC]
}

// NewFullTimeoutVote creates a new FullTimeoutVote of chainID.
func NewFullTimeoutVote(chainID abevm.ChainID, key SecretKey, view View, latestPrepareQC utils.Option[*PrepareQC]) *FullTimeoutVote {
	vote := NewTimeoutVote(chainID, view, latestPrepareQC.Map(func(qc *PrepareQC) ViewNumber { return qc.View().Number }))
	return &FullTimeoutVote{
		vote:            key.Sign(vote),
		latestPrepareQC: latestPrepareQC,
	}
}

// Vote .
func (m *FullTimeoutVote) Vote() *Signed[*TimeoutVote] {
	return m.vote
}

// View .
func (m *FullTimeoutVote) View() View {
	return m.vote.Msg().View()
}

// Verify verifies the FullTimeoutVote against the epoch.
func (m *FullTimeoutVote) Verify(ep *Epoch) error {
	if err := m.vote.Msg().Verify(ep); err != nil {
		return err
	}
	c := ep.Committee()
	if !c.HasReplica(m.vote.Key()) {
		return fmt.Errorf("%q is not a replica", m.vote.Key())
	}
	if err := m.vote.VerifySig(); err != nil {
		return err
	}
	if want, ok := m.vote.Msg().latestPrepareQCView().Get(); ok {
		pQC, ok := m.latestPrepareQC.Get()
		if !ok {
			return errors.New("missing latestPrepareQC")
		}
		// TODO: verifying PrepareQC in all Timeout votes might be too inefficient.
		// If it is, we can skip duplicated verification.
		// A timeout vote can arrive before its parent CommitQC, so the parent is not checked here.
		// TimeoutQC.Verify checks it for the PrepareQC that the reproposal re-signs.
		if err := pQC.verifyWithoutParent(ep); err != nil {
			return fmt.Errorf("latestPrepareQC: %w", err)
		}
		if got := pQC.View(); got != want {
			return fmt.Errorf("latestPrepareQC view mismatch, got %v, want %v", got, want)
		}
	} else {
		if _, ok := m.latestPrepareQC.Get(); ok {
			return errors.New("unnecessary latestPrepareQC")
		}
	}
	return nil
}

// TimeoutQC .
type TimeoutQC struct {
	utils.ReadOnly
	votes           []*Signed[*TimeoutVote]
	latestPrepareQC utils.Option[*PrepareQC]
}

// NewTimeoutQC creates a new TimeoutQC.
func NewTimeoutQC(fullVotes []*FullTimeoutVote) *TimeoutQC {
	if len(fullVotes) == 0 {
		panic("qc cannot be empty")
	}
	latestPrepareQC := utils.None[*PrepareQC]()
	votes := make([]*Signed[*TimeoutVote], 0, len(fullVotes))
	for _, v := range fullVotes {
		votes = append(votes, v.Vote())
		if qc := v.latestPrepareQC; NextViewOpt(latestPrepareQC).Less(NextViewOpt(qc)) {
			latestPrepareQC = qc
		}
	}
	return &TimeoutQC{
		votes:           votes,
		latestPrepareQC: latestPrepareQC,
	}
}

// View .
func (m *TimeoutQC) View() View {
	return m.votes[0].Msg().View()
}

// Votes .
func (m *TimeoutQC) Votes() []*Signed[*TimeoutVote] {
	return m.votes
}

// LatestPrepareQC returns the highest PrepareQC observed by signers.
func (m *TimeoutQC) LatestPrepareQC() utils.Option[*PrepareQC] {
	return m.latestPrepareQC
}

// Verify verifies the TimeoutQC against the epoch and the previous CommitQC.
// Verifying TimeoutQC should NOT require previous TimeoutQC,
// since observing prior TimeoutQCs is not required in the pb.
func (m *TimeoutQC) Verify(ep *Epoch, prev utils.Option[*CommitQC]) error {
	view := m.View()
	// The loop below checks each vote again. This check runs first, so that a QC of another epoch
	// or chain returns that error and not the height error below.
	if err := m.votes[0].Msg().Verify(ep); err != nil {
		return err
	}
	c := ep.Committee()
	// Check that the TimeoutQC is from the correct consensus instance.
	if got, want := view.Height, nextRoadHeight(ep, prev); got != want {
		return fmt.Errorf("timeoutQC.View().Height = %v, want %v", got, want)
	}
	// Verify the signatures.
	weight := uint64(0)
	done := map[PublicKey]struct{}{}
	for _, v := range m.votes {
		if _, ok := done[v.sig.key]; ok {
			return fmt.Errorf("duplicate vote from %q", v.sig.key)
		}
		weight += c.Weight(v.sig.key)
		done[v.sig.key] = struct{}{}
		if !c.HasReplica(v.Key()) {
			return fmt.Errorf("%q is not a replica", v.Key())
		}
		if err := v.Msg().Verify(ep); err != nil {
			return fmt.Errorf("votes[%q]: %w", v.Key(), err)
		}
		if err := v.VerifySig(); err != nil {
			return err
		}
	}
	// Verify that we have enough votes.
	if got, want := weight, c.TimeoutQuorum(); got < want {
		return fmt.Errorf("got %v votes weight, want >= %v", got, want)
	}
	h := utils.None[ViewNumber]()
	// Check that the votes come from the same view.
	for _, v := range m.Votes() {
		if got := v.Msg().View(); got != view {
			return fmt.Errorf("votes[%q].View() = %v, want %v", v.sig.key, got, view)
		}
		if x, ok := v.Msg().latestPrepareQC.Get(); ok && x >= NextOpt(h) {
			h = utils.Some(x)
		}
	}
	// Check that the prepareQC is present iff needed.
	if vn, ok := h.Get(); ok {
		pQC, ok := m.latestPrepareQC.Get()
		if !ok {
			return errors.New("missing latestPrepareQC")
		}
		if got, want := pQC.View(), (View{Height: view.Height, Number: vn, EpochIndex: view.EpochIndex}); got != want {
			return fmt.Errorf("latestPrepareQC view number mismatch, got %v, want %v", got, want)
		}
		// The reproposal re-signs this header, so it must follow the previous road block.
		if err := pQC.Verify(ep, prev); err != nil {
			return fmt.Errorf("latestPrepareQC: %w", err)
		}
	} else {
		if _, ok := m.latestPrepareQC.Get(); ok {
			return errors.New("unnecessary latestPrepareQC")
		}
	}
	return nil
}

func (m *TimeoutQC) reproposal() (*Proposal, bool) {
	pQC, ok := m.latestPrepareQC.Get()
	if !ok {
		return nil, false
	}
	return &Proposal{viewNumber: m.View().Number.Next(), header: pQC.Header()}, true
}

// ViewConv is the protobuf converter for View.
var ViewConv = protoutils.Conv[View, *pb.View]{
	Encode: func(m View) *pb.View {
		return &pb.View{
			Height:     new(uint64(m.Height)),
			Number:     new(uint64(m.Number)),
			EpochIndex: new(uint64(m.EpochIndex)),
		}
	},
	Decode: func(m *pb.View) (View, error) {
		if m.Height == nil {
			return View{}, fmt.Errorf("height: missing")
		}
		if m.Number == nil {
			return View{}, fmt.Errorf("number: missing")
		}
		if m.EpochIndex == nil {
			return View{}, fmt.Errorf("epoch_index: missing")
		}
		return View{
			Height:     RoadHeight(*m.Height),
			Number:     ViewNumber(*m.Number),
			EpochIndex: EpochIndex(*m.EpochIndex),
		}, nil
	},
}

// TimeoutVoteConv is the protobuf converter for TimeoutVote.
var TimeoutVoteConv = protoutils.Conv[*TimeoutVote, *pb.TimeoutVote]{
	Encode: func(m *TimeoutVote) *pb.TimeoutVote {
		return &pb.TimeoutVote{
			ChainId: new(uint64(m.chainID)),
			View:    ViewConv.Encode(m.view),
			LatestPrepareQcViewNumber: func() *uint64 {
				if v, ok := m.latestPrepareQC.Get(); ok {
					return new(uint64(v))
				}
				return nil
			}(),
		}
	},
	Decode: func(m *pb.TimeoutVote) (*TimeoutVote, error) {
		view, err := ViewConv.DecodeReq(m.View)
		if err != nil {
			return nil, fmt.Errorf("view: %w", err)
		}
		if m.ChainId == nil {
			return nil, fmt.Errorf("chain_id: missing")
		}
		return &TimeoutVote{
			chainID: abevm.ChainID(*m.ChainId),
			view:    view,
			latestPrepareQC: func() utils.Option[ViewNumber] {
				if v := m.LatestPrepareQcViewNumber; v != nil {
					return utils.Some(ViewNumber(*v))
				}
				return utils.None[ViewNumber]()
			}(),
		}, nil
	},
}

// FullTimeoutVoteConv is the protobuf converter for FullTimeoutVote.
var FullTimeoutVoteConv = protoutils.Conv[*FullTimeoutVote, *pb.FullTimeoutVote]{
	Encode: func(m *FullTimeoutVote) *pb.FullTimeoutVote {
		return &pb.FullTimeoutVote{
			VoteV2:          SignedTimeoutVoteConv.Encode(m.vote),
			LatestPrepareQc: PrepareQCConv.EncodeOpt(m.latestPrepareQC),
		}
	},
	Decode: func(m *pb.FullTimeoutVote) (*FullTimeoutVote, error) {
		vote, err := SignedTimeoutVoteConv.DecodeReq(m.VoteV2)
		if err != nil {
			return nil, fmt.Errorf("vote_v2: %w", err)
		}
		latestPrepareQC, err := PrepareQCConv.DecodeOpt(m.LatestPrepareQc)
		if err != nil {
			return nil, fmt.Errorf("latest_prepare_qc: %w", err)
		}
		return &FullTimeoutVote{
			vote:            vote,
			latestPrepareQC: latestPrepareQC,
		}, nil
	},
}

// TimeoutQCConv is the protobuf converter for TimeoutQC.
var TimeoutQCConv = protoutils.Conv[*TimeoutQC, *pb.TimeoutQC]{
	Encode: func(m *TimeoutQC) *pb.TimeoutQC {
		return &pb.TimeoutQC{
			VotesV2:         SignedTimeoutVoteConv.EncodeSlice(m.votes),
			LatestPrepareQc: PrepareQCConv.EncodeOpt(m.latestPrepareQC),
		}
	},
	Decode: func(m *pb.TimeoutQC) (*TimeoutQC, error) {
		votes, err := SignedTimeoutVoteConv.DecodeSlice(m.VotesV2)
		if err != nil {
			return nil, fmt.Errorf("votes_v2: %w", err)
		}
		if len(votes) == 0 {
			return nil, errors.New("votes_v2: missing")
		}
		latestPrepareQC, err := PrepareQCConv.DecodeOpt(m.LatestPrepareQc)
		if err != nil {
			return nil, fmt.Errorf("latest_prepare_qc: %w", err)
		}
		return &TimeoutQC{
			votes:           votes,
			latestPrepareQC: latestPrepareQC,
		}, nil
	},
}
