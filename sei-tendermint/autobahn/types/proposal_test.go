package types

import (
	"fmt"
	"testing"
	"time"

	"github.com/sei-protocol/sei-chain/sei-tendermint/libs/utils"
	"github.com/sei-protocol/sei-chain/sei-tendermint/libs/utils/require"
)

// genFreshEpoch returns an epoch whose first road, first block, and epoch index
// are randomized independently to prevent tests from silently passing on
// zero-value defaults or coupling the two offsets.
func genFreshEpoch(rng utils.Rng, committee *Committee) *Epoch {
	first := RoadHeight(rng.Uint64()%1000000) + 1
	return NewEpoch(GenEpochIndex(rng), first, committee, DefaultEpochParams())
}

// leaderKey returns the secret key for the leader of the given view.
func leaderKey(committee *Committee, keys []SecretKey, view View) SecretKey {
	leader := committee.Leader(view)
	for _, k := range keys {
		if k.Public() == leader {
			return k
		}
	}
	panic("leader not in keys")
}

// makeLaneQC produces a block on the given lane and forms a LaneQC from committee votes.
// Returns the LaneQC and the block header it certifies.
func makeLaneQC(
	rng utils.Rng,
	epoch *Epoch,
	keys []SecretKey,
	lane LaneID,
	height LaneHeight,
	parent LaneBlockHeaderHash,
) *LaneQC {
	committee := epoch.Committee()
	v := NewLaneVote(epoch.EpochIndex(), NewLaneBlock(TestChainID, lane, height, parent, GenPayload(rng)).Header())
	var votes []*Signed[*LaneVote]
	for _, k := range TestKeysWithWeight(committee, keys, committee.LaneQuorum()) {
		votes = append(votes, k.Sign(v))
	}
	return NewLaneQC(votes)
}

// makeCommitQCFromProposal creates a CommitQC for a FullProposal, signed by all keys.
func makeCommitQCFromProposal(keys []SecretKey, fp *FullProposal) *CommitQC {
	vote := NewCommitVote(BuildPrepareQC(keys, fp.Proposal().Msg()))
	var votes []*Signed[*CommitVote]
	for _, k := range keys {
		votes = append(votes, k.Sign(vote))
	}
	return NewCommitQC(votes)
}

func TestViewSpecGenesisRoadOrigin(t *testing.T) {
	rng := utils.TestRng()
	committee, _ := GenCommittee(rng, 4)
	ep := NewEpoch(0, 7, committee, DefaultEpochParams())
	vs := ViewSpec{ConsensusSpec: ConsensusSpec{Epoch: ep}}

	require.Equal(t, RoadHeight(7), vs.Height())
}

func TestProposalVerifyAcceptsEmptyTipcut(t *testing.T) {
	rng := utils.TestRng()
	committee, keys := GenCommittee(rng, 4)
	ep := genFreshEpoch(rng, committee)
	vs := ViewSpec{ConsensusSpec: ConsensusSpec{Epoch: ep}}

	empty := &Proposal{viewNumber: vs.View().Number, header: newRoadBlockHeader(TestChainID, vs.View().EpochIndex, vs.View().Height, vs.ParentHeader().Map((*RoadBlockHeader).Hash), time.Now(), nil)}
	require.Equal(t, uint64(0), empty.Header().NumBlocks())
	require.NoError(t, empty.Header().Verify(ep))

	proposal, err := NewProposal(TestChainID, leaderKey(committee, keys, vs.View()), vs, vs.NextTimestamp(), nil)
	require.NoError(t, err)
	require.NoError(t, proposal.Verify(TestChainID, vs))
	qc := NewFullCommitQC(makeCommitQCFromProposal(keys, proposal), nil)
	require.NoError(t, qc.Verify(TestChainID, ep, vs.CommitQC))
	require.NoError(t, FullCommitQCConv.Test(qc))
	block := NewRoadBlock(qc, nil)
	require.Equal(t, qc.Height(), block.Header().Height())
	require.Equal(t, proposal.Header().Timestamp(), block.Header().Timestamp())
	require.Empty(t, block.LaneBlocks())
	require.Empty(t, block.Txs())
}

// oneLaneQCMap builds a single LaneQC advancing the first lane.
func oneLaneQCMap(rng utils.Rng, committee *Committee, keys []SecretKey, vs ViewSpec) map[LaneID]*LaneQC {
	lane := committee.Lanes().At(0)
	n := LaneRangeOpt(vs.CommitQC, lane).Next()
	return map[LaneID]*LaneQC{lane: makeLaneQC(rng, vs.Epoch, keys, lane, n, LaneBlockHeaderHash{})}
}

func TestProposalVerifyFreshWithBlocks(t *testing.T) {
	rng := utils.TestRng()
	committee, keys := GenCommittee(rng, 4)
	ep := genFreshEpoch(rng, committee)
	vs := ViewSpec{ConsensusSpec: ConsensusSpec{Epoch: ep}}
	proposerKey := leaderKey(committee, keys, vs.View())

	// Produce a LaneQC for the proposer's lane.
	lane := committee.Lane(proposerKey.Public()).OrPanic("missing lane")
	laneQC := makeLaneQC(rng, ep, keys, lane, 0, GenLaneBlockHeaderHash(rng))

	fp := utils.OrPanic1(NewProposal(TestChainID, proposerKey, vs, vs.NextTimestamp(),
		map[LaneID]*LaneQC{lane: laneQC}))
	require.NoError(t, fp.Verify(TestChainID, vs))
}

func TestNewProposalRejectsLaneRangeLongerThanEpochOverload(t *testing.T) {
	rng := utils.TestRng()
	committee, keys := GenCommittee(rng, 4)
	ep := genFreshEpoch(rng, committee)
	vs := ViewSpec{ConsensusSpec: ConsensusSpec{Epoch: ep}}
	proposerKey := leaderKey(committee, keys, vs.View())
	lane := committee.Lane(proposerKey.Public()).OrPanic("missing lane")

	laneQC := makeLaneQC(rng, ep, keys, lane, LaneHeight(ep.Params().LaneRangeCap()), GenLaneBlockHeaderHash(rng))
	_, err := NewProposal(
		TestChainID,
		proposerKey,
		vs,
		time.Now(),
		map[LaneID]*LaneQC{lane: laneQC},
	)
	require.Error(t, err)
}

func TestProposalTimestampStrictlyMonotone(t *testing.T) {
	rng := utils.TestRng()
	committee, keys := GenCommittee(rng, 4)
	ep := genFreshEpoch(rng, committee)
	vs0 := ViewSpec{ConsensusSpec: ConsensusSpec{Epoch: ep}}
	proposer0 := leaderKey(committee, keys, vs0.View())
	lane := committee.Lane(proposer0.Public()).OrPanic("missing lane")

	firstProposal := utils.OrPanic1(NewProposal(
		TestChainID,
		proposer0,
		vs0, time.Now(),
		map[LaneID]*LaneQC{
			lane: makeLaneQC(rng, ep, keys, lane, 2, GenLaneBlockHeaderHash(rng)),
		},
	))
	p0 := firstProposal.Proposal().Msg()
	require.Equal(t, ep.RoadRange().First, p0.Height())
	require.Equal(t, uint64(3), p0.Header().NumBlocks())

	commitQC0 := makeCommitQCFromProposal(keys, firstProposal)
	vs1 := ViewSpec{ConsensusSpec: ConsensusSpec{CommitQC: utils.Some(commitQC0), Epoch: ep}}
	proposer1 := leaderKey(committee, keys, vs1.View())

	secondProposal := utils.OrPanic1(NewProposal(
		TestChainID,
		proposer1,
		vs1, vs1.ClampTimestamp(time.Now()),
		map[LaneID]*LaneQC{
			lane: makeLaneQC(rng, ep, keys, lane, 3, GenLaneBlockHeaderHash(rng)),
		},
	))
	p1 := secondProposal.Proposal().Msg()
	require.Equal(t, p0.Height()+1, p1.Height())
	require.True(t, p0.Header().Timestamp().Before(p1.Header().Timestamp()), "consecutive RoadBlock timestamps must increase")
}

func TestProposalVerifyRejectsNonMonotoneTimestamp(t *testing.T) {
	t.Run("wrt genesis timestamp", func(t *testing.T) {
		rng := utils.TestRng()
		committee, keys := GenCommittee(rng, 4)
		genesisTimestamp := time.Now()
		ep := NewEpoch(GenEpochIndex(rng), 0, committee, DefaultEpochParams())
		vs := ViewSpec{ConsensusSpec: ConsensusSpec{Epoch: ep, GenesisTimestamp: genesisTimestamp}}
		k := leaderKey(committee, keys, vs.View())
		fp := utils.OrPanic1(NewProposal(TestChainID, k, vs, genesisTimestamp, oneLaneQCMap(rng, committee, keys, vs)))
		require.NoError(t, fp.Verify(TestChainID, vs))

		vsLater := vs
		vsLater.GenesisTimestamp = fp.Header().Timestamp().Add(time.Nanosecond)
		require.Error(t, fp.Verify(TestChainID, vsLater))
	})

	t.Run("wrt previous proposal", func(t *testing.T) {
		rng := utils.TestRng()
		committee, keys := GenCommittee(rng, 4)
		ep := genFreshEpoch(rng, committee)
		vs0 := ViewSpec{ConsensusSpec: ConsensusSpec{Epoch: ep}}
		proposer0 := leaderKey(committee, keys, vs0.View())
		lane := committee.Lane(proposer0.Public()).OrPanic("missing lane")
		lQC := makeLaneQC(rng, ep, keys, lane, 0, GenLaneBlockHeaderHash(rng))

		fp0a := utils.OrPanic1(NewProposal(
			TestChainID,
			proposer0,
			vs0, time.Now(),
			map[LaneID]*LaneQC{lane: lQC},
		))
		fp0b := utils.OrPanic1(NewProposal(
			TestChainID,
			proposer0,
			vs0, fp0a.Header().NextTimestamp().Add(time.Hour),
			map[LaneID]*LaneQC{lane: lQC},
		))

		vs1a := ViewSpec{ConsensusSpec: ConsensusSpec{CommitQC: utils.Some(makeCommitQCFromProposal(keys, fp0a)), Epoch: ep}}
		vs1b := ViewSpec{ConsensusSpec: ConsensusSpec{CommitQC: utils.Some(makeCommitQCFromProposal(keys, fp0b)), Epoch: ep}}
		proposer1 := leaderKey(committee, keys, vs1a.View())

		fp1a := utils.OrPanic1(NewProposal(
			TestChainID,
			proposer1,
			vs1a, fp0a.Header().NextTimestamp(),
			oneLaneQCMap(rng, committee, keys, vs1a),
		))

		require.NoError(t, fp1a.Verify(TestChainID, vs1a))
		require.Error(t, fp1a.Verify(TestChainID, vs1b))
	})
}

func viewSpecAtNumber(ep *Epoch, keys []SecretKey, n ViewNumber) ViewSpec {
	vs := ViewSpec{ConsensusSpec: ConsensusSpec{Epoch: ep}}
	if n == 0 {
		return vs
	}
	var votes []*FullTimeoutVote
	timedOut := View{Height: vs.Height(), Number: n - 1, EpochIndex: ep.EpochIndex()}
	for _, k := range keys {
		votes = append(votes, NewFullTimeoutVote(TestChainID, k, timedOut, utils.None[*PrepareQC]()))
	}
	vs.TimeoutQC = utils.Some(NewTimeoutQC(votes))
	return vs
}

func TestTimestampRange(t *testing.T) {
	rng := utils.TestRng()
	committee, keys := GenCommittee(rng, 4)
	ep := genFreshEpoch(rng, committee)
	viewTimeout := 500 * time.Millisecond
	params := ep.Params()
	paramsBuilder := params.ToBuilder()
	paramsBuilder.ViewTimeout = viewTimeout
	params = utils.OrPanic1(paramsBuilder.Build())
	ep = NewEpoch(ep.EpochIndex(), ep.RoadRange().First, committee, params)

	width := func(n ViewNumber) time.Duration {
		vs := viewSpecAtNumber(ep, keys, n)
		earliest, latest := vs.TimestampRange()
		return latest.Sub(earliest)
	}
	require.Equal(t, 1*viewTimeout, width(0))
	require.Equal(t, 2*viewTimeout, width(1))
	require.Equal(t, 6*viewTimeout, width(5))
	require.Equal(t, 7*viewTimeout, width(6))

	vs := viewSpecAtNumber(ep, keys, 0)
	leader := leaderKey(committee, keys, vs.View())
	earliest, latest := vs.TimestampRange()
	require.True(t, vs.ClampTimestamp(earliest.Add(-time.Hour)).Equal(earliest))
	ts := vs.ClampTimestamp(latest.Add(time.Hour))
	require.True(t, ts.Equal(latest))
	fp := utils.OrPanic1(NewProposal(TestChainID, leader, vs, ts, oneLaneQCMap(rng, committee, keys, vs)))
	require.True(t, fp.Header().Timestamp().Equal(ts))
	require.NoError(t, fp.Verify(TestChainID, vs))

	p := fp.Proposal().Msg()
	var ranges []*LaneRange
	for _, r := range p.header.laneRanges {
		ranges = append(ranges, r)
	}
	late := &FullProposal{
		proposal:  leader.Sign(&Proposal{viewNumber: p.View().Number, header: newRoadBlockHeader(TestChainID, p.View().EpochIndex, p.View().Height, p.header.parentHash, latest.Add(time.Nanosecond), ranges)}),
		laneQCs:   fp.laneQCs,
		timeoutQC: fp.timeoutQC,
	}
	require.Error(t, late.Verify(TestChainID, vs))
}

func TestProposalVerifyRejectsViewMismatch(t *testing.T) {
	rng := utils.TestRng()
	committee, keys := GenCommittee(rng, 4)
	ep := genFreshEpoch(rng, committee)

	// Build a valid proposal at genesis view (0, 0).
	vs0 := ViewSpec{ConsensusSpec: ConsensusSpec{Epoch: ep}}
	leader0 := leaderKey(committee, keys, vs0.View())
	fp := utils.OrPanic1(NewProposal(TestChainID, leader0, vs0, vs0.NextTimestamp(), oneLaneQCMap(rng, committee, keys, vs0)))
	require.NoError(t, fp.Verify(TestChainID, vs0))

	// Verify it against a different ViewSpec (view 1, 0).
	commitQC := makeCommitQCFromProposal(keys, fp)
	vs1 := ViewSpec{ConsensusSpec: ConsensusSpec{CommitQC: utils.Some(commitQC), Epoch: ep}}
	err := fp.Verify(TestChainID, vs1)
	require.Error(t, err)
}

func TestProposalVerifyRejectsForgedSignature(t *testing.T) {
	rng := utils.TestRng()
	committee, keys := GenCommittee(rng, 4)
	ep := genFreshEpoch(rng, committee)
	vs := ViewSpec{ConsensusSpec: ConsensusSpec{Epoch: ep}}
	proposerKey := leaderKey(committee, keys, vs.View())

	// Both timestamps sit inside the epoch's proposal timestamp range.
	fp1 := utils.OrPanic1(NewProposal(TestChainID, proposerKey, vs, vs.NextTimestamp(), oneLaneQCMap(rng, committee, keys, vs)))
	fp2 := utils.OrPanic1(NewProposal(TestChainID, proposerKey, vs, vs.NextTimestamp().Add(time.Millisecond), oneLaneQCMap(rng, committee, keys, vs)))

	// Graft fp1's signature onto fp2 (different content).
	fp2.proposal.sig = fp1.proposal.sig
	err := fp2.Verify(TestChainID, vs)
	require.Error(t, err)
}

func TestProposalVerifyRejectsWrongProposer(t *testing.T) {
	rng := utils.TestRng()
	committee, keys := GenCommittee(rng, 4)
	ep := genFreshEpoch(rng, committee)
	vs := ViewSpec{ConsensusSpec: ConsensusSpec{Epoch: ep}}
	correctLeader := leaderKey(committee, keys, vs.View())

	fp := utils.OrPanic1(NewProposal(TestChainID, correctLeader, vs, vs.NextTimestamp(), oneLaneQCMap(rng, committee, keys, vs)))

	// Re-sign the same proposal with a different (non-leader) key.
	var wrongKey SecretKey
	for _, k := range keys {
		if k.Public() != correctLeader.Public() {
			wrongKey = k
			break
		}
	}
	tamperedFP := &FullProposal{
		proposal:  wrongKey.Sign(fp.Proposal().Msg()),
		laneQCs:   fp.laneQCs,
		timeoutQC: fp.timeoutQC,
	}
	err := tamperedFP.Verify(TestChainID, vs)
	require.Error(t, err)
}

func TestProposalVerifyRejectsInconsistentTimeoutQC(t *testing.T) {
	rng := utils.TestRng()
	committee, keys := GenCommittee(rng, 4)
	ep := genFreshEpoch(rng, committee)
	vs := ViewSpec{ConsensusSpec: ConsensusSpec{Epoch: ep}} // no timeoutQC
	proposerKey := leaderKey(committee, keys, vs.View())

	fp := utils.OrPanic1(NewProposal(TestChainID, proposerKey, vs, vs.NextTimestamp(), oneLaneQCMap(rng, committee, keys, vs)))

	// Attach a timeoutQC that the ViewSpec doesn't expect.
	var timeoutVotes []*FullTimeoutVote
	for _, k := range keys {
		timeoutVotes = append(timeoutVotes, NewFullTimeoutVote(TestChainID, k, View{Height: 0, Number: 0}, utils.None[*PrepareQC]()))
	}
	tQC := NewTimeoutQC(timeoutVotes)

	tamperedFP := &FullProposal{
		proposal:  fp.proposal,
		laneQCs:   fp.laneQCs,
		timeoutQC: utils.Some(tQC),
	}
	err := tamperedFP.Verify(TestChainID, vs)
	require.Error(t, err)
}

func TestProposalVerifyRejectsNonCommitteeLane(t *testing.T) {
	rng := utils.TestRng()
	committee, keys := GenCommittee(rng, 4)
	ep := genFreshEpoch(rng, committee)
	vs := ViewSpec{ConsensusSpec: ConsensusSpec{Epoch: ep}}
	proposerKey := leaderKey(committee, keys, vs.View())

	fp := utils.OrPanic1(NewProposal(TestChainID, proposerKey, vs, vs.NextTimestamp(), oneLaneQCMap(rng, committee, keys, vs)))

	// Keep the non-empty committee tipcut and add a non-committee lane.
	// LaneRange.Verify rejects X because it's not a committee lane.
	extraLane := LaneID{Validator: GenSecretKey(rng).Public(), Joined: GenEpochIndex(rng)}
	require.False(t, committee.HasLane(extraLane))

	origProposal := fp.Proposal().Msg()
	tamperedRanges := make([]*LaneRange, 0, len(origProposal.header.laneRanges)+1)
	for _, r := range origProposal.header.laneRanges {
		tamperedRanges = append(tamperedRanges, r)
	}
	tamperedRanges = append(tamperedRanges, NewLaneRange(extraLane, 0, utils.None[*LaneBlockHeader]()))

	tamperedProposal := &Proposal{viewNumber: origProposal.View().Number, header: newRoadBlockHeader(TestChainID, origProposal.View().EpochIndex, origProposal.View().Height, origProposal.header.parentHash, origProposal.header.timestamp, tamperedRanges)}
	maliciousFP := &FullProposal{
		proposal:  proposerKey.Sign(tamperedProposal),
		laneQCs:   fp.laneQCs,
		timeoutQC: fp.timeoutQC,
	}
	err := maliciousFP.Verify(TestChainID, vs)
	require.Error(t, err)
}

func TestProposalVerifyAcceptsImplicitLaneRange(t *testing.T) {
	rng := utils.TestRng()
	committee, keys := GenCommittee(rng, 4)
	ep := genFreshEpoch(rng, committee)
	vs := ViewSpec{ConsensusSpec: ConsensusSpec{Epoch: ep}}
	proposerKey := leaderKey(committee, keys, vs.View())

	fp := utils.OrPanic1(NewProposal(TestChainID, proposerKey, vs, vs.NextTimestamp(), oneLaneQCMap(rng, committee, keys, vs)))

	// Drop one empty lane — the omitted lane gets an implicit [0, 0) range,
	// which matches the expected first=0 at genesis. Keep the non-empty range
	// (and its LaneQC) so the tipcut is non-empty.
	origP := fp.Proposal().Msg()
	var keptRanges []*LaneRange
	droppedEmpty := false
	for _, r := range origP.header.laneRanges {
		if !droppedEmpty && r.Len() == 0 {
			droppedEmpty = true
			continue
		}
		keptRanges = append(keptRanges, r)
	}
	require.True(t, droppedEmpty)

	shortProposal := &Proposal{viewNumber: origP.View().Number, header: newRoadBlockHeader(TestChainID, origP.View().EpochIndex, origP.View().Height, origP.header.parentHash, origP.header.timestamp, keptRanges)}
	shortFP := &FullProposal{
		proposal: proposerKey.Sign(shortProposal),
		laneQCs:  fp.laneQCs,
	}
	require.NoError(t, shortFP.Verify(TestChainID, vs))
}

func TestProposalVerifyAcceptsNonContiguousImplicitRanges(t *testing.T) {
	rng := utils.TestRng()
	committee, keys := GenCommittee(rng, 4)
	ep := genFreshEpoch(rng, committee)
	vs := ViewSpec{ConsensusSpec: ConsensusSpec{Epoch: ep}}
	proposerKey := leaderKey(committee, keys, vs.View())

	fp := utils.OrPanic1(NewProposal(TestChainID, proposerKey, vs, vs.NextTimestamp(), oneLaneQCMap(rng, committee, keys, vs)))

	// Drop every other empty lane (keep the non-empty range and its LaneQC).
	origP := fp.Proposal().Msg()
	var keptRanges []*LaneRange
	emptyIdx := 0
	for _, r := range origP.header.laneRanges {
		if r.Len() == 0 {
			if emptyIdx%2 == 0 {
				emptyIdx++
				continue
			}
			emptyIdx++
		}
		keptRanges = append(keptRanges, r)
	}

	shortProposal := &Proposal{viewNumber: origP.View().Number, header: newRoadBlockHeader(TestChainID, origP.View().EpochIndex, origP.View().Height, origP.header.parentHash, origP.header.timestamp, keptRanges)}
	shortFP := &FullProposal{
		proposal: proposerKey.Sign(shortProposal),
		laneQCs:  fp.laneQCs,
	}
	require.NoError(t, shortFP.Verify(TestChainID, vs))
}

func TestProposalVerifyRejectsLaneRangeFirstMismatch(t *testing.T) {
	rng := utils.TestRng()
	committee, keys := GenCommittee(rng, 4)
	ep := genFreshEpoch(rng, committee)
	vs := ViewSpec{ConsensusSpec: ConsensusSpec{Epoch: ep}}
	proposerKey := leaderKey(committee, keys, vs.View())

	fp := utils.OrPanic1(NewProposal(TestChainID, proposerKey, vs, vs.NextTimestamp(), oneLaneQCMap(rng, committee, keys, vs)))

	// Tamper the non-empty lane's First (genesis expects 0) while keeping a
	// non-empty range and a matching LaneQC so Verify reaches the first-mismatch check.
	origP := fp.Proposal().Msg()
	var target LaneID
	for _, r := range origP.header.laneRanges {
		if r.Len() > 0 {
			target = r.Lane()
			break
		}
	}
	require.NotEqual(t, LaneID{}, target)
	badQC := makeLaneQC(rng, ep, keys, target, 5, GenLaneBlockHeaderHash(rng))
	var tamperedRanges []*LaneRange
	for _, r := range origP.header.laneRanges {
		if r.Lane() == target {
			tamperedRanges = append(tamperedRanges, NewLaneRange(target, 5, utils.Some(badQC.Header())))
		} else {
			tamperedRanges = append(tamperedRanges, r)
		}
	}
	tamperedProposal := &Proposal{viewNumber: origP.View().Number, header: newRoadBlockHeader(TestChainID, origP.View().EpochIndex, origP.View().Height, origP.header.parentHash, origP.header.timestamp, tamperedRanges)}
	tamperedFP := &FullProposal{
		proposal: proposerKey.Sign(tamperedProposal),
		laneQCs:  map[LaneID]*LaneQC{target: badQC},
	}
	require.ErrorIs(t, tamperedFP.Verify(TestChainID, vs), ErrParentMismatch)
}

func TestProposalVerifyRejectsMissingLaneQC(t *testing.T) {
	rng := utils.TestRng()
	committee, keys := GenCommittee(rng, 4)
	ep := genFreshEpoch(rng, committee)
	vs := ViewSpec{ConsensusSpec: ConsensusSpec{Epoch: ep}}
	proposerKey := leaderKey(committee, keys, vs.View())

	lane := committee.Lane(keys[0].Public()).OrPanic("missing lane")
	laneQC := makeLaneQC(rng, ep, keys, lane, 0, GenLaneBlockHeaderHash(rng))

	// Build a valid proposal with a block, then strip the laneQC.
	fp := utils.OrPanic1(NewProposal(TestChainID, proposerKey, vs, vs.NextTimestamp(),
		map[LaneID]*LaneQC{lane: laneQC}))

	tamperedFP := &FullProposal{
		proposal: fp.proposal,
		laneQCs:  map[LaneID]*LaneQC{},
	}
	err := tamperedFP.Verify(TestChainID, vs)
	require.Error(t, err)
}

func TestProposalVerifyRejectsLaneQCHeightMismatch(t *testing.T) {
	rng := utils.TestRng()
	committee, keys := GenCommittee(rng, 4)
	ep := genFreshEpoch(rng, committee)
	vs := ViewSpec{ConsensusSpec: ConsensusSpec{Epoch: ep}}
	proposerKey := leaderKey(committee, keys, vs.View())

	lane := committee.Lane(keys[0].Public()).OrPanic("missing lane")

	// Build a valid proposal with a QC certifying block 1 (range [0, 2)).
	goodQC := makeLaneQC(rng, ep, keys, lane, 1, GenLaneBlockHeaderHash(rng))
	fp := utils.OrPanic1(NewProposal(TestChainID, proposerKey, vs, vs.NextTimestamp(),
		map[LaneID]*LaneQC{lane: goodQC}))

	// Swap in a QC certifying block 0 — range expects block 1.
	wrongQC := makeLaneQC(rng, ep, keys, lane, 0, GenLaneBlockHeaderHash(rng))
	tamperedFP := &FullProposal{
		proposal: fp.proposal,
		laneQCs:  map[LaneID]*LaneQC{lane: wrongQC},
	}
	err := tamperedFP.Verify(TestChainID, vs)
	require.Error(t, err)
}

func TestProposalVerifyRejectsInvalidLaneQCSignature(t *testing.T) {
	rng := utils.TestRng()
	committee, keys := GenCommittee(rng, 4)
	ep := genFreshEpoch(rng, committee)
	vs := ViewSpec{ConsensusSpec: ConsensusSpec{Epoch: ep}}
	proposerKey := leaderKey(committee, keys, vs.View())

	lane := committee.Lane(keys[0].Public()).OrPanic("missing lane")
	block := NewLaneBlock(TestChainID, lane, 0, GenLaneBlockHeaderHash(rng), GenPayload(rng))
	header := block.Header()

	// Build a LaneQC signed by NON-committee keys.
	otherKeys := make([]SecretKey, len(TestKeysWithWeight(committee, keys, committee.LaneQuorum())))
	for i := range otherKeys {
		otherKeys[i] = GenSecretKey(rng)
	}
	var badVotes []*Signed[*LaneVote]
	for _, k := range otherKeys {
		badVotes = append(badVotes, k.Sign(NewLaneVote(ep.EpochIndex(), header)))
	}
	badLaneQC := NewLaneQC(badVotes)

	fp := utils.OrPanic1(NewProposal(TestChainID, proposerKey, vs, vs.NextTimestamp(),
		map[LaneID]*LaneQC{lane: badLaneQC}))

	err := fp.Verify(TestChainID, vs)
	require.Error(t, err)
}

func TestProposalConvDecode_RejectsDuplicateLaneRanges(t *testing.T) {
	rng := utils.TestRng()
	encoded := ProposalConv.Encode(GenProposal(rng))
	_, err := ProposalConv.Decode(encoded)
	require.NoError(t, err)
	// Add a duplicate lane range. Now decoding should fail.
	require.NotEqual(t, 0, len(encoded.Header.LaneRanges))
	encoded.Header.LaneRanges = append(encoded.Header.LaneRanges, encoded.Header.LaneRanges[0])
	_, err = ProposalConv.Decode(encoded)
	require.Error(t, err)
}

func TestProposalVerifyRejectsLaneRangeLongerThanEpochOverload(t *testing.T) {
	rng := utils.TestRng()
	committee, keys := GenCommittee(rng, 4)
	ep := genFreshEpoch(rng, committee)
	view := View{Height: ep.RoadRange().First, EpochIndex: ep.EpochIndex()}
	lane := committee.Lane(leaderKey(committee, keys, view).Public()).OrPanic("missing lane")
	// Bypass NewProposal's check by constructing the proposal directly.
	oversized := &Proposal{viewNumber: view.Number, header: newRoadBlockHeader(TestChainID, view.EpochIndex, view.Height, utils.None[RoadBlockHeaderHash](), time.Now(), []*LaneRange{NewLaneRange(lane, 0, utils.Some(NewLaneBlock(TestChainID, lane, LaneHeight(ep.Params().LaneRangeCap()), GenLaneBlockHeaderHash(rng), GenPayload(rng)).Header()))})}
	require.Error(t, oversized.Header().Verify(ep))
}

func TestProposalVerifyRejectsLaneQCHeaderHashMismatch(t *testing.T) {
	rng := utils.TestRng()
	committee, keys := GenCommittee(rng, 4)
	ep := genFreshEpoch(rng, committee)
	vs := ViewSpec{ConsensusSpec: ConsensusSpec{Epoch: ep}}
	proposerKey := leaderKey(committee, keys, vs.View())

	lane := committee.Lane(proposerKey.Public()).OrPanic("missing lane")

	// Build a valid proposal with a QC for block 0.
	realQC := makeLaneQC(rng, ep, keys, lane, 0, GenLaneBlockHeaderHash(rng))
	fp := utils.OrPanic1(NewProposal(TestChainID, proposerKey, vs, vs.NextTimestamp(),
		map[LaneID]*LaneQC{lane: realQC}))

	// Swap in a different QC for block 0 (different payload → different hash).
	differentQC := makeLaneQC(rng, ep, keys, lane, 0, GenLaneBlockHeaderHash(rng))
	require.NotEqual(t, realQC.Header().Hash(), differentQC.Header().Hash())

	tamperedFP := &FullProposal{
		proposal: fp.proposal,
		laneQCs:  map[LaneID]*LaneQC{lane: differentQC},
	}
	err := tamperedFP.Verify(TestChainID, vs)
	require.Error(t, err)
}

func TestProposalVerifyValidReproposal(t *testing.T) {
	rng := utils.TestRng()
	committee, keys := GenCommittee(rng, 4)
	// Build a proposal at the first road with one lane block.
	ep := genFreshEpoch(rng, committee)
	vs0 := ViewSpec{ConsensusSpec: ConsensusSpec{Epoch: ep}}
	leader0 := leaderKey(committee, keys, vs0.View())
	lane := committee.Lane(committee.Leader(vs0.View())).OrPanic("missing lane")
	laneQC0 := makeLaneQC(rng, ep, keys, lane, 0, GenLaneBlockHeaderHash(rng))
	fp0 := utils.OrPanic1(NewProposal(TestChainID, leader0, vs0, vs0.NextTimestamp(),
		map[LaneID]*LaneQC{lane: laneQC0}))

	// Build a PrepareQC for the proposal at (0, 0).
	var prepareVotes []*Signed[*PrepareVote]
	for _, k := range keys {
		prepareVotes = append(prepareVotes, k.Sign(NewPrepareVote(fp0.Proposal().Msg())))
	}
	prepareQC := NewPrepareQC(prepareVotes)

	// Timeout at view (0, 0) with the PrepareQC → forces reproposal at (0, 1).
	var timeoutVotes []*FullTimeoutVote
	for _, k := range keys {
		timeoutVotes = append(timeoutVotes, NewFullTimeoutVote(TestChainID, k, View{Height: ep.RoadRange().First, Number: 0, EpochIndex: ep.EpochIndex()}, utils.Some(prepareQC)))
	}
	timeoutQC := NewTimeoutQC(timeoutVotes)

	vs1 := ViewSpec{ConsensusSpec: ConsensusSpec{Epoch: ep}, TimeoutQC: utils.Some(timeoutQC)}
	require.Equal(t, View{Height: ep.RoadRange().First, Number: 1, EpochIndex: ep.EpochIndex()}, vs1.View())

	leader1 := leaderKey(committee, keys, vs1.View())
	reproposal := utils.OrPanic1(NewProposal(TestChainID, leader1, vs1, time.Now(), oneLaneQCMap(rng, committee, keys, vs1)))

	// Reproposal keeps the locked proposal's timestamp and road height.
	require.Equal(t, fp0.Proposal().Msg().Height(), reproposal.Proposal().Msg().Height())
	require.True(t, fp0.Header().Timestamp().Equal(reproposal.Header().Timestamp()))
	require.NoError(t, reproposal.Verify(TestChainID, vs1))
}

func TestProposalVerifyRejectsReproposalWithUnnecessaryData(t *testing.T) {
	rng := utils.TestRng()
	committee, keys := GenCommittee(rng, 4)
	ep := genFreshEpoch(rng, committee)

	// Build a PrepareQC at (0, 0).
	vs0 := ViewSpec{ConsensusSpec: ConsensusSpec{Epoch: ep}}
	leader0 := leaderKey(committee, keys, vs0.View())
	fp0 := utils.OrPanic1(NewProposal(TestChainID, leader0, vs0, vs0.NextTimestamp(), oneLaneQCMap(rng, committee, keys, vs0)))

	var prepareVotes []*Signed[*PrepareVote]
	for _, k := range keys {
		prepareVotes = append(prepareVotes, k.Sign(NewPrepareVote(fp0.Proposal().Msg())))
	}
	prepareQC := NewPrepareQC(prepareVotes)

	var timeoutVotes []*FullTimeoutVote
	for _, k := range keys {
		timeoutVotes = append(timeoutVotes, NewFullTimeoutVote(TestChainID, k, View{Height: ep.RoadRange().First, Number: 0, EpochIndex: ep.EpochIndex()}, utils.Some(prepareQC)))
	}
	timeoutQC := NewTimeoutQC(timeoutVotes)

	vs1 := ViewSpec{ConsensusSpec: ConsensusSpec{Epoch: ep}, TimeoutQC: utils.Some(timeoutQC)}
	leader1 := leaderKey(committee, keys, vs1.View())

	// Create a valid reproposal, then tamper it with unnecessary laneQCs.
	reproposal := utils.OrPanic1(NewProposal(TestChainID, leader1, vs1, time.Now(), oneLaneQCMap(rng, committee, keys, vs1)))

	lane := committee.Lane(keys[0].Public()).OrPanic("missing lane")
	laneQC := makeLaneQC(rng, ep, keys, lane, 0, GenLaneBlockHeaderHash(rng))
	tamperedFP := &FullProposal{
		proposal:  reproposal.proposal,
		laneQCs:   map[LaneID]*LaneQC{lane: laneQC},
		timeoutQC: reproposal.timeoutQC,
	}
	err := tamperedFP.Verify(TestChainID, vs1)
	require.Error(t, err)
}

func TestProposalVerifyRejectsReproposalHashMismatch(t *testing.T) {
	rng := utils.TestRng()
	committee, keys := GenCommittee(rng, 4)
	ep := genFreshEpoch(rng, committee)

	// Build a PrepareQC at (0, 0).
	vs0 := ViewSpec{ConsensusSpec: ConsensusSpec{Epoch: ep}}
	leader0 := leaderKey(committee, keys, vs0.View())
	fp0 := utils.OrPanic1(NewProposal(TestChainID, leader0, vs0, vs0.NextTimestamp(), oneLaneQCMap(rng, committee, keys, vs0)))

	var prepareVotes []*Signed[*PrepareVote]
	for _, k := range keys {
		prepareVotes = append(prepareVotes, k.Sign(NewPrepareVote(fp0.Proposal().Msg())))
	}
	prepareQC := NewPrepareQC(prepareVotes)

	var timeoutVotes []*FullTimeoutVote
	for _, k := range keys {
		timeoutVotes = append(timeoutVotes, NewFullTimeoutVote(TestChainID, k, View{Height: ep.RoadRange().First, Number: 0, EpochIndex: ep.EpochIndex()}, utils.Some(prepareQC)))
	}
	timeoutQC := NewTimeoutQC(timeoutVotes)

	vs1 := ViewSpec{ConsensusSpec: ConsensusSpec{Epoch: ep}, TimeoutQC: utils.Some(timeoutQC)}
	leader1 := leaderKey(committee, keys, vs1.View())

	// Build the valid reproposal, then tamper its timestamp to get a different hash.
	reproposal := utils.OrPanic1(NewProposal(TestChainID, leader1, vs1, time.Now(), oneLaneQCMap(rng, committee, keys, vs1)))

	origP := reproposal.Proposal().Msg()
	var ranges []*LaneRange
	for _, r := range origP.header.laneRanges {
		ranges = append(ranges, r)
	}
	wrongP := &Proposal{viewNumber: origP.View().Number, header: newRoadBlockHeader(TestChainID, origP.View().EpochIndex, origP.View().Height, origP.header.parentHash, origP.header.timestamp.Add(time.Millisecond), ranges)}
	wrongFP := &FullProposal{
		proposal:  leader1.Sign(wrongP),
		timeoutQC: reproposal.timeoutQC,
	}
	err := wrongFP.Verify(TestChainID, vs1)
	require.Error(t, err)
}

func TestProposalVerifyRejectsInvalidTimeoutQCSignature(t *testing.T) {
	rng := utils.TestRng()
	committee, keys := GenCommittee(rng, 4)
	ep := genFreshEpoch(rng, committee)

	// Build a TimeoutQC signed by NON-committee keys.
	otherKeys := make([]SecretKey, len(keys))
	for i := range otherKeys {
		otherKeys[i] = GenSecretKey(rng)
	}
	var timeoutVotes []*FullTimeoutVote
	for _, k := range otherKeys {
		timeoutVotes = append(timeoutVotes, NewFullTimeoutVote(TestChainID, k, View{Height: 0, Number: 0}, utils.None[*PrepareQC]()))
	}
	badTimeoutQC := NewTimeoutQC(timeoutVotes)

	vs := ViewSpec{ConsensusSpec: ConsensusSpec{Epoch: ep}, TimeoutQC: utils.Some(badTimeoutQC)}
	leader := leaderKey(committee, keys, vs.View())

	fp := utils.OrPanic1(NewProposal(TestChainID, leader, vs, vs.NextTimestamp(), oneLaneQCMap(rng, committee, keys, vs)))

	err := fp.Verify(TestChainID, vs)
	require.Error(t, err)
}

func TestViewSpecViewStampsEpochIndex(t *testing.T) {
	rng := utils.TestRng()
	committee, keys := GenCommittee(rng, 4)
	epochIdx := EpochIndex(7)
	ep := NewEpoch(epochIdx, 0, committee, DefaultEpochParams())

	// Without TimeoutQC: epoch index must come from vs.Epoch.
	vs0 := ViewSpec{ConsensusSpec: ConsensusSpec{Epoch: ep}}
	if got := vs0.View().EpochIndex; got != epochIdx {
		t.Fatalf("no-TimeoutQC path: EpochIndex = %d, want %d", got, epochIdx)
	}

	// With TimeoutQC: epoch index must still come from vs.Epoch, not the QC's stored value.
	tqc := NewTimeoutQC([]*FullTimeoutVote{
		NewFullTimeoutVote(TestChainID, keys[0], View{EpochIndex: 0}, utils.None[*PrepareQC]()),
	})
	vs1 := ViewSpec{ConsensusSpec: ConsensusSpec{Epoch: ep}, TimeoutQC: utils.Some(tqc)}
	if got := vs1.View().EpochIndex; got != epochIdx {
		t.Fatalf("TimeoutQC path: EpochIndex = %d, want %d", got, epochIdx)
	}
}

func TestViewLess(t *testing.T) {
	cases := []struct {
		a, b View
		want bool
	}{
		{View{EpochIndex: 0, Height: 0, Number: 0}, View{EpochIndex: 1, Height: 0, Number: 0}, true},
		{View{EpochIndex: 1, Height: 0, Number: 0}, View{EpochIndex: 0, Height: 0, Number: 0}, false},
		{View{EpochIndex: 0, Height: 0, Number: 0}, View{EpochIndex: 0, Height: 1, Number: 0}, true},
		{View{EpochIndex: 0, Height: 1, Number: 0}, View{EpochIndex: 0, Height: 0, Number: 0}, false},
		{View{EpochIndex: 0, Height: 0, Number: 0}, View{EpochIndex: 0, Height: 0, Number: 1}, true},
		{View{EpochIndex: 0, Height: 0, Number: 1}, View{EpochIndex: 0, Height: 0, Number: 0}, false},
		{View{EpochIndex: 0, Height: 0, Number: 0}, View{EpochIndex: 0, Height: 0, Number: 0}, false},
	}
	for _, c := range cases {
		if got := c.a.Less(c.b); got != c.want {
			t.Errorf("%v.Less(%v) = %v, want %v", c.a, c.b, got, c.want)
		}
	}
}

func TestProposalNamesThePreviousRoadAsParent(t *testing.T) {
	rng := utils.TestRng()
	committee, keys := GenCommittee(rng, 4)
	ep := genFreshEpoch(rng, committee)

	vs0 := ViewSpec{ConsensusSpec: ConsensusSpec{Epoch: ep}}
	first := utils.OrPanic1(NewProposal(TestChainID, leaderKey(committee, keys, vs0.View()), vs0, vs0.NextTimestamp(), oneLaneQCMap(rng, committee, keys, vs0)))
	require.False(t, first.Header().ParentHash().IsPresent())
	require.NoError(t, first.Verify(TestChainID, vs0))

	qc := BuildCommitQC(ep, keys, utils.None[*CommitQC](), nil)
	vs1 := ViewSpec{ConsensusSpec: ConsensusSpec{CommitQC: utils.Some(qc), Epoch: ep}}
	second := utils.OrPanic1(NewProposal(TestChainID, leaderKey(committee, keys, vs1.View()), vs1, vs1.NextTimestamp(), oneLaneQCMap(rng, committee, keys, vs1)))
	require.Equal(t, utils.Some(qc.Header().Hash()), second.Header().ParentHash())
	require.NoError(t, second.Verify(TestChainID, vs1))
}

func TestProposalVerifyRejectsAWrongParent(t *testing.T) {
	rng := utils.TestRng()
	committee, keys := GenCommittee(rng, 4)
	ep := genFreshEpoch(rng, committee)
	qc := BuildCommitQC(ep, keys, utils.None[*CommitQC](), nil)
	vs := ViewSpec{ConsensusSpec: ConsensusSpec{CommitQC: utils.Some(qc), Epoch: ep}}
	leader := leaderKey(committee, keys, vs.View())
	fp := utils.OrPanic1(NewProposal(TestChainID, leader, vs, vs.NextTimestamp(), oneLaneQCMap(rng, committee, keys, vs)))
	p := fp.Proposal().Msg()
	var ranges []*LaneRange
	for _, r := range p.header.laneRanges {
		ranges = append(ranges, r)
	}
	for _, parentHash := range []utils.Option[RoadBlockHeaderHash]{
		utils.None[RoadBlockHeaderHash](),
		utils.Some(GenRoadBlockHeaderHash(rng)),
	} {
		header := newRoadBlockHeader(TestChainID, p.View().EpochIndex, p.View().Height, parentHash, p.header.timestamp, ranges)
		bad := &FullProposal{
			proposal:  leader.Sign(&Proposal{viewNumber: p.View().Number, header: header}),
			laneQCs:   fp.laneQCs,
			timeoutQC: fp.timeoutQC,
		}
		require.ErrorIs(t, bad.Verify(TestChainID, vs), ErrParentMismatch)
	}
}

// A proposal for the first road block of the chain names no parent, so one that names a parent is rejected.
func TestProposalVerifyRejectsAParentOnTheFirstRoadBlock(t *testing.T) {
	rng := utils.TestRng()
	committee, keys := GenCommittee(rng, 4)
	ep := genFreshEpoch(rng, committee)
	genesisTimestamp := utils.GenTimestamp(rng)
	vs := ViewSpec{ConsensusSpec: ConsensusSpec{Epoch: ep, GenesisTimestamp: genesisTimestamp}}
	leader := leaderKey(committee, keys, vs.View())
	honest := utils.OrPanic1(NewProposal(TestChainID, leader, vs, vs.NextTimestamp(), oneLaneQCMap(rng, committee, keys, vs)))
	require.NoError(t, honest.Verify(TestChainID, vs))
	// A proposal for the same view, built on a CommitQC of the road before the first one.
	parentEpoch := NewEpoch(ep.EpochIndex(), ep.RoadRange().First-1, committee, ep.Params())
	forgedParent := BuildCommitQC(parentEpoch, keys, utils.None[*CommitQC](), nil)
	forgedVS := ViewSpec{ConsensusSpec: ConsensusSpec{CommitQC: utils.Some(forgedParent), Epoch: ep, GenesisTimestamp: genesisTimestamp}}
	bad := utils.OrPanic1(NewProposal(TestChainID, leader, forgedVS, vs.NextTimestamp(), oneLaneQCMap(rng, committee, keys, forgedVS)))
	require.True(t, bad.Header().ParentHash().IsPresent())

	require.ErrorIs(t, bad.Verify(TestChainID, vs), ErrParentMismatch)
}

// A TimeoutQC whose highest PrepareQC locks a header with the wrong parent would make the next leader
// repropose that header, so TimeoutQC.Verify rejects it.
func TestTimeoutQCVerifyRejectsALockedHeaderWithAWrongParent(t *testing.T) {
	rng := utils.TestRng()
	committee, keys := GenCommittee(rng, 4)
	ep := genFreshEpoch(rng, committee)
	prev := BuildCommitQC(ep, keys, utils.None[*CommitQC](), nil)
	view := View{Height: prev.Height() + 1, Number: 0, EpochIndex: ep.EpochIndex()}
	timeoutQC := func(parentHash utils.Option[RoadBlockHeaderHash]) *TimeoutQC {
		locked := ProposalWithParentHash(ep, view, utils.Some(prev), parentHash)
		prepareQC := BuildPrepareQC(keys, locked)
		var votes []*FullTimeoutVote
		for _, k := range keys {
			votes = append(votes, NewFullTimeoutVote(TestChainID, k, view, utils.Some(prepareQC)))
		}
		return NewTimeoutQC(votes)
	}
	require.NoError(t, timeoutQC(utils.Some(prev.Header().Hash())).Verify(TestChainID, ep, utils.Some(prev)))
	require.ErrorIs(t, timeoutQC(utils.Some(GenRoadBlockHeaderHash(rng))).Verify(TestChainID, ep, utils.Some(prev)), ErrParentMismatch)
}

// A TimeoutQC for the first road block of the chain cannot lock a header that names a parent.
func TestTimeoutQCVerifyRejectsALockedParentOnTheFirstRoadBlock(t *testing.T) {
	rng := utils.TestRng()
	committee, keys := GenCommittee(rng, 4)
	ep := genFreshEpoch(rng, committee)
	view := View{Height: ep.RoadRange().First, Number: 0, EpochIndex: ep.EpochIndex()}
	timeoutQC := func(parentHash utils.Option[RoadBlockHeaderHash]) *TimeoutQC {
		locked := &Proposal{viewNumber: view.Number, header: newRoadBlockHeader(TestChainID, view.EpochIndex, view.Height, parentHash, utils.GenTimestamp(rng), nil)}
		prepareQC := BuildPrepareQC(keys, locked)
		var votes []*FullTimeoutVote
		for _, k := range keys {
			votes = append(votes, NewFullTimeoutVote(TestChainID, k, view, utils.Some(prepareQC)))
		}
		return NewTimeoutQC(votes)
	}
	none := utils.None[*CommitQC]()
	require.NoError(t, timeoutQC(utils.None[RoadBlockHeaderHash]()).Verify(TestChainID, ep, none))
	require.ErrorIs(t, timeoutQC(utils.Some(GenRoadBlockHeaderHash(rng))).Verify(TestChainID, ep, none), ErrParentMismatch)
}

func TestProposalUsesEpochLaneRangeCap(t *testing.T) {
	for _, overload := range []uint64{2, 17} {
		t.Run(fmt.Sprint(overload), func(t *testing.T) {
			rng := utils.TestRng()
			committee, keys := GenCommittee(rng, 3)
			params := DefaultEpochParams()
			paramsBuilder := params.ToBuilder()
			paramsBuilder.LaneRangeCap = overload
			params = utils.OrPanic1(paramsBuilder.Build())
			ep := NewEpoch(0, 0, committee, params)
			vs := ViewSpec{ConsensusSpec: ConsensusSpec{Epoch: ep}}
			key := leaderKey(committee, keys, vs.View())
			lane := committee.Lane(key.Public()).OrPanic("lane")
			qc := makeLaneQC(rng, ep, keys, lane, LaneHeight(overload-1), GenLaneBlockHeaderHash(rng))
			proposal, err := NewProposal(TestChainID, key, vs, vs.NextTimestamp(), map[LaneID]*LaneQC{lane: qc})
			require.NoError(t, err)
			require.NoError(t, proposal.Verify(TestChainID, vs))
			qc = makeLaneQC(rng, ep, keys, lane, LaneHeight(overload), GenLaneBlockHeaderHash(rng))
			_, err = NewProposal(TestChainID, key, vs, vs.NextTimestamp(), map[LaneID]*LaneQC{lane: qc})
			require.Error(t, err)
		})
	}
}
