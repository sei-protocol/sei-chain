package consensus

import (
	"testing"

	"github.com/sei-protocol/sei-chain/sei-tendermint/autobahn/types"
	"github.com/sei-protocol/sei-chain/sei-tendermint/libs/utils"
	"github.com/sei-protocol/sei-chain/sei-tendermint/libs/utils/require"
)

type voteTestEnv struct {
	keys   []types.SecretKey
	ep     *types.Epoch
	view   types.View
	quorum []types.SecretKey
}

func newVoteTestEnv(rng utils.Rng) voteTestEnv {
	keys := rng.GenSliceN(4, types.GenSecretKey)
	weights := make(map[types.PublicKey]uint64, len(keys))
	for _, k := range keys {
		weights[k.Public()] = 1
	}
	c := utils.OrPanic1(types.NewCommittee(weights))
	ep := types.NewEpoch(0, 0, c, types.DefaultEpochParams())
	return voteTestEnv{
		keys:   keys,
		ep:     ep,
		view:   types.View{Height: 0, Number: 0, EpochIndex: ep.EpochIndex()},
		quorum: types.TestKeysWithWeight(c, keys, c.CommitQuorum()),
	}
}

// keyWeight is the total committee weight held by keys.
func keyWeight(c *types.Committee, keys []types.SecretKey) uint64 {
	total := uint64(0)
	for _, k := range keys {
		total += c.Weight(k.Public())
	}
	return total
}

// splitBelowQuorum divides the committee into two groups that each fall short of quorum
// but together exceed it, so a QC forming across both groups proves their votes shared a
// bucket rather than reaching quorum on their own.
func (e voteTestEnv) splitBelowQuorum(t *testing.T) (first, second []types.SecretKey) {
	c := e.ep.Committee()
	first, second = e.keys[:len(e.keys)/2], e.keys[len(e.keys)/2:]
	require.True(t, keyWeight(c, first) < c.CommitQuorum())
	require.True(t, keyWeight(c, second) < c.CommitQuorum())
	require.True(t, keyWeight(c, first)+keyWeight(c, second) >= c.CommitQuorum())
	return first, second
}

func signedPhaseVoteForTest[M interface {
	types.Msg
	View() types.View
}](vote *types.Signed[M]) phaseVote[*types.Signed[M], types.Hash[M]] {
	return phaseVote[*types.Signed[M], types.Hash[M]]{vote: vote, key: vote.Key(), view: vote.Msg().View(), bucket: vote.Hash()}
}

func timeoutPhaseVoteForTest(vote *types.FullTimeoutVote) phaseVote[*types.FullTimeoutVote, types.View] {
	view := vote.View()
	return phaseVote[*types.FullTimeoutVote, types.View]{vote: vote, key: vote.Vote().Key(), view: view, bucket: view}
}

func TestPhaseVotes_RejectsFutureEpoch(t *testing.T) {
	e := newVoteTestEnv(utils.TestRng())
	tv := newTimeoutVotes(newCommitteeTracker(e.ep))
	future := types.View{EpochIndex: e.ep.EpochIndex() + 1, Height: e.ep.RoadRange().Next}
	vote := types.NewFullTimeoutVote(e.keys[0], future, utils.None[*types.PrepareQC]())

	require.Error(t, tv.Push(e.ep, timeoutPhaseVoteForTest(vote)))
}

func TestPrepareVotes_QuorumFormsQC(t *testing.T) {
	rng := utils.TestRng()
	e := newVoteTestEnv(rng)
	pv := newPrepareVotes(newCommitteeTracker(e.ep))
	proposal := types.GenProposalForEpoch(rng, e.ep, e.view)

	for _, k := range e.quorum[:len(e.quorum)-1] {
		pv.pushVerified(e.ep.Committee(), signedPhaseVoteForTest(k.Sign(types.NewPrepareVote(proposal))))
		require.False(t, pv.qc.Load().IsPresent())
	}
	last := e.quorum[len(e.quorum)-1]
	pv.pushVerified(e.ep.Committee(), signedPhaseVoteForTest(last.Sign(types.NewPrepareVote(proposal))))
	got, ok := pv.qc.Load().Get()
	require.True(t, ok)
	require.Equal(t, e.view, got.View())
	require.NoError(t, got.Verify(e.ep, utils.None[*types.CommitQC]()))
}

func TestPrepareVotes_CountsAcceptedNotDuplicates(t *testing.T) {
	rng := utils.TestRng()
	e := newVoteTestEnv(rng)
	pv := newPrepareVotes(newCommitteeTracker(e.ep))
	proposal := types.GenProposalForEpoch(rng, e.ep, e.view)
	ingested := func(k types.SecretKey) int64 {
		return gathered(t, "tendermint_internal_autobahn_consensus_votes_ingested", map[string]string{
			"type":      "prepare",
			"validator": k.Public().ED25519().Address().String(),
		})
	}
	a, b := e.quorum[0], e.quorum[1]
	beforeA, beforeB := ingested(a), ingested(b)
	vote := a.Sign(types.NewPrepareVote(proposal))
	pv.pushVerified(e.ep.Committee(), signedPhaseVoteForTest(vote))
	pv.pushVerified(e.ep.Committee(), signedPhaseVoteForTest(vote))
	require.Equal(t, beforeA+1, ingested(a))
	require.Equal(t, beforeB, ingested(b))
}

func TestPrepareVotes_DoesNotReplaceQCAtSameView(t *testing.T) {
	rng := utils.TestRng()
	e := newVoteTestEnv(rng)
	pv := newPrepareVotes(newCommitteeTracker(e.ep))
	view1 := e.view.Next()
	proposal := types.GenProposalForEpoch(rng, e.ep, view1)

	for _, k := range e.quorum {
		pv.pushVerified(e.ep.Committee(), signedPhaseVoteForTest(k.Sign(types.NewPrepareVote(proposal))))
	}
	before, ok := pv.qc.Load().Get()
	require.True(t, ok)
	require.Equal(t, view1, before.View())
	pv.pushVerified(e.ep.Committee(), signedPhaseVoteForTest(e.keys[len(e.quorum)].Sign(types.NewPrepareVote(proposal))))
	after, ok := pv.qc.Load().Get()
	require.True(t, ok)
	require.True(t, before == after)
}

func TestPrepareVotes_ReplacesQCAtNewerView(t *testing.T) {
	rng := utils.TestRng()
	e := newVoteTestEnv(rng)
	pv := newPrepareVotes(newCommitteeTracker(e.ep))
	view1 := e.view.Next()
	c := e.ep.Committee()

	p0 := types.GenProposalForEpoch(rng, e.ep, e.view)
	for _, k := range e.quorum {
		pv.pushVerified(c, signedPhaseVoteForTest(k.Sign(types.NewPrepareVote(p0))))
	}
	got, ok := pv.qc.Load().Get()
	require.True(t, ok)
	require.Equal(t, e.view, got.View())

	p1 := types.GenProposalForEpoch(rng, e.ep, view1)
	for _, k := range e.quorum[:len(e.quorum)-1] {
		pv.pushVerified(c, signedPhaseVoteForTest(k.Sign(types.NewPrepareVote(p1))))
		current, ok := pv.qc.Load().Get()
		require.True(t, ok)
		require.True(t, current == got)
	}
	last := e.quorum[len(e.quorum)-1]
	pv.pushVerified(c, signedPhaseVoteForTest(last.Sign(types.NewPrepareVote(p1))))
	got, ok = pv.qc.Load().Get()
	require.True(t, ok)
	require.Equal(t, view1, got.View())
	require.NoError(t, got.Verify(e.ep, utils.None[*types.CommitQC]()))
}

func TestPrepareVotes_KeepsFirstVoteAtSameView(t *testing.T) {
	rng := utils.TestRng()
	e := newVoteTestEnv(rng)
	c := e.ep.Committee()
	pv := newPrepareVotes(newCommitteeTracker(e.ep))
	proposal := types.GenProposalForEpoch(rng, e.ep, e.view)
	conflict := types.GenProposalForEpoch(rng, e.ep, e.view)

	pv.pushVerified(c, signedPhaseVoteForTest(e.quorum[0].Sign(types.NewPrepareVote(proposal))))
	pv.pushVerified(c, signedPhaseVoteForTest(e.quorum[0].Sign(types.NewPrepareVote(conflict))))
	for _, k := range e.quorum[1:] {
		pv.pushVerified(c, signedPhaseVoteForTest(k.Sign(types.NewPrepareVote(proposal))))
	}
	qc, ok := pv.qc.Load().Get()
	require.True(t, ok)
	require.Equal(t, proposal.View(), qc.View())
	require.NoError(t, qc.Verify(e.ep, utils.None[*types.CommitQC]()))
}

func TestPrepareVotes_IgnoresStaleVoteFromSameValidator(t *testing.T) {
	rng := utils.TestRng()
	e := newVoteTestEnv(rng)
	c := e.ep.Committee()
	pv := newPrepareVotes(newCommitteeTracker(e.ep))
	older := types.GenProposalForEpoch(rng, e.ep, e.view)
	newer := types.GenProposalForEpoch(rng, e.ep, e.view.Next())

	pv.pushVerified(c, signedPhaseVoteForTest(e.quorum[0].Sign(types.NewPrepareVote(newer))))
	pv.pushVerified(c, signedPhaseVoteForTest(e.quorum[0].Sign(types.NewPrepareVote(older))))
	for _, k := range e.quorum[1:] {
		pv.pushVerified(c, signedPhaseVoteForTest(k.Sign(types.NewPrepareVote(newer))))
	}
	qc, ok := pv.qc.Load().Get()
	require.True(t, ok)
	require.Equal(t, newer.View(), qc.View())
	require.NoError(t, qc.Verify(e.ep, utils.None[*types.CommitQC]()))
}

func TestPrepareVotes_IgnoresVerifiedVotesFromEarlierEpoch(t *testing.T) {
	rng := utils.TestRng()
	e := newVoteTestEnv(rng)
	c := e.ep.Committee()
	next := types.NewEpoch(1, e.ep.RoadRange().Next, c, e.ep.Params())
	oldProposal := types.GenProposalForEpoch(rng, e.ep, e.view)
	newProposal := types.GenProposalForEpoch(rng, next, types.View{Height: next.RoadRange().First})
	pv := newPrepareVotes(newCommitteeTracker(e.ep))

	pv.pushVerified(c, signedPhaseVoteForTest(e.quorum[0].Sign(types.NewPrepareVote(newProposal))))
	for _, k := range e.quorum {
		pv.pushVerified(c, signedPhaseVoteForTest(k.Sign(types.NewPrepareVote(oldProposal))))
	}
	require.False(t, pv.qc.Load().IsPresent())

	for _, k := range e.quorum[1:] {
		pv.pushVerified(c, signedPhaseVoteForTest(k.Sign(types.NewPrepareVote(newProposal))))
	}
	qc, ok := pv.qc.Load().Get()
	require.True(t, ok)
	require.Equal(t, newProposal.View(), qc.View())
}

// Prepare votes are bucketed by vote hash, so votes for conflicting proposals at the
// same view never combine into a QC.
func TestPrepareVotes_ConflictingProposalsDoNotFormQC(t *testing.T) {
	rng := utils.TestRng()
	e := newVoteTestEnv(rng)
	pv := newPrepareVotes(newCommitteeTracker(e.ep))
	first, second := e.splitBelowQuorum(t)
	a := types.GenProposalForEpoch(rng, e.ep, e.view)
	b := types.GenProposalForEpoch(rng, e.ep, e.view)

	for _, k := range first {
		pv.pushVerified(e.ep.Committee(), signedPhaseVoteForTest(k.Sign(types.NewPrepareVote(a))))
	}
	for _, k := range second {
		pv.pushVerified(e.ep.Committee(), signedPhaseVoteForTest(k.Sign(types.NewPrepareVote(b))))
	}
	require.False(t, pv.qc.Load().IsPresent())
}

func TestCommitVotes_QuorumFormsQC(t *testing.T) {
	rng := utils.TestRng()
	e := newVoteTestEnv(rng)
	cv := newCommitVotes(newCommitteeTracker(e.ep))
	proposal := types.GenProposalForEpoch(rng, e.ep, e.view)

	prepareQC := types.BuildPrepareQC(e.keys, proposal)
	for _, k := range e.quorum {
		cv.pushVerified(e.ep.Committee(), signedPhaseVoteForTest(k.Sign(types.NewCommitVote(prepareQC))))
	}
	got, ok := cv.qc.Load().Get()
	require.True(t, ok)
	require.Equal(t, e.view, got.View())
	require.NoError(t, got.Verify(e.ep, utils.None[*types.CommitQC]()))
}

// Commit votes are bucketed by vote hash, so votes for conflicting proposals at the same
// view never combine into a QC.
func TestCommitVotes_ConflictingProposalsDoNotFormQC(t *testing.T) {
	rng := utils.TestRng()
	e := newVoteTestEnv(rng)
	cv := newCommitVotes(newCommitteeTracker(e.ep))
	first, second := e.splitBelowQuorum(t)
	a := types.GenProposalForEpoch(rng, e.ep, e.view)
	b := types.GenProposalForEpoch(rng, e.ep, e.view)

	prepareQC := types.BuildPrepareQC(e.keys, a)
	for _, k := range first {
		cv.pushVerified(e.ep.Committee(), signedPhaseVoteForTest(k.Sign(types.NewCommitVote(prepareQC))))
	}
	otherPrepareQC := types.BuildPrepareQC(e.keys, b)
	for _, k := range second {
		cv.pushVerified(e.ep.Committee(), signedPhaseVoteForTest(k.Sign(types.NewCommitVote(otherPrepareQC))))
	}
	require.False(t, cv.qc.Load().IsPresent())
}

func TestTimeoutVotes_QuorumFormsQC(t *testing.T) {
	rng := utils.TestRng()
	e := newVoteTestEnv(rng)
	tv := newTimeoutVotes(newCommitteeTracker(e.ep))
	pqc := makePrepareQC(e.keys, types.GenProposalForEpoch(rng, e.ep, e.view))

	for _, k := range e.quorum {
<<<<<<< HEAD
		tv.pushVerified(e.ep.Committee(), timeoutPhaseVoteForTest(types.NewFullTimeoutVote(k, e.view, utils.Some(pqc))))
=======
		tv.pushVerifiedVote(e.ep.Committee(), types.NewFullTimeoutVote(types.TestChainID, k, e.view, utils.Some(pqc)))
>>>>>>> origin/main
	}
	got, ok := tv.qc.Load().Get()
	require.True(t, ok)
	require.Equal(t, e.view, got.View())
	require.NoError(t, got.Verify(e.ep, utils.None[*types.CommitQC]()))
	require.True(t, got.LatestPrepareQC().IsPresent())
}

// Timeout votes are bucketed by view rather than by content, so a quorum still forms when
// signers report different prepare QCs.
func TestTimeoutVotes_DifferingPrepareQCsFormQC(t *testing.T) {
	rng := utils.TestRng()
	e := newVoteTestEnv(rng)
	tv := newTimeoutVotes(newCommitteeTracker(e.ep))
	pqc := makePrepareQC(e.keys, types.GenProposalForEpoch(rng, e.ep, e.view))

	for i, k := range e.quorum {
		latest := utils.None[*types.PrepareQC]()
		if i == 0 {
			latest = utils.Some(pqc)
		}
<<<<<<< HEAD
		tv.pushVerified(e.ep.Committee(), timeoutPhaseVoteForTest(types.NewFullTimeoutVote(k, e.view, latest)))
=======
		tv.pushVerifiedVote(e.ep.Committee(), types.NewFullTimeoutVote(types.TestChainID, k, e.view, latest))
>>>>>>> origin/main
	}
	got, ok := tv.qc.Load().Get()
	require.True(t, ok)
	require.NoError(t, got.Verify(e.ep, utils.None[*types.CommitQC]()))
	require.True(t, got.LatestPrepareQC().IsPresent())
}
