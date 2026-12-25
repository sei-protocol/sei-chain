package producer

import (
	"context"
	"time"

	"github.com/holiman/uint256"

	abevm "github.com/sei-protocol/sei-chain/sei-tendermint/autobahn/evm"
	"github.com/sei-protocol/sei-chain/sei-tendermint/autobahn/types"
	"github.com/sei-protocol/sei-chain/sei-tendermint/internal/autobahn/producer/metrics"
	"github.com/sei-protocol/sei-chain/sei-tendermint/libs/utils"
)

// txTotals sums what transactions take of a lane block's limits, and what they cost their sender.
type txTotals struct {
	count, size, gasWanted, gasEstimated uint64
	cost                                 uint256.Int
}

func (t *txTotals) add(tx abevm.EvmTxRaw, gasEstimated uint64) {
	cost := tx.Cost()
	t.count++
	t.size += tx.Size()
	t.gasWanted += tx.Gas()
	t.gasEstimated += gasEstimated
	t.cost.Add(&t.cost, &cost)
}

// fitsAfter reports whether a lane block holding b has room for t under params.
func (t *txTotals) fitsAfter(b *blockSpec, params *types.EpochParams) bool {
	return b.txCount()+t.count <= params.MaxTxs() &&
		b.sizeBytes+t.size <= types.MaxTxsBytesPerLaneBlock &&
		b.gasWanted+t.gasWanted <= params.MaxGasWanted() &&
		b.gasEstimated+t.gasEstimated <= params.MaxGas()
}

// InsertBatch inserts txs, one sender's PQ batch in nonce order, into a single lane block, or none of them. A
// batch only extends its sender's pending transactions: it cannot replace any. It waits for capacity when the
// mempool is full.
func (s *State) InsertBatch(ctx context.Context, txs []abevm.EvmTxRaw) (err error) {
	defer func() {
		metrics.Global.InsertsAt(insertTxResult(err)).Add(int64(len(txs)))
	}()
	mp, ok := s.mempool.Load().Get()
	if !ok {
		return ErrNotProducing
	}
	first := txs[0]
	senderWaitStart := time.Now()
	release, err := mp.senderSem.Acquire(ctx, first.Sender())
	metrics.ObserveSenderWait(time.Since(senderWaitStart))
	if err != nil {
		return err
	}
	defer release()
	// As in InsertTx, the pending range is read before CheckTx reads the sender's state.
	var pending utils.Option[pendingRange]
	known := false
	for m := range mp.inner.Lock() {
		pending = utils.MapAt(m.pendingRanges, first.Sender())
		held, ok := m.pendingTxs[pendingNonce{first.Sender(), first.Nonce()}]
		known = ok && held.hash == first.Hash()
	}
	var totals txTotals
	var resp abevm.CheckTxResp
	for i, tx := range txs {
		checked, err := s.checkTx(ctx, tx.EvmTx())
		if err != nil {
			return err
		}
		if i == 0 {
			resp = checked
		}
		gasEstimated := checked.GasEstimated
		if gasEstimated < minTxGas || gasEstimated > tx.Gas() {
			gasEstimated = tx.Gas()
		}
		totals.add(tx, gasEstimated)
	}
	c := &candidateTx{tx: first, pending: pending, resp: resp}
	r, ok := pending.Get()
	if !ok || resp.CommittedNonce < r.first || r.next < resp.CommittedNonce {
		r = pendingRange{first: resp.CommittedNonce, next: resp.CommittedNonce}
	}
	switch {
	case first.Nonce() < resp.CommittedNonce:
		return errNonceTooLow
	case first.Nonce() > r.next:
		return errNonceTooHigh
	case first.Nonce() < r.next && known:
		return errAlreadyKnown
	case first.Nonce() < r.next:
		return errReplaceUnderpriced
	}
	capacityWaitStart := time.Now()
	releaseInsert, err := mp.insertTxSem.Acquire(ctx)
	if err != nil {
		return err
	}
	defer releaseInsert()
	for m, ctrl := range mp.inner.Lock() {
		if err := ctrl.WaitUntil(ctx, func() bool { return m.closed || !m.IsFull() }); err != nil {
			return err
		}
		metrics.ObserveCapacityWait(time.Since(capacityWaitStart))
		if m.closed {
			return ErrNotProducing
		}
		prunedCost := m.pruneCommittedOrDiverged(c)
		if err := c.checkCostCovered(prunedCost, totals.cost, "batch cost"); err != nil {
			return err
		}
		params := m.epoch.Params()
		if !totals.fitsAfter(&blockSpec{}, params) {
			return errGasLimit
		}
		if !totals.fitsAfter(m.nextBlock, params) {
			m.SealBlock()
		}
		if m.nextBlock.txCount() == 0 {
			ctrl.Updated()
		}
		m.appendBatch(txs, &totals, utils.MapAt(m.pendingRanges, first.Sender()).Or(pendingRange{first: r.next, next: r.next}))
	}
	return nil
}

// appendBatch adds txs, which take totals and extend their sender's pending range r, to the next lane block.
func (m *mempoolInner) appendBatch(txs []abevm.EvmTxRaw, totals *txTotals, r pendingRange) {
	b := m.nextBlock
	b.gasEstimated += totals.gasEstimated
	b.gasWanted += totals.gasWanted
	b.sizeBytes += totals.size
	for _, tx := range txs {
		p := &pendingTx{
			pendingNonce: pendingNonce{addr: tx.Sender(), nonce: tx.Nonce()},
			hash:         tx.Hash(),
			tipCap:       tx.GasTipCap(),
			feeCap:       tx.GasFeeCap(),
			maxCost:      tx.Cost(),
		}
		m.pendingTxs[p.pendingNonce] = p
		b.txs = append(b.txs, tx.Raw())
		b.trackedTxs = append(b.trackedTxs, p)
		r.next++
	}
	r.totalMaxCost.Add(&r.totalMaxCost, &totals.cost)
	m.pendingRanges[txs[0].Sender()] = r
}
