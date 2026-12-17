package consensus

import (
	"fmt"

	"github.com/sei-protocol/sei-chain/sei-tendermint/autobahn/types"
	"github.com/sei-protocol/sei-chain/sei-tendermint/internal/autobahn/consensus/metrics"
	"github.com/sei-protocol/sei-chain/sei-tendermint/libs/utils"
)

type spv = *types.Signed[*types.PrepareVote]
type scv = *types.Signed[*types.CommitVote]
type hpv = types.Hash[*types.PrepareVote]
type hcv = types.Hash[*types.CommitVote]

type prepareVotes = phaseVotes[spv, hpv, *types.PrepareQC]
type commitVotes = phaseVotes[scv, hcv, *types.CommitQC]
type timeoutVotes = phaseVotes[*types.FullTimeoutVote, types.View, *types.TimeoutQC]

// phaseVote holds a vote with its signer, view, and quorum bucket.
type phaseVote[V any, B comparable] struct {
	vote   V
	key    types.PublicKey
	view   types.View
	bucket B
}

// phaseVotesCfg configures verification, grouping, and QC formation for a consensus phase.
type phaseVotesCfg[V any, B comparable, QC any] struct {
	tracker *committeeTracker
	verify  func(V, *types.Epoch) error
	quorum  func(*types.Committee) uint64
	newQC   func([]V) QC
	// voteType is the votes_ingested{type} label.
	voteType metrics.VoteType
}

type voteSet[V any] struct {
	weight uint64
	votes  map[types.PublicKey]V
}

// phaseVotesInner holds the current epoch's votes and the latest QC view for a phase.
type phaseVotesInner[V any, B comparable] struct {
	epoch    types.EpochIndex
	byKey    map[types.PublicKey]phaseVote[V, B]
	byBucket map[B]*voteSet[V]
	qcView   utils.Option[types.View]
}

// phaseVotes holds the votes of one consensus phase and publishes the QC they form.
type phaseVotes[V any, B comparable, QC any] struct {
	phase phaseVotesCfg[V, B, QC]
	votes utils.Mutex[*phaseVotesInner[V, B]]
	qc    utils.AtomicSend[utils.Option[QC]]
}

func newPhaseVotes[V any, B comparable, QC any](phase phaseVotesCfg[V, B, QC]) *phaseVotes[V, B, QC] {
	return &phaseVotes[V, B, QC]{
		phase: phase,
		votes: utils.NewMutex(&phaseVotesInner[V, B]{
			byKey:    map[types.PublicKey]phaseVote[V, B]{},
			byBucket: map[B]*voteSet[V]{},
		}),
		qc: utils.NewAtomicSend(utils.None[QC]()),
	}
}

// Push verifies and counts a new vote for the supplied epoch.
// It ignores votes from earlier epochs and votes at or below the signer's last
// recorded view without verification. Votes from later epochs return an error.
func (p *phaseVotes[V, B, QC]) Push(epoch *types.Epoch, vote phaseVote[V, B]) error {
	if got, want := vote.view.EpochIndex, epoch.EpochIndex(); got != want {
		if got > want {
			return fmt.Errorf("vote epoch %d is ahead of consensus epoch %d", got, want)
		}
		return nil
	}
	for votes := range p.votes.Lock() {
		old := utils.MapAt(votes.byKey, vote.key)
		if !votes.isNew(vote.view, old) {
			return nil
		}
	}
	if err := p.phase.verify(vote.vote, epoch); err != nil {
		return err
	}
	p.phase.tracker.Observe(epoch, vote.key, vote.view.Height)
	p.pushVerified(epoch.Committee(), vote)
	return nil
}

// epochMsg is a message that verifies against an epoch.
type epochMsg interface {
	types.Msg
	Verify(*types.Epoch) error
}

// verifySignedVote checks a prepare or commit vote's message, committee membership, and signature.
func verifySignedVote[M epochMsg](vote *types.Signed[M], epoch *types.Epoch) error {
	if err := vote.Msg().Verify(epoch); err != nil {
		return fmt.Errorf("vote.Msg().Verify(): %w", err)
	}
	if key := vote.Key(); !epoch.Committee().HasReplica(key) {
		return fmt.Errorf("%q is not a replica", key)
	}
	if err := vote.VerifySig(); err != nil {
		return fmt.Errorf("vote.VerifySig(): %w", err)
	}
	return nil
}

// isNew reports whether view is eligible to replace the validator's recorded vote.
// The caller holds the collector's vote lock.
func (votes *phaseVotesInner[V, B]) isNew(view types.View, previous utils.Option[phaseVote[V, B]]) bool {
	if view.EpochIndex < votes.epoch {
		return false
	}
	old, ok := previous.Get()
	return !ok || old.view.Less(view)
}

// pushVerified counts a verified vote and publishes a new QC if it forms one.
func (p *phaseVotes[V, B, QC]) pushVerified(c *types.Committee, vote phaseVote[V, B]) {
	ph := p.phase
	view, key, bucket := vote.view, vote.key, vote.bucket
	for votes := range p.votes.Lock() {
		previous := utils.MapAt(votes.byKey, key)
		if !votes.isNew(view, previous) {
			return
		}
		weight := c.Weight(key)
		if votes.epoch != view.EpochIndex {
			// The cached weights belong to the previous committee.
			votes.epoch = view.EpochIndex
			clear(votes.byKey)
			clear(votes.byBucket)
		} else if old, ok := previous.Get(); ok {
			// Prune the old vote.
			oldSet := votes.byBucket[old.bucket]
			oldSet.weight -= weight
			delete(oldSet.votes, key)
			if len(oldSet.votes) == 0 {
				delete(votes.byBucket, old.bucket)
			}
		}

		// Insert the new vote.
		votes.byKey[key] = vote
		set, ok := votes.byBucket[bucket]
		if !ok {
			set = &voteSet[V]{votes: map[types.PublicKey]V{}}
			votes.byBucket[bucket] = set
		}
		set.weight += weight
		set.votes[key] = vote.vote
		meters.VotesIngestedInc(ph.voteType, key)

		if set.weight < ph.quorum(c) {
			return
		}
		if old, ok := votes.qcView.Get(); ok && !old.Less(view) {
			return
		}
		qcVotes := make([]V, 0, len(set.votes))
		for _, v := range set.votes {
			qcVotes = append(qcVotes, v)
		}
		qc := ph.newQC(qcVotes)
		votes.qcView = utils.Some(view)
		p.qc.Store(utils.Some(qc))
	}
}

// newPrepareVotes returns an empty prepare vote collector.
func newPrepareVotes(tracker *committeeTracker) *prepareVotes {
	return newPhaseVotes(phaseVotesCfg[spv, hpv, *types.PrepareQC]{
		tracker:  tracker,
		verify:   verifySignedVote[*types.PrepareVote],
		quorum:   (*types.Committee).PrepareQuorum,
		newQC:    types.NewPrepareQC,
		voteType: metrics.VotePrepare,
	})
}

// newCommitVotes returns an empty commit vote collector.
func newCommitVotes(tracker *committeeTracker) *commitVotes {
	return newPhaseVotes(phaseVotesCfg[scv, hcv, *types.CommitQC]{
		tracker:  tracker,
		verify:   verifySignedVote[*types.CommitVote],
		quorum:   (*types.Committee).CommitQuorum,
		newQC:    types.NewCommitQC,
		voteType: metrics.VoteCommit,
	})
}

// newTimeoutVotes returns an empty timeout vote collector.
func newTimeoutVotes(tracker *committeeTracker) *timeoutVotes {
	return newPhaseVotes(phaseVotesCfg[*types.FullTimeoutVote, types.View, *types.TimeoutQC]{
		tracker:  tracker,
		verify:   (*types.FullTimeoutVote).Verify,
		quorum:   (*types.Committee).TimeoutQuorum,
		newQC:    types.NewTimeoutQC,
		voteType: metrics.VoteTimeout,
	})
}
