package types

import (
	"encoding/json"
	"testing"
	"time"

	"github.com/sei-protocol/sei-chain/sei-tendermint/internal/protoutils"
	"github.com/sei-protocol/sei-chain/sei-tendermint/libs/utils"
)

func firstErr(errs ...error) error {
	for _, err := range errs {
		if err != nil {
			return err
		}
	}
	return nil
}

// msgTest tests a converter, generalized msg converter and signed msg converter.
func msgTest[T Msg, P protoutils.Message, SP protoutils.Message](
	rng utils.Rng,
	msg T,
	conv protoutils.Conv[T, P],
	signedConv protoutils.Conv[*Signed[T], SP],
) error {
	return firstErr(
		conv.Test(msg),
		MsgConv.Test(msg),
		signedConv.Test(GenSigned(rng, msg)),
	)
}

// TestConv tests the protobuf converters.
func TestConv(t *testing.T) {
	rng := utils.TestRng()
	for range 10 {
		if err := firstErr(
			TimeConv.Test(utils.GenTimestamp(rng)),
			EpochConv.Test(GenEpochWithCommittee(rng, utils.OrPanic1(NewCommittee(TestChainID, map[PublicKey]uint64{GenPublicKey(rng): 1})))),
			DurationConv.Test(time.Duration(int64(rng.Uint64()))),
			PublicKeyConv.Test(GenPublicKey(rng)),
			LaneIDConv.Test(GenLaneID(rng)),
			LaneBlockPosConv.Test(LaneBlockPos{Height: GenRoadHeight(rng), Offset: rng.Uint64()}),
			SignatureConv.Test(GenSignature(rng)),
			LaneBlockHeaderConv.Test(GenLaneBlockHeader(rng)),
			PayloadConv.Test(GenPayload(rng)),
			LaneBlockConv.Test(GenLaneBlock(rng)),
			LaneQCConv.Test(GenLaneQC(rng)),
			RoadBlockHeaderConv.Test(GenProposal(rng).Header()),
			FullProposalConv.Test(GenFullProposal(rng)),
			PrepareQCConv.Test(GenPrepareQC(rng)),
			CommitQCConv.Test(GenCommitQC(rng)),
			FullCommitQCConv.Test(GenFullCommitQC(rng)),
			TimeoutQCConv.Test(GenTimeoutQC(rng)),
			FullTimeoutVoteConv.Test(GenFullTimeoutVote(rng)),
			AppProposalConv.Test(GenAppProposal(rng)),
			AppQCConv.Test(GenAppQC(rng)),
			AppVoteConv.Test(GenAppVote(rng)),
			LaneRangeConv.Test(GenLaneRange(rng)),
			ViewConv.Test(GenView(rng)),
			ConsensusMsgConv.Test(GenFullProposal(rng)),
			ConsensusMsgConv.Test(&ConsensusMsgPrepareVote{GenSigned(rng, GenPrepareVote(rng))}),
			ConsensusMsgConv.Test(&ConsensusMsgCommitVote{GenSigned(rng, GenCommitVote(rng))}),
			ConsensusMsgConv.Test(GenFullTimeoutVote(rng)),
			ConsensusMsgConv.Test(GenTimeoutQC(rng)),
			msgTest(rng, GenLaneProposal(rng), LaneProposalConv, SignedLaneProposalConv),
			msgTest(rng, GenLaneVote(rng), LaneVoteConv, SignedLaneVoteConv),
			msgTest(rng, GenProposal(rng), ProposalConv, SignedProposalConv),
			msgTest(rng, GenPrepareVote(rng), PrepareVoteConv, SignedPrepareVoteConv),
			msgTest(rng, GenCommitVote(rng), CommitVoteConv, SignedCommitVoteConv),
			msgTest(rng, GenTimeoutVote(rng), TimeoutVoteConv, SignedTimeoutVoteConv),
			msgTest(rng, GenAppVote(rng), AppVoteConv, SignedAppVoteConv),
			msgTest(rng, GetChallenge(rng), ChallengeConv, SignedChallengeConv),
			msgTest(rng, GenValidatorAddrAnnouncement(rng), ValidatorAddrAnnouncementConv, SignedValidatorAddrAnnouncementConv),
		); err != nil {
			t.Error(err)
		}
	}
}

func TestMarshal(t *testing.T) {
	rng := utils.TestRng()
	var got, want struct {
		K  PublicKey
		Mk utils.Option[PublicKey]
		My utils.Option[PublicKey]
	}
	want.K = GenPublicKey(rng)
	want.Mk = utils.Some(GenPublicKey(rng))
	j, err := json.Marshal(want)
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(j, &got); err != nil {
		t.Fatal(err)
	}
	if err := utils.TestDiff(want, got); err != nil {
		t.Fatal(err)
	}
}

func makePrepareQC(keys []SecretKey, vote *PrepareVote) *PrepareQC {
	var votes []*Signed[*PrepareVote]
	for _, k := range keys {
		votes = append(votes, k.Sign(vote))
	}
	return NewPrepareQC(votes)
}

func TestNewTimeoutQC(t *testing.T) {
	rng := utils.TestRng()
	_, keys := GenCommittee(rng, 10)
	view := GenView(rng)
	var votes []*FullTimeoutVote
	wantView := View{EpochIndex: view.EpochIndex}
	for _, k := range keys {
		pView := View{
			Height:     view.Height,
			Number:     GenViewNumber(rng) % view.Number,
			EpochIndex: view.EpochIndex,
		}
		p := &Proposal{viewNumber: pView.Number, header: newRoadBlockHeader(TestChainID, pView.EpochIndex, pView.Height, utils.Some(GenRoadBlockHeaderHash(rng)), utils.GenTimestamp(rng), rng.GenSlice(GenLaneRange))}
		if wantView.Less(pView) {
			wantView = pView
		}
		votes = append(votes, NewFullTimeoutVote(TestChainID, k, view, utils.Some(makePrepareQC(keys, NewPrepareVote(p)))))
	}
	tQC := NewTimeoutQC(votes)
	pQC, ok := tQC.LatestPrepareQC().Get()
	if !ok {
		t.Fatalf("tQC.LatestPrepareQC() missing")
	}
	if gotView := pQC.View(); gotView != wantView {
		t.Fatalf("tQC.LatestPrepareQC().View() = %v, want %v", gotView, wantView)
	}
}

// TestNewTimeoutQC_MixedPrepareQCs verifies quorum-intersection behavior:
// even if only one vote carries a PrepareQC, NewTimeoutQC picks it up
// and Verify accepts the result.
func TestNewTimeoutQC_MixedPrepareQCs(t *testing.T) {
	rng := utils.TestRng()
	committee, keys := GenCommittee(rng, 4)
	ep := NewEpoch(GenEpochIndex(rng), 0, committee, DefaultEpochParams())
	view := View{Height: 0, Number: 0, EpochIndex: ep.EpochIndex()}

	voteProposal := ProposalAt(ep, view)
	pqc := makePrepareQC(keys, NewPrepareVote(voteProposal))

	// Only keys[0] carries the PrepareQC; the rest carry None.
	votes := make([]*FullTimeoutVote, len(keys))
	votes[0] = NewFullTimeoutVote(TestChainID, keys[0], view, utils.Some(pqc))
	for i := 1; i < len(keys); i++ {
		votes[i] = NewFullTimeoutVote(TestChainID, keys[i], view, utils.None[*PrepareQC]())
	}

	tqc := NewTimeoutQC(votes)
	got, ok := tqc.LatestPrepareQC().Get()
	if !ok {
		t.Fatal("LatestPrepareQC must be present when at least one vote carries it")
	}
	if got.View() != view {
		t.Fatalf("LatestPrepareQC.View() = %v, want %v", got.View(), view)
	}
	if err := tqc.Verify(TestChainID, ep, utils.None[*CommitQC]()); err != nil {
		t.Fatalf("Verify: %v", err)
	}
}

// TestNewTimeoutQC_AllNone verifies that when no vote carries a PrepareQC,
// the resulting TimeoutQC has None and Verify accepts it.
func TestNewTimeoutQC_AllNone(t *testing.T) {
	rng := utils.TestRng()
	committee, keys := GenCommittee(rng, 4)
	ep := NewEpoch(GenEpochIndex(rng), 0, committee, DefaultEpochParams())
	view := View{Height: 0, Number: 0, EpochIndex: ep.EpochIndex()}

	votes := make([]*FullTimeoutVote, len(keys))
	for i, k := range keys {
		votes[i] = NewFullTimeoutVote(TestChainID, k, view, utils.None[*PrepareQC]())
	}

	tqc := NewTimeoutQC(votes)
	if tqc.LatestPrepareQC().IsPresent() {
		t.Fatal("LatestPrepareQC should be None when no vote carries one")
	}
	if err := tqc.Verify(TestChainID, ep, utils.None[*CommitQC]()); err != nil {
		t.Fatalf("Verify: %v", err)
	}
}

// TestTimeoutQCVerify_HighestPrepareQCSelected verifies that when votes carry
// PrepareQCs at different views, the highest is selected and Verify passes.
func TestTimeoutQCVerify_HighestPrepareQCSelected(t *testing.T) {
	rng := utils.TestRng()
	committee, keys := GenCommittee(rng, 4)
	ep := NewEpoch(GenEpochIndex(rng), 0, committee, DefaultEpochParams())
	view := View{Height: 0, Number: 5, EpochIndex: ep.EpochIndex()}

	makePQCAt := func(vn ViewNumber) *PrepareQC {
		pView := View{Height: 0, Number: vn, EpochIndex: ep.EpochIndex()}
		voteProposal := ProposalAt(ep, pView)
		return makePrepareQC(keys, NewPrepareVote(voteProposal))
	}

	// keys[0] has PrepareQC at view number 2, keys[1] at 4, rest None.
	votes := make([]*FullTimeoutVote, len(keys))
	votes[0] = NewFullTimeoutVote(TestChainID, keys[0], view, utils.Some(makePQCAt(2)))
	votes[1] = NewFullTimeoutVote(TestChainID, keys[1], view, utils.Some(makePQCAt(4)))
	votes[2] = NewFullTimeoutVote(TestChainID, keys[2], view, utils.None[*PrepareQC]())
	votes[3] = NewFullTimeoutVote(TestChainID, keys[3], view, utils.None[*PrepareQC]())

	tqc := NewTimeoutQC(votes)
	got, ok := tqc.LatestPrepareQC().Get()
	if !ok {
		t.Fatal("LatestPrepareQC must be present")
	}
	wantView := View{Height: 0, Number: 4, EpochIndex: ep.EpochIndex()}
	if got.View() != wantView {
		t.Fatalf("LatestPrepareQC.View() = %v, want %v", got.View(), wantView)
	}
	if err := tqc.Verify(TestChainID, ep, utils.None[*CommitQC]()); err != nil {
		t.Fatalf("Verify: %v", err)
	}
}
