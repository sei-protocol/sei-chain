package avail

import (
	"context"
	"errors"
	"fmt"

	"github.com/sei-protocol/sei-chain/sei-tendermint/autobahn/types"
	"github.com/sei-protocol/sei-chain/sei-tendermint/libs/utils"
)

// SubscribeLaneProposals binds lane for this node's validator key.
// Recv yields proposals only after persistence and returns ErrLaneClosed after
// that lane's maps are dropped.
func (s *State) SubscribeLaneProposals(lane types.LaneID, first types.LaneHeight) *LaneProposalsRecv {
	if lane.Validator != s.cfg.Key.Public() {
		panic(fmt.Sprintf("SubscribeLaneProposals: lane validator %v != local %v", lane.Validator, s.cfg.Key.Public()))
	}
	return &LaneProposalsRecv{s, lane, first}
}

type LaneProposalsRecv struct {
	state *State
	lane  types.LaneID
	next  types.LaneHeight
}

func (r *LaneProposalsRecv) Recv(ctx context.Context) (*types.Signed[*types.LaneProposal], error) {
	for inner, ctrl := range r.state.inner.Lock() {
		for {
			ls, ok := inner.lanes[r.lane]
			if !ok {
				if inner.anchor.Epochs[1].IsClosed(r.lane) {
					return nil, ErrLaneClosed
				}
			} else {
				r.next = max(r.next, ls.blocks.first)
				if r.next < min(ls.blocks.next, ls.nextBlockToPersist) {
					b := ls.blocks.q[r.next]
					r.next++
					return b, nil
				}
			}
			if err := ctrl.Wait(ctx); err != nil {
				return nil, err
			}
		}
	}
	panic("unreachable")
}

// WaitForNextLane waits until the applied committee has a LaneID for pk.
// If exclude is Some, also requires the LaneID to differ (e.g. after the
// previous identity was closed and a new LaneID allocated).
func (s *State) WaitForNextLane(ctx context.Context, pk types.PublicKey, exclude utils.Option[types.LaneID]) (types.LaneID, error) {
	spec, err := s.ConsensusSpec().Wait(ctx, func(spec types.ConsensusSpec) bool {
		got, ok := spec.Epoch.Committee().Lane(pk).Get()
		if !ok {
			return false
		}
		if prev, has := exclude.Get(); has && got == prev {
			return false
		}
		return true
	})
	if err != nil {
		return types.LaneID{}, err
	}
	return spec.Epoch.Committee().Lane(pk).OrPanic("WaitForNextLane"), nil
}

// SubscribeLaneVotes replays the retained previous epoch once, then follows the applied epoch.
// We need it to replay previous epoch, so that FullCommitQC can be constructed by all validators.
func (s *State) SubscribeLaneVotes() *LaneVotesRecv {
	for inner := range s.inner.Lock() {
		return &LaneVotesRecv{
			state: s,
			epoch: inner.anchor.Epochs[0],
			next:  map[types.LaneID]types.LaneHeight{},
		}
	}
	panic("unreachable")
}

// Iterates over all valid LaneVotes of the local validator.
type LaneVotesRecv struct {
	state *State
	epoch *types.Epoch
	next  map[types.LaneID]types.LaneHeight
}

func (r *LaneVotesRecv) RecvBatch(ctx context.Context) ([]*types.Signed[*types.LaneVote], error) {
	var batch []*types.LaneVote
	for inner, ctrl := range r.state.inner.Lock() {
		for {
			applied := inner.applied()
			for _, epoch := range inner.anchor.Epochs {
				ei := epoch.EpochIndex()
				// Vote only up to applied epoch.
				if ei > applied.EpochIndex() {
					break
				}
				// Skip epochs below cursor.
				if ei < r.epoch.EpochIndex() {
					continue
				}
				// Move cursor if needed.
				if ei > r.epoch.EpochIndex() {
					r.epoch = epoch
					clear(r.next)
				}
				// Skip epoch if we are not in committee.
				if !r.epoch.Committee().HasReplica(r.state.cfg.Key.Public()) {
					continue
				}
				// Collect new votes.
				for lane := range r.epoch.Committee().Lanes().All() {
					ls := inner.lanes[lane]
					upperBound := min(ls.blocks.next, ls.nextBlockToPersist)
					for i := max(ls.blocks.first, r.next[lane]); i < upperBound; i++ {
						batch = append(batch, types.NewLaneVote(r.epoch.EpochIndex(), ls.blocks.q[i].Msg().Block().Header()))
					}
					r.next[lane] = upperBound
				}
			}
			if len(batch) > 0 {
				break
			}
			if err := ctrl.Wait(ctx); err != nil {
				return nil, err
			}
		}
	}
	// TODO(gprusak): we sign the votes per VotesRecv instance, which is suboptimal.
	// We should sign votes as soon as blocks arrive and cache them (in PushBlock and ProduceBlock).
	votes := make([]*types.Signed[*types.LaneVote], len(batch))
	for i, vote := range batch {
		votes[i] = r.state.cfg.Key.Sign(vote)
	}
	return votes, nil
}

type AppVotesRecv struct {
	state *State
	next  types.RoadHeight
}

func (s *State) SubscribeAppVotes() *AppVotesRecv {
	return &AppVotesRecv{s, s.data.NextAppQC()}
}

func (r *AppVotesRecv) Recv(ctx context.Context) (*types.Signed[*types.AppVote], error) {
	for {
		vote, err := r.state.data.AppVote(ctx, r.next)
		if err != nil {
			if errors.Is(err, types.ErrPruned) {
				r.next = max(r.next, r.state.data.NextAppQC())
				continue
			}
			return nil, err
		}
		r.next = vote.Proposal().Height() + 1
		return r.state.cfg.Key.Sign(vote), nil
	}
}
