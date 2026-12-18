package metrics

import (
	"github.com/sei-protocol/sei-chain/sei-tendermint/autobahn/types"
	"github.com/sei-protocol/sei-chain/sei-tendermint/libs/utils/prometheus"
)

const MetricsNamespace = "tendermint"
const MetricsSubsystem = "internal_autobahn_consensus"

const (
	// PhaseNoProposal is a timeout vote with no prepare vote in this view.
	PhaseNoProposal = "no_proposal"
	// PhaseNoPrepareQC is a timeout vote after a prepare vote but no this-view PrepareQC.
	PhaseNoPrepareQC = "no_prepare_qc"
	// PhaseNoCommit is a timeout vote after a this-view PrepareQC.
	PhaseNoCommit = "no_commit"
)

//go:generate go run github.com/sei-protocol/sei-chain/sei-tendermint/scripts/metricsgen -struct=metrics
type metrics struct {
	// TimeoutQCs formed locally or applied from the network, labeled by the leader's Ed25519 validator address.
	timeouts prometheus.CounterIntVec `metrics_labels:"leader"`
	// Timeout votes this replica cast, labeled by the leader's Ed25519 validator address and local phase.
	timeoutVotes prometheus.CounterIntVec `metrics_labels:"leader,phase"`
	// Views for which this replica skipped waiting for the leader, labeled by the leader's Ed25519 validator address.
	viewsSkipped prometheus.CounterIntVec `metrics_labels:"leader"`
	// CommitQCs admitted by avail, labeled by the Ed25519 validator address of the committed view's leader.
	commits prometheus.CounterIntVec `metrics_labels:"leader"`
	// Votes the phase vote collector accepted (the signer's first vote or a vote for a strictly later view), labeled by vote type and signer address.
	votesIngested prometheus.CounterIntVec `metrics_labels:"type,validator"`
	// View number of the current consensus view.
	viewNumber prometheus.GaugeIntVec
	// Latency from a proposal's construction to this replica casting its PrepareVote, and to it observing the PrepareQC and the CommitQC. It includes clock skew between the leader and this replica.
	proposalLatency prometheus.HistogramVec `metrics_labels:"stage" metrics_buckets:"exp(0.0005, 1.5, 30)"`
	// Lane block positions past the latest persisted CommitQC, by the consensus step they wait on. Positions in the current proposal count whether or not this replica holds those blocks.
	laneBlocksInFlight prometheus.GaugeIntVec `metrics_labels:"stage"`
}

// VoteType is the vote category used by the votes_ingested counter.
type VoteType string

const (
	VotePrepare VoteType = "prepare"
	VoteCommit  VoteType = "commit"
	VoteTimeout VoteType = "timeout"
)

// Metrics are the consensus instruments callers write directly.
type Metrics struct {
	ViewNumber *prometheus.GaugeInt
	// Latency from a proposal's construction to this replica's PrepareVote, PrepareQC and CommitQC.
	PrepareVoteLatency *prometheus.Histogram
	PrepareQCLatency   *prometheus.Histogram
	CommitQCLatency    *prometheus.Histogram
	// Lane block positions waiting on a LaneQC, on a proposal, and in the current proposal on its
	// PrepareQC or CommitQC.
	LaneBlocksAwaitingLaneQC    *prometheus.GaugeInt
	LaneBlocksAwaitingProposal  *prometheus.GaugeInt
	LaneBlocksAwaitingPrepareQC *prometheus.GaugeInt
	LaneBlocksAwaitingCommitQC  *prometheus.GaugeInt
}

// TimeoutsInc increments the timeout QC counter for leader.
func (*Metrics) TimeoutsInc(leader types.PublicKey) {
	Global.timeoutsAt(validatorLabel(leader)).Add(1)
}

// TimeoutVotesInc increments the local timeout vote counter for leader and phase.
func (*Metrics) TimeoutVotesInc(leader types.PublicKey, phase string) {
	Global.timeoutVotesAt(validatorLabel(leader), phase).Add(1)
}

// ViewsSkippedInc records a view for which this replica skipped waiting for the leader.
func (*Metrics) ViewsSkippedInc(leader types.PublicKey) {
	Global.viewsSkippedAt(validatorLabel(leader)).Add(1)
}

// CommitsInc increments the commit QC counter for leader.
func (*Metrics) CommitsInc(leader types.PublicKey) {
	Global.commitsAt(validatorLabel(leader)).Add(1)
}

// VotesIngestedInc increments the accepted-vote counter for voteType and validator.
func (*Metrics) VotesIngestedInc(voteType VoteType, validator types.PublicKey) {
	Global.votesIngestedAt(string(voteType), validatorLabel(validator)).Add(1)
}

func validatorLabel(key types.PublicKey) string {
	return key.ED25519().Address().String()
}

// Get returns the consensus instruments.
func Get() *Metrics {
	return &Metrics{
		ViewNumber: Global.viewNumberAt(),

		PrepareVoteLatency: Global.proposalLatencyAt("prepare_vote"),
		PrepareQCLatency:   Global.proposalLatencyAt("prepare_qc"),
		CommitQCLatency:    Global.proposalLatencyAt("commit_qc"),

		LaneBlocksAwaitingLaneQC:    Global.laneBlocksInFlightAt("lane_qc"),
		LaneBlocksAwaitingProposal:  Global.laneBlocksInFlightAt("proposal"),
		LaneBlocksAwaitingPrepareQC: Global.laneBlocksInFlightAt("prepare_qc"),
		LaneBlocksAwaitingCommitQC:  Global.laneBlocksInFlightAt("commit_qc"),
	}
}
