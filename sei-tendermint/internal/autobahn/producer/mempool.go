package producer

import (
	"context"
	"errors"
	"fmt"
	"hash/maphash"
	"time"

	abapp "github.com/sei-protocol/sei-chain/sei-tendermint/autobahn/app"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core"
	"github.com/ethereum/go-ethereum/core/txpool"
	"github.com/holiman/uint256"

	abevm "github.com/sei-protocol/sei-chain/sei-tendermint/autobahn/evm"
	"github.com/sei-protocol/sei-chain/sei-tendermint/autobahn/types"
	"github.com/sei-protocol/sei-chain/sei-tendermint/internal/autobahn/producer/metrics"
	"github.com/sei-protocol/sei-chain/sei-tendermint/libs/utils"
)

var errGasLimit = txpool.ErrGasLimit
var errOversizedData = txpool.ErrOversizedData
var errNonceTooLow = core.ErrNonceTooLow
var errNonceTooHigh = core.ErrNonceTooHigh
var errReplaceUnderpriced = txpool.ErrReplaceUnderpriced
var errAlreadyKnown = txpool.ErrAlreadyKnown
var ErrNotProducing = abevm.ErrNotProducing

type blockSpec struct {
	gasEstimated uint64
	gasWanted    uint64
	sizeBytes    uint64
	txs          [][]byte
	trackedTxs   []*pendingTx
}

func (b *blockSpec) txCount() uint64 {
	return uint64(len(b.txs))
}

// semaphoreStripe serializes callers whose sender addresses hash to the same semaphore.
type semaphoreStripe struct {
	sems []*utils.Semaphore
	seed maphash.Seed
}

func newSemaphoreStripe(size int) *semaphoreStripe {
	if size <= 0 {
		panic("semaphore stripe size must be positive")
	}
	s := &semaphoreStripe{
		sems: make([]*utils.Semaphore, size),
		seed: maphash.MakeSeed(),
	}
	for i := range s.sems {
		s.sems[i] = utils.NewSemaphore(1)
	}
	return s
}

func (s *semaphoreStripe) Acquire(ctx context.Context, addr common.Address) (func(), error) {
	stripe := maphash.Comparable(s.seed, addr) % uint64(len(s.sems))
	return s.sems[stripe].Acquire(ctx)
}

// mempool is one produce session. State.mempool publishes it; nil means idle.
type mempool struct {
	senderSem   *semaphoreStripe
	insertTxSem *utils.Semaphore // bounds InsertTx calls waiting for mempool capacity.
	inner       utils.Watch[*mempoolInner]
}

// pendingRange is a sender's pending txs in lane + mempool: nonces [first,next) and their summed maxCost.
type pendingRange struct {
	first        uint64
	next         uint64
	totalMaxCost uint256.Int
}
type pendingNonce struct {
	addr  common.Address
	nonce uint64
}

type pendingTx struct {
	pendingNonce
	hash   common.Hash
	tipCap uint256.Int
	feeCap uint256.Int
	// maxCost is the largest cost, gas limit at fee cap plus value, among the transactions held at
	// this nonce.
	maxCost uint256.Int
}

// mempoolInner is the lock-protected session state. The Watch value is fixed for
// the session; closed ends the session without replacing that pointer.
type mempoolInner struct {
	closed    bool
	epoch     *types.Epoch
	lane      types.LaneID
	first     types.LaneHeight
	next      types.LaneHeight
	blocks    map[types.LaneHeight]*blockSpec
	nextBlock *blockSpec

	pendingRanges map[common.Address]pendingRange // ranges of pending txs by sender.
	pendingTxs    map[pendingNonce]*pendingTx
}

func newMempool(epoch *types.Epoch, lane types.LaneID, n types.LaneHeight) *mempool {
	return &mempool{
		senderSem:   newSemaphoreStripe(int(types.MaxTxsPerLaneBlock)),
		insertTxSem: utils.NewSemaphore(1),
		inner: utils.NewWatch(&mempoolInner{
			epoch:         epoch,
			lane:          lane,
			first:         n,
			next:          n,
			blocks:        map[types.LaneHeight]*blockSpec{},
			nextBlock:     &blockSpec{},
			pendingRanges: map[common.Address]pendingRange{},
			pendingTxs:    map[pendingNonce]*pendingTx{},
		}),
	}
}

// setPendingRange stores addr's pending range, dropping it once empty.
func (m *mempoolInner) setPendingRange(addr common.Address, r pendingRange) {
	if r.first == r.next {
		delete(m.pendingRanges, addr)
		return
	}
	m.pendingRanges[addr] = r
}

func (m *mempoolInner) IsFull() bool {
	return uint64(m.next-m.first) >= m.epoch.Params().LaneBufferCap() && m.nextBlock.txCount() > 0
}

func (m *mempoolInner) CanSealBlock() bool {
	return uint64(m.next-m.first) < m.epoch.Params().LaneBufferCap() && m.nextBlock.txCount() > 0
}

func (m *mempoolInner) SealBlock() {
	m.blocks[m.next] = m.nextBlock
	m.next += 1
	m.nextBlock = &blockSpec{}
}

func (s *State) EvmNextPendingNonce(addr common.Address) uint64 {
	mp, ok := s.mempool.Load().Get()
	if !ok {
		return s.app.EvmNonce(addr)
	}
	var mr utils.Option[pendingRange]
	for m := range mp.inner.Lock() {
		mr = utils.MapAt(m.pendingRanges, addr)
	}
	appNonce := s.app.EvmCommittedNonce(addr)
	if r, ok := mr.Get(); ok && r.first <= appNonce && appNonce <= r.next {
		return r.next
	}
	return appNonce
}

// Removes txs from mempool assigned to lane blocks <n.
func (s *State) pruneMempool(mp *mempool, n types.LaneHeight) {
	for m, ctrl := range mp.inner.Lock() {
		if m.closed || n < m.first {
			return
		}
		ctrl.Updated()
		for m.first < min(n, m.next) {
			b := m.blocks[m.first]
			delete(m.blocks, m.first)
			m.first += 1
			for _, tx := range b.trackedTxs {
				if m.pendingTxs[tx.pendingNonce] == tx {
					delete(m.pendingTxs, tx.pendingNonce)
					if r, ok := m.pendingRanges[tx.addr]; ok && r.first == tx.nonce {
						r.first += 1
						r.totalMaxCost.Sub(&r.totalMaxCost, &tx.maxCost)
						m.setPendingRange(tx.addr, r)
					}
				}
			}
		}
		// Another producer using the same validator key can advance execution beyond
		// this mempool's head. We handle it gracefully here and skip those heights
		// in both cursors to avoid gaps. avail.State will protest that the next produced block
		// has different number than expected but that WAI.
		m.first = max(m.first, n)
		m.next = max(m.next, n)
	}
}

// WaitForMempool waits until an active produce session is available or ctx is canceled.
func (s *State) WaitForMempool(ctx context.Context) error {
	_, err := s.mempool.Wait(ctx, func(mp utils.Option[*mempool]) bool { return mp.IsPresent() })
	return err
}

// checkTx runs the app CheckTx for tx, holding one of cfg.MaxConcurrentCheckTx permits
// for the duration of the call. Waiting for a permit is cancelled with ctx.
func (s *State) checkTx(ctx context.Context, tx abevm.EvmTx) (abapp.CheckTxResp, error) {
	start := time.Now()
	release, err := s.checkTxSem.Acquire(ctx)
	metrics.ObserveCheckTxWait(time.Since(start))
	if err != nil {
		return abapp.CheckTxResp{}, err
	}
	defer release()
	return s.app.CheckTx(tx)
}

// gethIsUnderpriced reports whether a replacement fee fails geth's 10% bump rule.
func gethIsUnderpriced(old, new *uint256.Int) bool {
	if !old.Lt(new) {
		return true
	}
	// delta >= floor(old/10) is equivalent to delta*10 + 9 >= old.
	// Overflow in either operation makes the replacement sufficiently priced.
	var bump uint256.Int
	bump.Sub(new, old)
	if _, overflow := bump.MulOverflow(&bump, uint256.NewInt(10)); overflow {
		return false
	}
	_, overflow := bump.AddOverflow(&bump, uint256.NewInt(9))
	return !overflow && bump.Lt(old)
}

func (s *State) epochParams() *types.EpochParams {
	return s.consensus.Avail().ConsensusSpec().Load().Epoch.Params()
}

// InsertTx inserts tx into the mempool, waiting for capacity when full.
// Concurrent calls waiting for capacity are admitted in arrival order.
func (s *State) InsertTx(ctx context.Context, tx abevm.EvmTxRaw) (err error) {
	defer func() {
		metrics.Global.InsertsAt(insertTxResult(err)).Add(1)
	}()
	mp, ok := s.mempool.Load().Get()
	if !ok {
		return ErrNotProducing
	}
	if tx.Size() > types.MaxTxsBytesPerLaneBlock {
		return errOversizedData
	}
	gasWanted := tx.Gas()
	if gasWanted > s.epochParams().MaxGasWanted() {
		return errGasLimit
	}
	tipCap := tx.GasTipCap()
	feeCap := tx.GasFeeCap()
	// Serialize the insertions by sender.
	senderWaitStart := time.Now()
	release, err := mp.senderSem.Acquire(ctx, tx.Sender())
	metrics.ObserveSenderWait(time.Since(senderWaitStart))
	if err != nil {
		return err
	}
	defer release()
	var mr utils.Option[pendingRange]
	var previous utils.Option[pendingTx]
	// IMPORTANT: first snapshot the sender's pending range THEN let CheckTx read the sender's state.
	// Otherwise a pending tx could execute and be pruned between the read and the snapshot, and its
	// nonce and cost would be in neither.
	for m := range mp.inner.Lock() {
		// Read the current range of pending txs.
		if r, ok := m.pendingRanges[tx.Sender()]; ok {
			mr = utils.Some(r)
		}
		if oldTx, ok := m.pendingTxs[pendingNonce{tx.Sender(), tx.Nonce()}]; ok {
			previous = utils.Some(*oldTx)
		}
	}
	// Verify new tx against the chain state.
	resp, err := s.checkTx(ctx, tx.EvmTx())
	if err != nil {
		return err
	}
	// Check the estimated gas.
	gasEstimated := resp.GasEstimated
	if gasEstimated < minTxGas || gasEstimated > gasWanted {
		gasEstimated = gasWanted
	}
	if gasEstimated > s.epochParams().MaxGas() {
		return errGasLimit
	}
	c := &candidateTx{tx: tx, pending: mr, resp: resp}
	// If app nonce is outside of the pending range, reset the pending range (tracking has derailed).
	r, ok := mr.Get()
	if !ok || resp.CommittedNonce < r.first || r.next < resp.CommittedNonce {
		r = pendingRange{first: resp.CommittedNonce, next: resp.CommittedNonce}
	}
	// If the new tx is outside of the pending range, we cannot insert.
	if tx.Nonce() < resp.CommittedNonce {
		return errNonceTooLow
	}
	if r.next < tx.Nonce() {
		return errNonceTooHigh
	}
	// Only transactions inside the current range are duplicates or replacements.
	if oldTx, ok := previous.Get(); ok && tx.Nonce() < r.next {
		if oldTx.hash == tx.Hash() {
			return errAlreadyKnown
		}
		if gethIsUnderpriced(&oldTx.tipCap, &tipCap) || gethIsUnderpriced(&oldTx.feeCap, &feeCap) {
			return errReplaceUnderpriced
		}
	}
	capacityWaitStart := time.Now()
	// In case there are many concurrent insertTx calls waiting for capacity,
	// it gets CPU heavy to wake all of them every time mempool gets updated.
	// Therefore we guard the inner mutex with a semaphore which wakes 1 task at a time.
	// It is ok, because all waiting insertTx calls wait on exactly the same condition (capacity).
	release, err = mp.insertTxSem.Acquire(ctx)
	if err != nil {
		return err
	}
	defer release()
	for m, ctrl := range mp.inner.Lock() {
		if err := ctrl.WaitUntil(ctx, func() bool { return m.closed || !m.IsFull() }); err != nil {
			return err
		}
		metrics.ObserveCapacityWait(time.Since(capacityWaitStart))
		if m.closed {
			return ErrNotProducing
		}
		// Prune what the state CheckTx read rules out, even if tx is refused below.
		prunedCost := m.pruneCommittedOrDiverged(c)
		// Take up what pruning since the snapshot left of the range. When nothing is left, the range is
		// empty at r.next: past the snapshotted txs, which hold their nonces even if pruned, or at the
		// committed nonce after a reset.
		r = utils.MapAt(m.pendingRanges, tx.Sender()).Or(pendingRange{first: r.next, next: r.next})
		// If this tx is overriding the old one, check that old one was not pruned yet.
		// We already checked the fee caps, and since we are serializing txs from each sender, we don't need to recheck.
		if tx.Nonce() < r.first {
			return errNonceTooLow
		}
		key := pendingNonce{addr: tx.Sender(), nonce: tx.Nonce()}
		var replaced utils.Option[*pendingTx]
		if key.nonce < r.next {
			replaced = utils.Some(m.pendingTxs[key])
		}
		if err := c.checkCoveredByBalance(prunedCost, replaced); err != nil {
			return err
		}

		// An epoch change can shrink the gas limits after the unlocked fast-reject; this check and the `<=` guards below keep nextBlock within the current epoch's limits.
		params := m.epoch.Params()
		if gasWanted > params.MaxGasWanted() || gasEstimated > params.MaxGas() {
			return errGasLimit
		}
		// If any limit would be exceeded, then construct a payload.
		// Note that we use subtraction in a way avoiding arithmetic overflows.
		ok := m.nextBlock.txCount() < params.MaxTxs()
		ok = ok && types.MaxTxsBytesPerLaneBlock-m.nextBlock.sizeBytes >= tx.Size()
		ok = ok && m.nextBlock.gasWanted <= params.MaxGasWanted() && params.MaxGasWanted()-m.nextBlock.gasWanted >= gasWanted
		ok = ok && m.nextBlock.gasEstimated <= params.MaxGas() && params.MaxGas()-m.nextBlock.gasEstimated >= gasEstimated
		if !ok {
			m.SealBlock()
		}
		if m.nextBlock.txCount() == 0 {
			// We notify that we start a new block.
			ctrl.Updated()
		}

		b := m.nextBlock
		b.gasEstimated += gasEstimated
		b.gasWanted += tx.Gas()
		b.sizeBytes += tx.Size()
		b.txs = append(b.txs, tx.Raw())
		if p, ok := replaced.Get(); ok {
			// Replacements share the original occurrence's lifetime and are sequenced best effort.
			// Either may execute, so p keeps the larger cost.
			increase := c.pendingCostIncrease(replaced)
			p.hash, p.tipCap, p.feeCap = tx.Hash(), tipCap, feeCap
			p.maxCost.Add(&p.maxCost, &increase)
			r.totalMaxCost.Add(&r.totalMaxCost, &increase)
		} else {
			p := &pendingTx{
				pendingNonce: key,
				hash:         tx.Hash(),
				tipCap:       tipCap,
				feeCap:       feeCap,
				maxCost:      tx.Cost(),
			}
			m.pendingTxs[key] = p
			r.next += 1
			r.totalMaxCost.Add(&r.totalMaxCost, &p.maxCost)
			b.trackedTxs = append(b.trackedTxs, p)
		}
		m.pendingRanges[key.addr] = r
	}
	return nil
}

// insertTxResult returns the metric label for an insertion outcome.
func insertTxResult(err error) string {
	switch {
	case errors.Is(err, errGasLimit):
		return "gas_limit"
	case errors.Is(err, errOversizedData):
		return "oversized_data"
	case errors.Is(err, ErrNotProducing):
		return "not_producing"
	case errors.Is(err, errAlreadyKnown):
		return "already_known"
	case errors.Is(err, errReplaceUnderpriced):
		return "underpriced"
	case errors.Is(err, errNonceTooLow):
		return "nonce_too_low"
	case errors.Is(err, errNonceTooHigh):
		return "nonce_too_high"
	case errors.Is(err, core.ErrInsufficientFunds):
		return "insufficient_funds"
	case errors.Is(err, abevm.ErrTxRejected):
		return "rejected"
	case err != nil:
		return "error"
	default:
		return "ok"
	}
}

// waitForPayload returns the next sealed payload, waiting for transactions and the epoch interval.
func (mp *mempool) waitForPayload(ctx context.Context, n types.LaneHeight) (*types.Payload, error) {
	for m, ctrl := range mp.inner.Lock() {
		epoch := m.epoch
		timeout := epoch.Params().RoadInterval()
		// Capacity waits and the production interval are additive to avoid almost empty blocks.
		_ = utils.WithTimeout(ctx, timeout, func(ctx context.Context) error {
			return ctrl.WaitUntil(ctx, func() bool { return n < m.next })
		})
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		if err := ctrl.WaitUntil(ctx, func() bool {
			return n < m.next || (n == m.next && m.CanSealBlock())
		}); err != nil {
			return nil, err
		}
		if n == m.next {
			m.SealBlock()
			ctrl.Updated()
		}
		if n < m.first {
			// Mempool retains blocks until execution, which follows inclusion in the lane.
			return nil, fmt.Errorf("mempool mismatched block production")
		}
		b := m.blocks[n]
		payload, err := types.PayloadBuilder{
			CreatedAt:         time.Now(),
			TotalGasWanted:    b.gasWanted,
			TotalGasEstimated: b.gasEstimated,
			Txs:               b.txs,
		}.Build()
		if err != nil {
			// The mempool constructs blocks from correctly sized data.
			panic(fmt.Errorf("PayloadBuilder{}.Build(): %w", err))
		}
		return payload, nil
	}
	panic("unreachable")
}
