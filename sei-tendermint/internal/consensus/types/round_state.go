package types

import (
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"math/big"
	"slices"
	"sync"
	"time"

	"github.com/sei-protocol/sei-chain/sei-tendermint/crypto"
	"github.com/sei-protocol/sei-chain/sei-tendermint/libs/bytes"
	"github.com/sei-protocol/sei-chain/sei-tendermint/libs/utils"
	"github.com/sei-protocol/sei-chain/sei-tendermint/types"
)

//-----------------------------------------------------------------------------
// RoundStepType enum type

// RoundStepType enumerates the state of the consensus state machine
type RoundStepType uint8 // These must be numeric, ordered.

// RoundStepType
const (
	RoundStepNewHeight     = RoundStepType(0x01) // Wait til CommitTime + timeoutCommit
	RoundStepNewRound      = RoundStepType(0x02) // Setup new round and go to RoundStepPropose
	RoundStepPropose       = RoundStepType(0x03) // Did propose, gossip proposal
	RoundStepPrevote       = RoundStepType(0x04) // Did prevote, gossip prevotes
	RoundStepPrevoteWait   = RoundStepType(0x05) // Did receive any +2/3 prevotes, start timeout
	RoundStepPrecommit     = RoundStepType(0x06) // Did precommit, gossip precommits
	RoundStepPrecommitWait = RoundStepType(0x07) // Did receive any +2/3 precommits, start timeout
	RoundStepCommit        = RoundStepType(0x08) // Entered commit state machine
	// NOTE: RoundStepNewHeight acts as RoundStepCommitWait.

	// NOTE: Update IsValid method if you change this!
)

// IsValid returns true if the step is valid, false if unknown/undefined.
func (rs RoundStepType) IsValid() bool {
	return uint8(rs) >= 0x01 && uint8(rs) <= 0x08
}

// String returns a string
func (rs RoundStepType) String() string {
	switch rs {
	case RoundStepNewHeight:
		return "RoundStepNewHeight"
	case RoundStepNewRound:
		return "RoundStepNewRound"
	case RoundStepPropose:
		return "RoundStepPropose"
	case RoundStepPrevote:
		return "RoundStepPrevote"
	case RoundStepPrevoteWait:
		return "RoundStepPrevoteWait"
	case RoundStepPrecommit:
		return "RoundStepPrecommit"
	case RoundStepPrecommitWait:
		return "RoundStepPrecommitWait"
	case RoundStepCommit:
		return "RoundStepCommit"
	default:
		return "RoundStepUnknown" // Cannot panic.
	}
}

type SafeRoundState struct {
	internal RoundState
	mtx      sync.RWMutex
}

func NewSafeRoundState() SafeRoundState {
	return SafeRoundState{}
}

func (s *SafeRoundState) CopyInternal() *RoundState {
	s.mtx.RLock()
	defer s.mtx.RUnlock()
	copy := s.internal
	return &copy
}

func (s *SafeRoundState) GetInternalPointer() *RoundState {
	s.mtx.RLock()
	defer s.mtx.RUnlock()
	return &s.internal
}

func (s *SafeRoundState) Height() int64 {
	s.mtx.RLock()
	defer s.mtx.RUnlock()
	return s.internal.Height
}

func (s *SafeRoundState) SetHeight(h int64) {
	s.mtx.Lock()
	defer s.mtx.Unlock()
	s.internal.Height = h
}

func (s *SafeRoundState) Round() int32 {
	s.mtx.RLock()
	defer s.mtx.RUnlock()
	return s.internal.Round
}

func (s *SafeRoundState) SetRound(r int32) {
	s.mtx.Lock()
	defer s.mtx.Unlock()
	s.internal.Round = r
}

func (s *SafeRoundState) Step() RoundStepType {
	s.mtx.RLock()
	defer s.mtx.RUnlock()
	return s.internal.Step
}

func (s *SafeRoundState) SetStep(t RoundStepType) {
	s.mtx.Lock()
	defer s.mtx.Unlock()
	s.internal.Step = t
}

func (s *SafeRoundState) StartTime() time.Time {
	s.mtx.RLock()
	defer s.mtx.RUnlock()
	return s.internal.StartTime
}

func (s *SafeRoundState) SetStartTime(t time.Time) {
	s.mtx.Lock()
	defer s.mtx.Unlock()
	s.internal.StartTime = t
}

func (s *SafeRoundState) CommitTime() time.Time {
	s.mtx.RLock()
	defer s.mtx.RUnlock()
	return s.internal.CommitTime
}

func (s *SafeRoundState) SetCommitTime(t time.Time) {
	s.mtx.Lock()
	defer s.mtx.Unlock()
	s.internal.CommitTime = t
}

func (s *SafeRoundState) LastCommit() *types.VoteSet {
	s.mtx.RLock()
	defer s.mtx.RUnlock()
	return s.internal.LastCommit
}

func (s *SafeRoundState) SetLastCommit(c *types.VoteSet) {
	s.mtx.Lock()
	defer s.mtx.Unlock()
	s.internal.LastCommit = c
}

func (s *SafeRoundState) CommitRound() int32 {
	s.mtx.RLock()
	defer s.mtx.RUnlock()
	return s.internal.CommitRound
}

func (s *SafeRoundState) SetCommitRound(r int32) {
	s.mtx.Lock()
	defer s.mtx.Unlock()
	s.internal.CommitRound = r
}

func (s *SafeRoundState) Votes() *HeightVoteSet {
	s.mtx.RLock()
	defer s.mtx.RUnlock()
	return s.internal.Votes
}

func (s *SafeRoundState) SetVotes(v *HeightVoteSet) {
	s.mtx.Lock()
	defer s.mtx.Unlock()
	s.internal.Votes = v
}

func (s *SafeRoundState) Validators() *types.ValidatorSet {
	s.mtx.RLock()
	defer s.mtx.RUnlock()
	return s.internal.Validators
}

func (s *SafeRoundState) Leader() crypto.PubKey {
	s.mtx.RLock()
	defer s.mtx.RUnlock()
	return s.internal.Leader()
}

func (s *SafeRoundState) SetValidators(v *types.ValidatorSet) {
	s.mtx.Lock()
	defer s.mtx.Unlock()
	s.internal.Validators = v
}

func (s *SafeRoundState) SetLeaderRule(r types.LeaderRule) {
	s.mtx.Lock()
	defer s.mtx.Unlock()
	s.internal.LeaderRule = r
}

func (s *SafeRoundState) Proposal() *types.Proposal {
	s.mtx.RLock()
	defer s.mtx.RUnlock()
	return s.internal.Proposal
}

func (s *SafeRoundState) SetProposal(p *types.Proposal) {
	s.mtx.Lock()
	defer s.mtx.Unlock()
	s.internal.Proposal = p
}

func (s *SafeRoundState) ProposalReceiveTime() time.Time {
	s.mtx.RLock()
	defer s.mtx.RUnlock()
	return s.internal.ProposalReceiveTime
}

func (s *SafeRoundState) SetProposalReceiveTime(p time.Time) {
	s.mtx.Lock()
	defer s.mtx.Unlock()
	s.internal.ProposalReceiveTime = p
}

func (s *SafeRoundState) ProposalBlock() *types.Block {
	s.mtx.RLock()
	defer s.mtx.RUnlock()
	return s.internal.ProposalBlock
}

func (s *SafeRoundState) SetProposalBlock(p *types.Block) {
	s.mtx.Lock()
	defer s.mtx.Unlock()
	s.internal.ProposalBlock = p
}

func (s *SafeRoundState) ProposalBlockParts() *types.PartSet {
	s.mtx.RLock()
	defer s.mtx.RUnlock()
	return s.internal.ProposalBlockParts
}

func (s *SafeRoundState) SetProposalBlockParts(p *types.PartSet) {
	s.mtx.Lock()
	defer s.mtx.Unlock()
	s.internal.ProposalBlockParts = p
}

func (s *SafeRoundState) LockedRound() int32 {
	s.mtx.RLock()
	defer s.mtx.RUnlock()
	return s.internal.LockedRound
}

func (s *SafeRoundState) SetLockedRound(p int32) {
	s.mtx.Lock()
	defer s.mtx.Unlock()
	s.internal.LockedRound = p
}

func (s *SafeRoundState) LockedBlock() *types.Block {
	s.mtx.RLock()
	defer s.mtx.RUnlock()
	return s.internal.LockedBlock
}

func (s *SafeRoundState) SetLockedBlock(p *types.Block) {
	s.mtx.Lock()
	defer s.mtx.Unlock()
	s.internal.LockedBlock = p
}

func (s *SafeRoundState) LockedBlockParts() *types.PartSet {
	s.mtx.RLock()
	defer s.mtx.RUnlock()
	return s.internal.LockedBlockParts
}

func (s *SafeRoundState) SetLockedBlockParts(p *types.PartSet) {
	s.mtx.Lock()
	defer s.mtx.Unlock()
	s.internal.LockedBlockParts = p
}

func (s *SafeRoundState) ValidRound() int32 {
	s.mtx.RLock()
	defer s.mtx.RUnlock()
	return s.internal.ValidRound
}

func (s *SafeRoundState) SetValidRound(p int32) {
	s.mtx.Lock()
	defer s.mtx.Unlock()
	s.internal.ValidRound = p
}

func (s *SafeRoundState) ValidBlock() *types.Block {
	s.mtx.RLock()
	defer s.mtx.RUnlock()
	return s.internal.ValidBlock
}

func (s *SafeRoundState) SetValidBlock(p *types.Block) {
	s.mtx.Lock()
	defer s.mtx.Unlock()
	s.internal.ValidBlock = p
}

func (s *SafeRoundState) ValidBlockParts() *types.PartSet {
	s.mtx.RLock()
	defer s.mtx.RUnlock()
	return s.internal.ValidBlockParts
}

func (s *SafeRoundState) SetValidBlockParts(p *types.PartSet) {
	s.mtx.Lock()
	defer s.mtx.Unlock()
	s.internal.ValidBlockParts = p
}

func (s *SafeRoundState) LastValidators() *types.ValidatorSet {
	s.mtx.RLock()
	defer s.mtx.RUnlock()
	return s.internal.LastValidators
}

func (s *SafeRoundState) SetLastValidators(p *types.ValidatorSet) {
	s.mtx.Lock()
	defer s.mtx.Unlock()
	s.internal.LastValidators = p
}

func (s *SafeRoundState) TriggeredTimeoutPrecommit() bool {
	s.mtx.RLock()
	defer s.mtx.RUnlock()
	return s.internal.TriggeredTimeoutPrecommit
}

func (s *SafeRoundState) SetTriggeredTimeoutPrecommit(p bool) {
	s.mtx.Lock()
	defer s.mtx.Unlock()
	s.internal.TriggeredTimeoutPrecommit = p
}

func (s *SafeRoundState) RoundStateEvent() types.EventDataRoundState {
	s.mtx.RLock()
	defer s.mtx.RUnlock()
	return s.internal.RoundStateEvent()
}

func (s *SafeRoundState) NewRoundEvent() types.EventDataNewRound {
	s.mtx.RLock()
	defer s.mtx.RUnlock()
	return s.internal.NewRoundEvent()
}

func (s *SafeRoundState) CompleteProposalEvent() types.EventDataCompleteProposal {
	s.mtx.RLock()
	defer s.mtx.RUnlock()
	return s.internal.CompleteProposalEvent()
}

//-----------------------------------------------------------------------------

// RoundState defines the internal consensus state.
// NOTE: Not thread safe. Should only be manipulated by functions downstream
// of the cs.receiveRoutine
type RoundState struct {
	HRS
	StartTime time.Time

	// Subjective time when +2/3 precommits for Block at Round were found
	CommitTime          time.Time
	Validators          *types.ValidatorSet
	LeaderRule          types.LeaderRule // Rule that picks the leader at Height
	Proposal            *types.Proposal
	ProposalReceiveTime time.Time
	ProposalBlock       *types.Block
	ProposalBlockParts  *types.PartSet
	LockedRound         int32
	LockedBlock         *types.Block
	LockedBlockParts    *types.PartSet

	// The variables below starting with "Valid..." derive their name from
	// the algorithm presented in this paper:
	// [The latest gossip on BFT consensus](https://arxiv.org/abs/1807.04938).
	// Therefore, "Valid...":
	//   * means that the block or round that the variable refers to has
	//     received 2/3+ non-`nil` prevotes (a.k.a. a *polka*)
	//   * has nothing to do with whether the Application returned "Accept" in its
	//     response to `ProcessProposal`, or "Reject"

	ValidRound      int32          // Last known round with POL for non-nil valid block.
	ValidBlock      *types.Block   // Last known block of POL mentioned above.
	ValidBlockParts *types.PartSet // Last known block parts of POL mentioned above.

	Votes                     *HeightVoteSet
	CommitRound               int32
	LastCommit                *types.VoteSet // Last precommits at Height-1
	LastValidators            *types.ValidatorSet
	TriggeredTimeoutPrecommit bool
}

// 32 bytes crypto hash seed, generated via random.org.
// THIS IS A PROTOCOL CONSTANT, DO NOT CHANGE.
var leaderElectionSeed = [32]byte(utils.OrPanic1(hex.DecodeString(
	"3793f16d412703e5805755e5282f681c70e771f151c8864c656c6c259243f85f",
)))

// leaderElectionInput returns the seed, the height and the round, which start the hash input of every
// leader rule.
func leaderElectionInput(height int64, round int32) []byte {
	// sha256 does not support seed natively, so we add it by hand.
	d := slices.Clone(leaderElectionSeed[:])
	d = binary.BigEndian.AppendUint64(d, uint64(height))   //nolint:gosec
	return binary.BigEndian.AppendUint64(d, uint64(round)) //nolint:gosec
}

// Leader for each round is drawn at random from the validator set with
// probabilities proportional to the voting powers.
//
// Under types.LeaderRuleValidatorDraws, each validator gets its own draw, and the validator
// whose draw beats all others leads.
//
// Under types.LeaderRuleSingleDraw, the following pseudorandom function is used to select the leader:
// pos(height,round) := hash(height ++ round)
// Validators are assigned subintervals of [0,TotalVotingPower) of length
// equal to their voting poser.
// Validator i is the leader of (height,round) <=> pos(height,round)%TotalVotingPower \in validator_interval[i]
//
// Leader panics if the total voting power of the validator set is 0.
func (rs *RoundState) Leader() crypto.PubKey {
	// An unknown rule falls through to LeaderRuleSingleDraw. The next executed block
	// replaces it.
	if rs.LeaderRule == types.LeaderRuleValidatorDraws {
		return leaderByValidatorDraws(rs.Height, rs.Round, rs.Validators)
	}
	h := sha256.Sum256(leaderElectionInput(rs.Height, rs.Round))
	x := (&big.Int{}).SetBytes(h[:])
	pos := x.Mod(x, big.NewInt(rs.Validators.TotalVotingPower())).Int64()
	for val := range rs.Validators.Ordered() {
		pos -= val.VotingPower
		if pos < 0 {
			return val.PubKey
		}
	}
	panic("unreachable")
}

// Compressed version of the RoundState for use in RPC.
// Used only for JSON representation.
type RoundStateSimple struct {
	HeightRoundStep   string              `json:"height/round/step"`
	StartTime         time.Time           `json:"start_time"`
	ProposalBlockHash bytes.HexBytes      `json:"proposal_block_hash"`
	LockedBlockHash   bytes.HexBytes      `json:"locked_block_hash"`
	ValidBlockHash    bytes.HexBytes      `json:"valid_block_hash"`
	Votes             json.RawMessage     `json:"height_vote_set"`
	Proposer          types.ValidatorInfo `json:"proposer"`
}

// Compress the RoundState to RoundStateSimple.
func (rs *RoundState) RoundStateSimple() RoundStateSimple {
	votesJSON, err := rs.Votes.MarshalJSON()
	if err != nil {
		panic(err)
	}

	return RoundStateSimple{
		HeightRoundStep:   fmt.Sprintf("%d/%d/%d", rs.Height, rs.Round, rs.Step),
		StartTime:         rs.StartTime,
		ProposalBlockHash: rs.ProposalBlock.Hash(),
		LockedBlockHash:   rs.LockedBlock.Hash(),
		ValidBlockHash:    rs.ValidBlock.Hash(),
		Votes:             votesJSON,
		Proposer:          rs.leaderInfo(),
	}
}

// leaderInfo resolves the current leader into a ValidatorInfo for event/RPC
// serialization, guarding the emptiness precondition that Leader itself cannot:
// an empty validator set has no leader and yields a zero ValidatorInfo. This is
// the reachable surface — /consensus_state (RoundStateSimple) can be scraped
// while the validator set is still empty.
func (rs *RoundState) leaderInfo() types.ValidatorInfo {
	if rs.Validators.IsNilOrEmpty() {
		return types.ValidatorInfo{}
	}
	addr := rs.Leader().Address()
	idx, _, ok := rs.Validators.GetByAddress(addr)
	if !ok {
		panic(fmt.Errorf("validator %v not in committee", addr))
	}
	return types.ValidatorInfo{Address: addr, Index: idx}
}

// NewRoundEvent returns the RoundState with proposer information as an event.
func (rs *RoundState) NewRoundEvent() types.EventDataNewRound {
	return types.EventDataNewRound{
		Height:   rs.Height,
		Round:    rs.Round,
		Step:     rs.Step.String(),
		Proposer: rs.leaderInfo(),
	}
}

// CompleteProposalEvent returns information about a proposed block as an event.
func (rs *RoundState) CompleteProposalEvent() types.EventDataCompleteProposal {
	// We must construct BlockID from ProposalBlock and ProposalBlockParts
	// cs.Proposal is not guaranteed to be set when this function is called
	blockID := types.BlockID{
		Hash:          rs.ProposalBlock.Hash(),
		PartSetHeader: rs.ProposalBlockParts.Header(),
	}

	return types.EventDataCompleteProposal{
		Height:  rs.Height,
		Round:   rs.Round,
		Step:    rs.Step.String(),
		BlockID: blockID,
	}
}

// RoundStateEvent returns the H/R/S of the RoundState as an event.
func (rs *RoundState) RoundStateEvent() types.EventDataRoundState {
	return types.EventDataRoundState{
		Height: rs.Height,
		Round:  rs.Round,
		Step:   rs.Step.String(),
	}
}

// String returns a string
func (rs *RoundState) String() string {
	return rs.StringIndented("")
}

// StringIndented returns a string
func (rs *RoundState) StringIndented(indent string) string {
	return fmt.Sprintf(`RoundState{
%s  H:%v R:%v S:%v
%s  StartTime:     %v
%s  CommitTime:    %v
%s  Validators:    %v
%s  Proposal:      %v
%s  ProposalBlock: %v %v
%s  LockedRound:   %v
%s  LockedBlock:   %v %v
%s  ValidRound:    %v
%s  ValidBlock:    %v %v
%s  Votes:         %v
%s  LastCommit:    %v
%s  LastValidators:%v
%s}`,
		indent, rs.Height, rs.Round, rs.Step,
		indent, rs.StartTime,
		indent, rs.CommitTime,
		indent, rs.Validators.StringIndented(indent+"  "),
		indent, rs.Proposal,
		indent, rs.ProposalBlockParts.StringShort(), rs.ProposalBlock.StringShort(),
		indent, rs.LockedRound,
		indent, rs.LockedBlockParts.StringShort(), rs.LockedBlock.StringShort(),
		indent, rs.ValidRound,
		indent, rs.ValidBlockParts.StringShort(), rs.ValidBlock.StringShort(),
		indent, rs.Votes.StringIndented(indent+"  "),
		indent, rs.LastCommit.StringShort(),
		indent, rs.LastValidators.StringIndented(indent+"  "),
		indent)
}

// StringShort returns a string
func (rs *RoundState) StringShort() string {
	return fmt.Sprintf(`RoundState{H:%v R:%v S:%v ST:%v}`,
		rs.Height, rs.Round, rs.Step, rs.StartTime)
}
