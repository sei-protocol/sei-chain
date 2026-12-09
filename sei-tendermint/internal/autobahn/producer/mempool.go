package producer

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core"
	"github.com/holiman/uint256"

	abevm "github.com/sei-protocol/sei-chain/sei-tendermint/autobahn/evm"
	"github.com/sei-protocol/sei-chain/sei-tendermint/autobahn/types"
	"github.com/sei-protocol/sei-chain/sei-tendermint/internal/autobahn/producer/metrics"
	"github.com/sei-protocol/sei-chain/sei-tendermint/libs/utils"
	"github.com/sei-protocol/sei-chain/sei-tendermint/libs/utils/deque"
	"github.com/sei-protocol/sei-chain/sei-tendermint/libs/utils/im"
)

var errTooLarge = errors.New("transaction too large")
var errBadNonce = errors.New("bad nonce")

// errAlreadyKnown indicates a transaction held in its sender's current nonce range.
var errAlreadyKnown = errors.New("already known") // Match geth's txpool.ErrAlreadyKnown for Ethereum clients.
var ErrNotProducing = errors.New("not producing")

type pendingTx struct {
	addr         common.Address
	nonceRangeID nonceRangeID
	cost         uint256.Int
	authorities  []common.Address
}

func (r *nonceRange) Len() uint64 { return r.next - r.first }

type blockSpec struct {
	gasEstimated uint64
	gasWanted    uint64
	sizeBytes    uint64
	rawTxs       [][]byte
	txs          []*pendingTx
}

// mempool is one produce session. State.mempool publishes it; nil means idle.
type mempool struct {
	inner utils.Watch[*mempoolInner]
}

// Incarnation of nonceRange of pending txs.
// Tx with the same nonce can be inserted multiple times
// when pending tx get invalidated, but each one will be
// added to a nonceRange with different ID.
type nonceRangeID uint64

// range [first,next) of pending txs in lane + mempool
type nonceRange struct {
	id     nonceRangeID
	first  uint64
	next   uint64
	hashes deque.Deque[common.Hash]
}

type nonceRangeSnapshot struct {
	id     nonceRangeID
	first  uint64
	next   uint64
	hashes im.Slice[common.Hash]
}

// Snapshot returns the current nonce range with read-only transaction hashes.
func (r *nonceRange) Snapshot() nonceRangeSnapshot {
	return nonceRangeSnapshot{
		id: r.id, first: r.first, next: r.next,
		hashes: r.hashes.Snapshot(),
	}
}

// mempoolInner is the lock-protected session state. The Watch value is fixed for
// the session; closed ends the session without replacing that pointer.
type mempoolInner struct {
	closed           bool
	capacity         uint64
	lane             types.LaneID
	first            types.LaneHeight
	next             types.LaneHeight
	blocks           map[types.LaneHeight]*blockSpec
	nextBlock        *blockSpec
	nextNonceRangeID nonceRangeID
	evmNonces        map[common.Address]*nonceRange // ranges of pending txs by sender.
	accounts         map[common.Address]*account
}

func newMempool(capacity uint64, lane types.LaneID, n types.LaneHeight) *mempool {
	return &mempool{
		inner: utils.NewWatch(&mempoolInner{
			capacity:  capacity,
			lane:      lane,
			first:     n,
			next:      n,
			blocks:    map[types.LaneHeight]*blockSpec{},
			nextBlock: &blockSpec{},
			evmNonces: map[common.Address]*nonceRange{},
			accounts:  map[common.Address]*account{},
		}),
	}
}

func (m *mempoolInner) IsFull() bool {
	return uint64(m.next-m.first) >= m.capacity && len(m.nextBlock.txs) > 0
}

func (m *mempoolInner) CanSealBlock() bool {
	return uint64(m.next-m.first) < m.capacity && len(m.nextBlock.txs) > 0
}

func (m *mempoolInner) SealBlock() {
	m.blocks[m.next] = m.nextBlock
	m.next += 1
	m.nextBlock = &blockSpec{}
}

func (m *mempool) pendingNonces(addr common.Address) utils.Option[nonceRangeSnapshot] {
	for inner := range m.inner.Lock() {
		if r, ok := inner.evmNonces[addr]; ok {
			return utils.Some(r.Snapshot())
		}
	}
	return utils.None[nonceRangeSnapshot]()
}

// Verifies if tx is a valid next tx for this nonceRange.
func (r nonceRangeSnapshot) VerifyNext(tx abevm.EvmTx) error {
	n := tx.Nonce()
	if r.first <= n && n < r.next {
		if r.hashes.At(int(n-r.first)) == tx.Hash() { //nolint:gosec // G115: the offset is below the hash slice length, which fits in int.
			return errAlreadyKnown
		}
	}
	if r.next != n {
		return fmt.Errorf("%w: got %v, want %v", errBadNonce, tx.Nonce(), r.next)
	}
	return nil
}

func (s *State) evmNextPendingNonce(m *mempool, addr common.Address) nonceRangeSnapshot {
	// IMPORTANT: first snapshot the pending nonces THEN query app nonce.
	// There would be a race condition otherwise.
	pendingNonces := m.pendingNonces(addr)
	return m.nextNonces(addr, pendingNonces, s.app.EvmCommittedNonce(addr))
}

// nextNonces returns the nonce range a sender's next transaction must extend, from pending, the
// sender's pending nonces, and appNonce, its committed nonce read after pending was snapshotted.
// It resets the sender's pending nonces when they leave a gap after appNonce.
func (m *mempool) nextNonces(addr common.Address, pending utils.Option[nonceRangeSnapshot], appNonce uint64) nonceRangeSnapshot {
	// The committed nonce may trail the last finalized block, but never a pruned one: a lane block
	// is pruned only once its AppHash is pushed, which follows its commit.
	pendingNonces, ok := pending.Get()
	if !ok {
		// no pending txs.
		return nonceRangeSnapshot{first: appNonce, next: appNonce}
	}
	if pendingNonces.first <= appNonce {
		// pending txs and no gap.
		return pendingNonces
	}
	// Nonce gap detected, invalidate pending nonces.
	for inner, ctrl := range m.inner.Lock() {
		// Check ID, since pending nonces could have been invalidated by a concurrent call.
		if got, ok := inner.evmNonces[addr]; ok && got.id == pendingNonces.id {
			delete(inner.evmNonces, addr)
			ctrl.Updated()
		}
	}
	return nonceRangeSnapshot{first: appNonce, next: appNonce}
}

func (s *State) EvmNextPendingNonce(addr common.Address) uint64 {
	mp, ok := s.mempool.Load().Get()
	if !ok {
		return s.app.EvmNonce(addr)
	}
	return s.evmNextPendingNonce(mp, addr).next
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
			for _, tx := range b.txs {
				m.removeFromAccounts(tx)
				// evmNonces entry could be overridden in case
				// pending txs were invalidated, and new pending txs were added.
				if r, ok := m.evmNonces[tx.addr]; ok && r.id == tx.nonceRangeID {
					// blocks are constructed in nonce order, so
					// nonce of tx is tx.nonceRange.first at this point.
					r.first += 1
					r.hashes.PopFront()
					if r.Len() == 0 {
						delete(m.evmNonces, tx.addr)
					}
				}
			}
		}
		// n > m.next shouldn't really happen,
		// because local mempool is the only source of local lane blocks,
		// but we handle it gracefully anyway.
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
func (s *State) checkTx(ctx context.Context, tx abevm.EvmTx) (abevm.AdmittedTx, error) {
	start := time.Now()
	release, err := s.checkTxSem.Acquire(ctx)
	metrics.ObserveCheckTxWait(time.Since(start))
	if err != nil {
		return abevm.AdmittedTx{}, err
	}
	defer release()
	return s.app.CheckTx(tx)
}

// committedNonce returns addr's committed nonce, from the state CheckTx read addr's balance from when
// resp reports one.
func (s *State) committedNonce(addr common.Address, resp abevm.AdmittedTx) uint64 {
	// Reading the nonce again could see a later block than the balance did: one that moved the
	// balance away and advanced the nonce to that of a transaction it no longer covers.
	if state, ok := resp.SenderState.Get(); ok {
		return state.Nonce
	}
	return s.app.EvmCommittedNonce(addr)
}

// shardCommittee returns the committee whose shards the router sends senders' transactions to.
func (s *State) shardCommittee() *types.Committee {
	return s.consensus.Data().Anchor().Load().NextHeightEpoch().Committee()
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
		return errTooLarge
	}
	// IMPORTANT: first snapshot the sender's account and pending nonces THEN let CheckTx read the
	// sender's state. There would be a race condition otherwise.
	addr := tx.Sender()
	seen := mp.pinAccount(addr)
	defer mp.unpinAccount(addr)
	pendingNonces := mp.pendingNonces(addr)
	resp, err := s.checkTx(ctx, tx.EvmTx())
	if err != nil {
		return err
	}

	gasWanted := tx.Gas()
	if gasWanted > s.cfg.MaxGasWantedPerBlock {
		return errTooLarge
	}
	// Normalize the gas estimate.
	gasEstimated := resp.GasEstimated
	if gasEstimated < minTxGas || gasEstimated > gasWanted {
		gasEstimated = gasWanted
	}
	if gasEstimated > s.cfg.MaxGasEstimatedPerBlock {
		return errTooLarge
	}
	c, err := newCandidate(tx, seen, resp, s.shardCommittee)
	if err != nil {
		return err
	}

	// Quick check the evm pending nonce.
	// It has a side effect of resetting the pending nonce, if gap is detected.
	if err := mp.nextNonces(addr, pendingNonces, s.committedNonce(addr, resp)).VerifyNext(tx.EvmTx()); err != nil {
		return err
	}
	// Rate limiting for incoming transactions.
	// This is lane throughput throttling, so it comes after tx validation.
	// Also it is TESTONLY feature as of today, noop in prod.
	if err := s.insertTxLimiter.Wait(ctx); err != nil {
		return err
	}
	capacityWaitStart := time.Now()
	// In case there are many concurrent insertTx calls waiting for capacity,
	// it gets CPU heavy to wake all of them every time mempool gets updated.
	// Therefore we guard the inner mutex with a semaphore which wakes 1 task at a time.
	// It is ok, because all waiting insertTx calls wait on exactly the same condition (capacity).
	release, err := s.insertTxSem.Acquire(ctx)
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
		// Verify the nonce again under lock.
		// Here we have a race condition between app execution and evmNonces updates.
		// This is fine, as our pending nonce tracking is always consistent,
		// and converges to correct state if sender's txs are submitted sequentially in nonce order.
		r, hasRange := m.evmNonces[addr]
		if hasRange {
			if err := r.Snapshot().VerifyNext(tx.EvmTx()); err != nil {
				return err
			}
		}
		if err := m.checkAccounts(c); err != nil {
			return err
		}
		if hasRange {
			r.next += 1
		} else {
			r = &nonceRange{id: m.nextNonceRangeID, first: tx.Nonce(), next: tx.Nonce() + 1}
			m.evmNonces[addr] = r
			m.nextNonceRangeID += 1
		}
		r.hashes.PushBack(tx.Hash())
		m.addToAccounts(c)
		// If any limit would be exceeded, then construct a payload.
		// Note that we use subtraction in a way avoiding arithmetic overflows.
		ok := s.cfg.maxTxsPerBlock()-uint64(len(m.nextBlock.txs)) >= 1
		ok = ok && types.MaxTxsBytesPerLaneBlock-m.nextBlock.sizeBytes >= tx.Size()
		ok = ok && s.cfg.MaxGasWantedPerBlock-m.nextBlock.gasWanted >= gasWanted
		ok = ok && s.cfg.MaxGasEstimatedPerBlock-m.nextBlock.gasEstimated >= gasEstimated
		if !ok {
			m.SealBlock()
		}
		if len(m.nextBlock.txs) == 0 {
			// We notify that we start a new block.
			ctrl.Updated()
		}

		b := m.nextBlock
		b.gasEstimated += gasEstimated
		b.gasWanted += tx.Gas()
		b.sizeBytes += tx.Size()
		b.rawTxs = append(b.rawTxs, tx.Raw())
		p := &pendingTx{
			addr:         addr,
			nonceRangeID: r.id,
			cost:         c.cost,
			authorities:  c.authorities,
		}
		b.txs = append(b.txs, p)
	}
	return nil
}

// insertTxResult returns the metric label for an insertion outcome.
func insertTxResult(err error) string {
	switch {
	case errors.Is(err, errTooLarge):
		return "too_large"
	case errors.Is(err, ErrNotProducing):
		return "not_producing"
	case errors.Is(err, errAlreadyKnown):
		return "already_known"
	case errors.Is(err, errBadNonce):
		return "bad_nonce"
	case errors.Is(err, core.ErrInsufficientFunds):
		return "insufficient_funds"
	case errors.Is(err, errInflightTxLimitReached),
		errors.Is(err, errDelegatedTxTooLarge),
		errors.Is(err, errAuthorityReserved),
		errors.Is(err, errAuthorityInOtherShard):
		return "delegation_limit"
	case errors.Is(err, abevm.ErrTxRejected):
		return "rejected"
	case err != nil:
		return "error"
	default:
		return "ok"
	}
}
