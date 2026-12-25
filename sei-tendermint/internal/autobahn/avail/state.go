// Package avail is the Data Availability Plane and Ordered Event Log: lane
// blocks, CommitQC/AppQC buffers, and pruning.
package avail

import (
	"context"
	"errors"
	"fmt"
	"time"

	abevm "github.com/sei-protocol/sei-chain/sei-tendermint/autobahn/evm"
	"github.com/sei-protocol/sei-chain/sei-tendermint/autobahn/types"
	"github.com/sei-protocol/sei-chain/sei-tendermint/internal/autobahn/avail/metrics"
	consmetrics "github.com/sei-protocol/sei-chain/sei-tendermint/internal/autobahn/consensus/metrics"
	"github.com/sei-protocol/sei-chain/sei-tendermint/internal/autobahn/consensus/persist"
	"github.com/sei-protocol/sei-chain/sei-tendermint/internal/autobahn/data"
	"github.com/sei-protocol/sei-chain/sei-tendermint/libs/utils"
	"github.com/sei-protocol/sei-chain/sei-tendermint/libs/utils/scope"
)

// ErrLaneClosed is returned when a lane's maps are gone (closed) or by
// SubscribeLaneProposals.Recv after that lane's maps are dropped.
var ErrLaneClosed = errors.New("lane closed")

var (
	meters     = metrics.Get()
	consMeters = consmetrics.Get()
)

// Config holds the configuration for the availability state.
type Config struct {
	Key types.SecretKey
	// PersistentStateDir is None when persistence is disabled for tests.
	PersistentStateDir utils.Option[string]
	// Signer parses the transactions of lane blocks from other validators and remembers their senders.
	// It must be the parser that execution uses, because execution reads the senders from its cache.
	Signer *abevm.Signer
}

// State represents the Data Availability Plane and Ordered Event Log.
// Although it resides in a sub-package, it serves as the "source of truth" for:
// - Block data: storing and disseminating raw transaction payloads (lanes).
// - Finality tracking: acting as a persistent buffer for CommitQCs and AppQCs.
// - Pruning: managing memory by deleting data once enough execution proofs (AppVotes) are seen.
//
// NOTE: This component is more than an observer; it actively aggregates AppVotes
// to trigger internal pruning, which allows it to manage memory independently
// of the main consensus loop.
//
// Lane maps and WALs are retained while either anchor epoch contains that LaneID.
type State struct {
	cfg   *Config
	data  *data.State
	inner utils.Watch[*inner]
	spec  utils.AtomicRecv[types.ConsensusSpec]

	// persisters groups all disk persistence components.
	// Always initialized: real when PersistentStateDir is set, no-op otherwise.
	persisters *persisters
}

func (s *State) PublicKey() types.PublicKey {
	return s.cfg.Key.Public()
}

func (s *State) LocalLane() utils.Option[types.LaneID] {
	return s.Lane(s.cfg.Key.Public())
}

func (s *State) Lane(pk types.PublicKey) utils.Option[types.LaneID] {
	return s.ConsensusSpec().Load().Epoch.Committee().Lane(pk)
}

func (s *State) WaitForLocalLane(ctx context.Context) (types.LaneID, error) {
	return s.WaitForNextLane(ctx, s.cfg.Key.Public(), utils.None[types.LaneID]())
}

func (s *State) WaitUntilClosed(ctx context.Context, lane types.LaneID) error {
	_, err := s.ConsensusSpec().Wait(ctx, func(spec types.ConsensusSpec) bool {
		return spec.Epoch.IsClosed(lane)
	})
	return err
}

// persisters holds all disk persistence components. Either all are present
// (real I/O) or all are no-op (testing). It is a pure I/O struct — all inner
// state access goes through State methods.
type persisters struct {
	blocks    *persist.BlockPersister
	commitQCs *persist.CommitQCPersister
}

// close releases the WALs these persisters own, and with them the exclusive lock each holds on its
// directory. The prune anchor persister owns nothing between writes, so it needs no release.
//
// The fields are nil-checked because loadPersistedState fills them one at a time and closes what it
// has when a later open fails.
func (p persisters) close() error {
	return errors.Join(p.blocks.Close(), p.commitQCs.Close())
}

// loadPersistedState creates persisters for the given directory option and loads
// any existing state from disk. When dir is None, all persisters are no-op
// and no state is loaded. When a prune anchor is present, stale commitQCs and
// blocks below the anchor are filtered out before returning.
func loadPersistedState(dir utils.Option[string]) (*loadedState, *persisters, error) {
	bp, blocks, err := persist.NewBlockPersister(dir)
	if err != nil {
		return nil, nil, fmt.Errorf("NewBlockPersister: %w", err)
	}
	cp, commitQCs, err := persist.NewCommitQCPersister(dir)
	if err != nil {
		_ = bp.Close()
		return nil, nil, fmt.Errorf("NewCommitQCPersister: %w", err)
	}
	pers := &persisters{blocks: bp, commitQCs: cp}
	loaded := &loadedState{commitQCs: commitQCs, blocks: blocks}
	return loaded, pers, nil
}

// NewState constructs a new availability state.
func NewState(cfg *Config, data *data.State) (_ *State, err error) {
	// With persistence disabled, a no-op persist goroutine still bumps cursors.
	loaded, pers, err := loadPersistedState(cfg.PersistentStateDir)
	if err != nil {
		return nil, err
	}
	inner, err := newInner(data.Anchor().Load(), data.GenesisTimestamp(), loaded)
	if err != nil {
		_ = pers.close()
		return nil, err
	}
	// Remove orphaned lanes on disk
	if err := pers.blocks.SyncLanes(inner.lanes); err != nil {
		_ = pers.close()
		return nil, fmt.Errorf("sync lane WALs to memory set: %w", err)
	}
	return &State{
		cfg:        cfg,
		data:       data,
		inner:      utils.NewWatch(inner),
		spec:       inner.consensusSpec.Subscribe(),
		persisters: pers,
	}, nil
}

// Close releases the WALs this state owns, and with them the exclusive lock each holds on its
// directory.
//
// Production does not call this: a node exits by rugpull and the OS reclaims everything. It exists so
// that a process which opens the same state directory more than once in its lifetime — a test
// simulating a restart — can release the first State before constructing the second.
//
// TODO: tie the WALs to Run instead, opening and closing them inside its scope so the exclusive lock is
// released by scope teardown and this method can go away. That means moving loadPersistedState and the
// startup prune out of NewState, since inner is currently built from the loaded data before Run exists.
func (s *State) Close() error {
	return s.persisters.close()
}

func (s *State) First() types.RoadHeight {
	for inner := range s.inner.Lock() {
		return inner.roads.first
	}
	panic("unreachable")
}

// Data returns the data state.
func (s *State) Data() *data.State {
	return s.data
}

// ConsensusSpec returns a receiver of the durable CommitQC tip paired
// with the epoch of the RoadHeight that follows it. CommitQC is None before
// the first tip; until then Epoch is genesis epoch 0.
func (s *State) ConsensusSpec() utils.AtomicRecv[types.ConsensusSpec] {
	return s.spec
}

func (s *State) appQC(ctx context.Context, height types.RoadHeight) (*types.AppQC, error) {
	for inner, ctrl := range s.inner.Lock() {
		for {
			if height < inner.roads.first {
				return nil, types.ErrPruned
			}
			if height < inner.roads.next {
				if appQC, ok := inner.roads.q[height].appQC.Get(); ok {
					return appQC, nil
				}
			}
			if err := ctrl.Wait(ctx); err != nil {
				return nil, err
			}
		}
	}
	panic("unreachable")
}

func (s *State) commitQC(ctx context.Context, height types.RoadHeight) (*types.Epoch, *types.CommitQC, error) {
	for inner, ctrl := range s.inner.Lock() {
		if err := ctrl.WaitUntil(ctx, func() bool { return height < inner.roads.next }); err != nil {
			return nil, nil, err
		}
		if height < inner.roads.first {
			return nil, nil, types.ErrPruned
		}
		r := inner.roads.q[height]
		return r.epoch, r.commitQC, nil
	}
	panic("unreachable")
}

func (s *State) CommitQC(ctx context.Context, height types.RoadHeight) (*types.CommitQC, error) {
	_, qc, err := s.commitQC(ctx, height)
	return qc, err
}

// PushCommitQC admits a CommitQC once its epoch is applied and it is the next
// road. Stale QCs are a no-op.
func (s *State) PushCommitQC(ctx context.Context, qc *types.CommitQC) error {
	height := qc.Height()
	want := qc.View().EpochIndex
	var epoch *types.Epoch
	var parent utils.Option[*types.CommitQC]
	for inner, ctrl := range s.inner.Lock() {
		if err := ctrl.WaitUntil(ctx, func() bool {
			return inner.applied().EpochIndex() >= want && height <= inner.roads.next
		}); err != nil {
			return err
		}
		if inner.applied().EpochIndex() != want || inner.roads.next > height {
			return nil
		}
		epoch = inner.applied()
		// The qc is the next road here, so its parent is fixed until the next road advances.
		parent = inner.lastCommitQC()
	}
	if err := qc.Verify(epoch, parent); err != nil {
		return fmt.Errorf("qc.Verify(): %w", err)
	}
	for inner, ctrl := range s.inner.Lock() {
		if height != inner.roads.next || inner.applied().EpochIndex() != want {
			return nil
		}
		inner.roads.pushBack(newRoad(qc, epoch))
		metrics.ObserveCommitQC(qc)
		leader := epoch.Committee().Leader(qc.View())
		consMeters.CommitsInc(leader)
		// The persist goroutine advances nextCommitQCToPersist after writing to disk
		// (or immediately for no-op persisters), so consensus won't advance
		// until the CommitQC is durable.
		ctrl.Updated()
	}
	return nil
}

// PushAppVote pushes an AppVote to the state.
func (s *State) PushAppVote(ctx context.Context, v *types.Signed[*types.AppVote]) error {
	// Wait for the corresponding commitQC.
	height := v.Msg().Proposal().Height()
	epoch, commitQC, err := s.commitQC(ctx, height)
	if err != nil {
		if errors.Is(err, types.ErrPruned) {
			return nil
		}
		return err
	}
	c := epoch.Committee()
	if err := v.Msg().Verify(c, commitQC); err != nil {
		return fmt.Errorf("invalid vote: %w", err)
	}
	if !c.HasReplica(v.Key()) {
		return fmt.Errorf("%q is not a replica", v.Key())
	}
	if err := v.VerifySig(); err != nil {
		return fmt.Errorf("v.VerifySig(): %w", err)
	}
	for inner, ctrl := range s.inner.Lock() {
		if height < inner.roads.first || inner.roads.next <= height {
			return nil
		}
		if inner.roads.q[height].pushAppVote(v) {
			ctrl.Updated()
		}
	}
	return nil
}

// NextBlock returns the index of the next missing block in local storage for the given lane.
func (s *State) NextBlock(lane types.LaneID) types.LaneHeight {
	for inner := range s.inner.Lock() {
		if ls, ok := inner.lanes[lane]; ok {
			return ls.blocks.next
		}
	}
	return 0
}

// Block waits for block n of the given lane. It returns ErrPruned for pruned
// blocks and past lanes. It waits for future lanes to become available.
func (s *State) Block(ctx context.Context, lane types.LaneID, n types.LaneHeight) (*types.Signed[*types.LaneProposal], error) {
	for inner, ctrl := range s.inner.Lock() {
		if err := ctrl.WaitUntil(ctx, func() bool {
			if ls, ok := inner.lanes[lane]; ok {
				return n < ls.blocks.next
			}
			return inner.anchor.Epochs[1].IsClosed(lane)
		}); err != nil {
			return nil, err
		}
		ls, ok := inner.lanes[lane]
		if !ok {
			return nil, types.ErrPruned
		}
		if n < ls.blocks.first {
			return nil, types.ErrPruned
		}
		return ls.blocks.q[n], nil
	}
	panic("unreachable")
}

// PushBlock stores a lane block of another validator once it is the next block of its lane and every
// transaction in it parses. It waits for the epoch of a future lane, and drops a block that the lane no
// longer needs. A transaction that does not parse gives an error that wraps abevm.ErrTxRejected.
func (s *State) PushBlock(ctx context.Context, p *types.Signed[*types.LaneProposal]) error {
	h := p.Msg().Block().Header()
	if p.Key() != h.Lane().Validator {
		return fmt.Errorf("signer %v does not match lane %v", p.Key(), h.Lane())
	}
	epoch, err := s.waitForEpoch(ctx, h.Lane().Joined)
	if err != nil {
		return err
	}
	if err := p.Msg().Verify(epoch); err != nil {
		// A lane missing from the current committee closed after its producer made the block, so the
		// block is dropped. An error here ends the whole connection to the producer.
		if errors.Is(err, types.ErrNotALane) {
			return nil
		}
		return fmt.Errorf("Verify(): %w", err)
	}
	if err := p.VerifySig(); err != nil {
		return fmt.Errorf("VerifySig(): %w", err)
	}
	// A block that the lane no longer needs costs no parse.
	if needed, err := s.waitUntilPushable(ctx, h); err != nil || !needed {
		return err
	}
	txs, err := s.cfg.Signer.ParseTxs(rawTxs(p.Msg().Block().Payload()))
	if err != nil {
		return fmt.Errorf("ParseTxs(): %w", err)
	}
	if !s.storeIfNext(p) {
		return nil
	}
	// The senders are stored after the block, so a block that storeIfNext drops adds none. Execution
	// forgets the senders of each block it runs, and it runs only committed blocks, so the senders of
	// a committed block are not stored again.
	if !s.data.IsCommitted(h.Lane(), h.Height()) {
		s.cfg.Signer.RememberTxs(txs)
	}
	meters.LaneBlockReceive.Observe(time.Since(p.Msg().Block().Payload().CreatedAt()).Seconds())
	return nil
}

// waitUntilPushable waits until the block with header h is the next block of its lane and the lane has
// room for it. It returns false when the lane no longer needs the block.
func (s *State) waitUntilPushable(ctx context.Context, h *types.LaneBlockHeader) (bool, error) {
	lane, n := h.Lane(), h.Height()
	// The block need not belong to the applied epoch.
	// This is a valid simplification: we need to keep around lanes for both epochs anyway.
	for inner, ctrl := range s.inner.Lock() {
		// Perfect synchronization with epoch changes is unnecessary: the queue may
		// already exceed the new capacity when an epoch transition lowers the limit.
		laneBufferCap := types.LaneHeight(inner.applied().Params().LaneBufferCap())
		if err := ctrl.WaitUntil(ctx, func() bool {
			ls, ok := inner.lanes[lane]
			// Block not needed any more.
			if !ok || n < ls.blocks.next {
				return true
			}
			// No capacity, or not needed yet.
			if n > ls.blocks.next || n >= ls.blocks.first+laneBufferCap {
				return false
			}
			// Extends the persisted chain. We tolerate equivocating lane producer,
			// we just cannot accept their blocks until the mismatching parent is finalized.
			return ls.isNext(h)
		}); err != nil {
			return false, err
		}
		ls, ok := inner.lanes[lane]
		return ok && n >= ls.blocks.next, nil
	}
	panic("unreachable")
}

// storeIfNext stores p when it is still the next block of its lane, and reports whether it stored p.
func (s *State) storeIfNext(p *types.Signed[*types.LaneProposal]) bool {
	for inner, ctrl := range s.inner.Lock() {
		// PushBlock parses without the lock, so a commit may have pruned the lane, the lane may have closed,
		// or another call may have stored this height since the wait.
		if !inner.storeIfNext(p) {
			return false
		}
		ctrl.Updated()
		return true
	}
	panic("unreachable")
}

// rawTxs returns the transactions of payload as raw EVM transactions.
func rawTxs(payload *types.Payload) []abevm.RawTx {
	raw := make([]abevm.RawTx, len(payload.Txs()))
	for i, tx := range payload.Txs() {
		raw[i] = tx
	}
	return raw
}

// Waits for state to advance to epoch idx or later.
func (s *State) waitForEpoch(ctx context.Context, idx types.EpochIndex) (*types.Epoch, error) {
	spec, err := s.spec.Wait(ctx, func(spec types.ConsensusSpec) bool { return idx <= spec.Epoch.EpochIndex() })
	if err != nil {
		return nil, err
	}
	return spec.Epoch, nil
}

func (s *State) waitForEpochInAnchor(ctx context.Context, ei types.EpochIndex) (utils.Option[*types.Epoch], error) {
	for inner, ctrl := range s.inner.Lock() {
		if err := ctrl.WaitUntil(ctx, func() bool { return ei <= inner.anchor.Epochs[1].EpochIndex() }); err != nil {
			return utils.None[*types.Epoch](), err
		}
		return inner.anchor.Epoch(ei), nil
	}
	panic("unreachable")
}

// PushVote pushes a lane vote for a retained epoch, waiting for anchor coverage
// and lane capacity. Votes for pruned epochs are ignored.
func (s *State) PushVote(ctx context.Context, vote *types.Signed[*types.LaneVote]) error {
	ei := vote.Msg().EpochIndex()
	mEpoch, err := s.waitForEpochInAnchor(ctx, ei)
	if err != nil {
		return err
	}
	epoch, ok := mEpoch.Get()
	if !ok {
		return nil
	}

	if !epoch.Committee().HasReplica(vote.Key()) {
		return fmt.Errorf("non-committee vote")
	}
	if err := vote.Msg().Verify(epoch); err != nil {
		return fmt.Errorf("Verify(): %w", err)
	}
	if err := vote.VerifySig(); err != nil {
		return fmt.Errorf("VerifySig(): %w", err)
	}
	params := epoch.Params()
	for inner, ctrl := range s.inner.Lock() {
		h := vote.Msg().Header()
		lane := h.Lane()
		n := h.Height()
		if err := ctrl.WaitUntil(ctx, func() bool {
			return !inner.anchor.Epoch(ei).IsPresent() || n < inner.lanes[lane].votes[ei].first+types.LaneHeight(params.LaneBufferCap())
		}); err != nil {
			return err
		}
		if !inner.anchor.Epoch(ei).IsPresent() {
			return nil
		}
		votes := inner.lanes[lane].votes[ei]
		if n < votes.first {
			return nil
		}
		for votes.next <= n {
			votes.pushBack(newBlockVotes())
		}
		if votes.q[n].pushVote(epoch.Committee(), vote) {
			ctrl.Updated()
		}
	}
	return nil
}

// headers collects headers for a lane range in epoch ei.
// It returns ErrPruned if the epoch, lane, or range is not retained, and does not wait for future lanes.
func (s *State) headers(ctx context.Context, ei types.EpochIndex, lr *types.LaneRange) ([]*types.LaneBlockHeader, error) {
	// Empty range is always available.
	if lr.First() == lr.Next() {
		return nil, nil
	}
	want := lr.LastHash()
	headers := make([]*types.LaneBlockHeader, lr.Next()-lr.First())
	for inner, ctrl := range s.inner.Lock() {
		ep, ok := inner.anchor.Epoch(ei).Get()
		if !ok || !ep.Committee().HasLane(lr.Lane()) {
			return nil, types.ErrPruned
		}
		for i := range headers {
			n := lr.Next() - types.LaneHeight(i) - 1 //nolint:gosec // i is bounded by len(headers) which is a small block range; no overflow risk
			for {
				// If pruned, then give up.
				if !inner.anchor.Epoch(ei).IsPresent() {
					return nil, types.ErrPruned
				}
				votes := inner.lanes[lr.Lane()].votes[ei]
				if votes.first > lr.First() {
					return nil, types.ErrPruned
				}
				// Check if we have the header.
				if bv, ok := votes.q[n]; ok {
					if h, ok := bv.header(want).Get(); ok {
						want = h.ParentHash()
						headers[len(headers)-i-1] = h
						break
					}
				}
				// Otherwise, wait.
				if err := ctrl.Wait(ctx); err != nil {
					return nil, err
				}
			}
		}
	}
	return headers, nil
}

// fullCommitQC builds a FullCommitQC for road height n.
// Headers are collected from votes; this does not wait for future lanes.
func (s *State) fullCommitQC(ctx context.Context, n types.RoadHeight) (*types.FullCommitQC, error) {
	// Collect the CommitQC.
	epoch, qc, err := s.commitQC(ctx, n)
	if err != nil {
		return nil, err
	}
	// Collect the headers from the votes.
	var commitHeaders []*types.LaneBlockHeader
	for lane := range epoch.Committee().Lanes().All() {
		headers, err := s.headers(ctx, epoch.EpochIndex(), qc.LaneRange(lane))
		if err != nil {
			return nil, err
		}
		commitHeaders = append(commitHeaders, headers...)
	}
	return types.NewFullCommitQC(qc, commitHeaders), nil
}

// WaitForCapacity waits until lane has room for toProduce.
// Returns ErrLaneClosed if the lane map is missing. Does not wait for unretained lanes.
func (s *State) WaitForCapacity(ctx context.Context, lane types.LaneID, toProduce types.LaneHeight) error {
	var blocked bool
	var start time.Time
	defer func() {
		if blocked {
			meters.LaneCapacityWait.Observe(time.Since(start).Seconds())
		}
	}()
	for inner, ctrl := range s.inner.Lock() {
		params := inner.applied().Params()
		ready := func() bool {
			ls, ok := inner.lanes[lane]
			return !ok || toProduce < ls.blocks.first+types.LaneHeight(params.LaneBufferCap())
		}
		if !ready() {
			meters.LaneCapacityInFlight.Add(1)
			defer meters.LaneCapacityInFlight.Add(-1)
			start = time.Now()
			blocked = true
			if err := ctrl.WaitUntil(ctx, ready); err != nil {
				return err
			}
		}
		if _, ok := inner.lanes[lane]; !ok {
			return ErrLaneClosed
		}
	}
	return nil
}

// GetLaneQCs returns the available lane QCs for a proposal at idx.
// Load ConsensusSpec() first, then call GetLaneQCs with that spec's Height().
// It returns None if the height has advanced past idx between the two calls,
// and an error if idx is ahead of the current height. Some with an empty map
// means the height still matches but no lane QCs are available.
// Lane QCs are intentionally NOT included in the ConsensusSpec, so that they
// can be fetched separately for each consensus view.
func (s *State) GetLaneQCs(idx types.RoadHeight) (utils.Option[map[types.LaneID]*types.LaneQC], error) {
	laneQCs := map[types.LaneID]*types.LaneQC{}
	for inner := range s.inner.Lock() {
		spec := inner.consensusSpec.Load()
		if idx > spec.Height() {
			return utils.None[map[types.LaneID]*types.LaneQC](), fmt.Errorf("requested road height %d is ahead of consensus height %d", idx, spec.Height())
		}
		if idx < spec.Height() {
			return utils.None[map[types.LaneID]*types.LaneQC](), nil
		}
		laneQCs = inner.laneQCs(spec)
	}
	return utils.Some(laneQCs), nil
}

func (i *inner) laneQCs(spec types.ConsensusSpec) map[types.LaneID]*types.LaneQC {
	laneQCs := map[types.LaneID]*types.LaneQC{}
	for lane := range spec.Epoch.Committee().Lanes().All() {
		first := types.LaneRangeOpt(spec.CommitQC, lane).Next()
		votes := i.lanes[lane].votes[spec.Epoch.EpochIndex()]
		for i := range types.LaneHeight(spec.Epoch.Params().LaneRangeCap()) {
			if entry, ok := votes.q[first+i]; ok {
				if qc, ok := entry.qc.Get(); ok {
					laneQCs[lane] = qc
					continue
				}
			}
			break
		}
	}
	return laneQCs
}

// LaneTip is how far one lane's blocks have reached on this node.
type LaneTip struct {
	// WithCommitQC is one past the highest block finalized by the latest persisted CommitQC.
	WithCommitQC types.LaneHeight
	// WithLaneQC is one past the highest block with a LaneQC, and at least WithCommitQC.
	WithLaneQC types.LaneHeight
	// Held is one past the highest block this node holds, and at least WithLaneQC.
	Held types.LaneHeight
}

// LaneTips returns how far each lane of the applied committee has reached on this node.
func (s *State) LaneTips() map[types.LaneID]LaneTip {
	for inner := range s.inner.Lock() {
		committed := inner.persistedCommitQC()
		tips := map[types.LaneID]LaneTip{}
		for lane := range inner.applied().Committee().Lanes().All() {
			t := LaneTip{WithCommitQC: types.LaneRangeOpt(committed, lane).Next()}
			t.WithLaneQC = t.WithCommitQC
			t.Held = t.WithLaneQC
			if ls, ok := inner.lanes[lane]; ok {
				votes := ls.votes[inner.applied().EpochIndex()]
				for n := votes.next; n > max(votes.first, t.WithCommitQC); n-- {
					if votes.q[n-1].qc.IsPresent() {
						t.WithLaneQC = n
						break
					}
				}
				t.Held = max(t.WithLaneQC, ls.blocks.next)
			}
			tips[lane] = t
		}
		return tips
	}
	panic("unreachable")
}

// ProduceLocalBlock appends a new block to the producers lane.
// Call WaitForCapacity first. Capacity is best effort across epoch transitions.
func (s *State) ProduceLocalBlock(lane types.LaneID, n types.LaneHeight, payload *types.Payload) (*types.Signed[*types.LaneProposal], error) {
	if lane.Validator != s.cfg.Key.Public() {
		return nil, fmt.Errorf("ProduceLocalBlock: lane validator %v != local %v", lane.Validator, s.cfg.Key.Public())
	}
	var result *types.Signed[*types.LaneProposal]
	for inner, ctrl := range s.inner.Lock() {
		ls, ok := inner.lanes[lane]
		if !ok {
			return nil, ErrLaneClosed
		}
		if ls.blocks.next != n {
			return nil, fmt.Errorf("unexpected block number: got %v, want %v", n, ls.blocks.next)
		}
		parent := ls.lastHash.Or(types.LaneBlockHeaderHash{})
		result = s.cfg.Key.Sign(types.NewLaneProposal(types.NewLaneBlock(s.data.ChainID(), lane, ls.blocks.next, parent, payload)))
		ls.blocks.pushBack(result)
		ls.lastHash = utils.Some(result.Msg().Block().Header().Hash())
		ctrl.Updated()
	}
	metrics.ObserveProducedTxs(len(payload.Txs()))
	return result, nil
}

// Task inserting CommitQCs and local blocks to data state.
func (s *State) runPushPartialBlock(ctx context.Context) error {
	for n := s.First(); ; n = max(n+1, s.First()) {
		qc, err := s.fullCommitQC(ctx, n)
		if err != nil {
			if errors.Is(err, types.ErrPruned) {
				continue
			}
			return err
		}

		// Collect the blocks we have locally.
		blocks := make(map[uint64]*types.LaneBlock, len(qc.Headers()))
		for inner := range s.inner.Lock() {
			for i, h := range qc.Headers() {
				if ls, ok := inner.lanes[h.Lane()]; ok {
					// We are not expected to have all the blocks locally - only the available ones.
					if b, ok := ls.blocks.q[h.Height()]; ok {
						// We don't need to check the blocks against the headers,
						// as bad blocks will be filtered out by PushPartialBlock anyway.
						blocks[uint64(i)] = b.Msg().Block()
					}
				}
			}
		}
		if err := s.data.PushPartialBlock(ctx, qc, blocks); err != nil {
			return fmt.Errorf("s.data.PushPartialBlock(): %w", err)
		}
	}
}

// Task inserting AppQCs to data state.
func (s *State) runPushAppQC(ctx context.Context) error {
	for n := s.First(); ; n = max(n+1, s.First()) {
		appQC, err := s.appQC(ctx, n)
		if err != nil {
			if errors.Is(err, types.ErrPruned) {
				continue
			}
			return err
		}
		if err := s.data.PushAppQC(ctx, appQC); err != nil {
			return fmt.Errorf("s.data.PushAppQC(): %w", err)
		}
	}
}

func (s *State) runEvict(ctx context.Context) error {
	return s.data.Anchor().Iter(ctx, func(ctx context.Context, anchor data.Anchor) error {
		for inner, ctrl := range s.inner.Lock() {
			inner.setAnchor(anchor)
			ctrl.Updated()
		}
		return nil
	})
}

// Run runs the background tasks of the state.
func (s *State) Run(ctx context.Context) error {
	return scope.Run(ctx, func(ctx context.Context, scope scope.Scope) error {
		scope.SpawnNamed("runEvict", func() error { return s.runEvict(ctx) })
		scope.SpawnNamed("runPersist", func() error { return s.runPersist(ctx) })
		scope.SpawnNamed("runPushPartialBlock", func() error { return s.runPushPartialBlock(ctx) })
		scope.SpawnNamed("runPushAppQC", func() error { return s.runPushAppQC(ctx) })
		return nil
	})
}

// runPersist persists CommitQCs and per-lane blocks until ctx is cancelled.
func (s *State) runPersist(ctx context.Context) error {
	for ctx.Err() == nil {
		batch, err := s.collectPersistBatch(ctx)
		if err != nil {
			return err
		}

		if err := s.persisters.blocks.SyncLanes(batch.blocks); err != nil {
			return err
		}

		// 2. Persist commit-QCs and per-lane blocks in parallel.
		// Callees handle empty inputs gracefully (no-op when nothing to write/truncate).
		if err := scope.Parallel(func(ps scope.ParallelScope) error {
			ps.Spawn(func() error {
				if err := s.persisters.commitQCs.PruneAndPersist(batch.commitQCs.first, batch.commitQCs.tail); err != nil {
					return err
				}
				if t := batch.commitQCs.tail; len(t) > 0 {
					s.markCommitQCsPersisted(t[len(t)-1])
				}
				return nil
			})
			for lane, batch := range batch.blocks {
				ps.Spawn(func() error {
					if err := s.persisters.blocks.PruneAndPersist(lane, batch.first, batch.tail); err != nil {
						return err
					}
					if t := batch.tail; len(t) > 0 {
						s.setNextBlockToPersist(lane, t[len(t)-1].Msg().Block().Header().Height()+1)
					}
					return nil
				})
			}
			return nil
		}); err != nil {
			return err
		}
	}
	return ctx.Err()
}

type batch[I any, T any] struct {
	first I
	tail  []T
}

type blocksBatch = batch[types.LaneHeight, *types.Signed[*types.LaneProposal]]
type commitQCsBatch = batch[types.RoadHeight, *types.CommitQC]

// persistBatch holds the data collected under lock for one persist iteration.
type persistBatch struct {
	epoch     *types.Epoch
	blocks    map[types.LaneID]blocksBatch
	commitQCs commitQCsBatch
}

// setNextBlockToPersist sets the per-lane block persistence cursor to next.
// Called once per lane after that lane's batch has been flushed so that
// RecvBatch (and therefore voting) can unblock. Thread-safe.
func (s *State) setNextBlockToPersist(lane types.LaneID, next types.LaneHeight) {
	for inner, ctrl := range s.inner.Lock() {
		ls, ok := inner.lanes[lane]
		if !ok {
			return
		}
		if ls.nextBlockToPersist >= next {
			// setAnchor may have already advanced the cursor while this batch was on disk.
			return
		}
		ls.nextBlockToPersist = next
		ctrl.Updated()
	}
}

// markCommitQCsPersisted publishes qc as the durable tip when it is not behind
// the current tip, then refreshes ConsensusSpec.
func (s *State) markCommitQCsPersisted(qc *types.CommitQC) {
	for inner, ctrl := range s.inner.Lock() {
		if qc.Height()+1 < inner.nextCommitQCToPersist {
			// setAnchor may have jumped the empty-queue tip to the Anchor while this
			// persist batch was still on disk.
			return
		}
		inner.nextCommitQCToPersist = qc.Height() + 1
		inner.advance()
		ctrl.Updated()
	}
}

// collectPersistBatch returns the next non-empty persist batch.
func (s *State) collectPersistBatch(ctx context.Context) (*persistBatch, error) {
	for inner, ctrl := range s.inner.Lock() {
		for {
			// Pruning keeps the persistence cursor at or beyond roads.first.
			b := &persistBatch{
				blocks:    map[types.LaneID]blocksBatch{},
				commitQCs: commitQCsBatch{first: inner.roads.first},
			}
			for n := inner.nextCommitQCToPersist; n < inner.roads.next; n++ {
				b.commitQCs.tail = append(b.commitQCs.tail, inner.roads.q[n].commitQC)
			}
			nonEmpty := len(b.commitQCs.tail) > 0
			for lane, ls := range inner.lanes {
				cursor := ls.nextBlockToPersist
				bb := blocksBatch{first: ls.blocks.first}
				for n := max(cursor, ls.blocks.first); n < ls.blocks.next; n++ {
					bb.tail = append(bb.tail, ls.blocks.q[n])
				}
				b.blocks[lane] = bb
				nonEmpty = nonEmpty || len(bb.tail) > 0
			}
			if nonEmpty {
				return b, nil
			}
			if err := ctrl.Wait(ctx); err != nil {
				return nil, err
			}
		}
	}
	panic("unreachable")
}
