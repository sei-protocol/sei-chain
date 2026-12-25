package producer

import (
	"fmt"

	"github.com/ethereum/go-ethereum/core"
	"github.com/holiman/uint256"

	abevm "github.com/sei-protocol/sei-chain/sei-tendermint/autobahn/evm"
	"github.com/sei-protocol/sei-chain/sei-tendermint/libs/utils"
)

// candidateTx is a transaction ready for the mempool lock: what admission learned about it before
// taking the lock.
type candidateTx struct {
	tx abevm.EvmTxRaw
	// pending is its sender's pending range from before the application read the sender's state.
	pending utils.Option[pendingRange]
	resp    abevm.CheckTxResp
}

// pendingCostIncrease returns how much c adds to its sender's pending cost: its cost, or, when it
// replaces a pending transaction, how far its cost exceeds that one's, since either may execute.
func (c *candidateTx) pendingCostIncrease(replaced utils.Option[*pendingTx]) uint256.Int {
	cost := c.tx.Cost()
	p, ok := replaced.Get()
	if !ok {
		return cost
	}
	var increase uint256.Int
	if p.maxCost.Lt(&cost) {
		increase.Sub(&cost, &p.maxCost)
	}
	return increase
}

// pruneCommittedOrDiverged removes from c's sender's pending range the transactions below the
// committed nonce c's CheckTx read, or the whole range when that nonce is below c.pending. It returns
// their summed maxCost.
func (m *mempoolInner) pruneCommittedOrDiverged(c *candidateTx) uint256.Int {
	var prunedCost uint256.Int
	snapshot, ok := c.pending.Get()
	if !ok {
		return prunedCost
	}
	addr := c.tx.Sender()
	r, ok := m.pendingRanges[addr]
	if !ok {
		return prunedCost
	}
	// A transaction below the committed nonce executed, or another one used its nonce, so the balance
	// read with that nonce reflects it.
	end := min(c.resp.CommittedNonce, r.next)
	// A committed nonce below the snapshot means the transactions that were to use the nonces in
	// between were pruned without using them. The range then executes only if another lane's block uses
	// those nonces before its own blocks run, which this mempool does not see, so the whole range is
	// pruned and stops counting even though it may still execute and spend the balance. The stored range
	// does not tell divergence apart: a transaction pruned while CheckTx ran also leaves it starting
	// above the committed nonce.
	if c.resp.CommittedNonce < snapshot.first {
		end = r.next
	}
	for ; r.first < end; r.first++ {
		key := pendingNonce{addr: addr, nonce: r.first}
		prunedCost.Add(&prunedCost, &m.pendingTxs[key].maxCost)
		delete(m.pendingTxs, key)
	}
	r.totalMaxCost.Sub(&r.totalMaxCost, &prunedCost)
	m.setPendingRange(addr, r)
	return prunedCost
}

// checkCoveredByBalance refuses c when its sender's balance does not cover what c adds to the
// sender's pending cost on top of the pending cost that balance does not reflect yet. prunedCost is
// the cost pruneCommittedOrDiverged removed for c.
func (c *candidateTx) checkCoveredByBalance(prunedCost uint256.Int, replaced utils.Option[*pendingTx]) error {
	added := "tx cost"
	if replaced.IsPresent() {
		added = "tx bumped"
	}
	return c.checkCostCovered(prunedCost, c.pendingCostIncrease(replaced), added)
}

// checkCostCovered refuses increase, described by added, on top of c's sender's pending cost, for
// checkCoveredByBalance.
func (c *candidateTx) checkCostCovered(prunedCost, increase uint256.Int, added string) error {
	balance := c.resp.SenderBalance
	// The pending cost is the snapshot's: inserts from a sender are serialized, so nothing was added to
	// its range since. A transaction pruned before the snapshot is in the balance already, while one
	// pruned since still counts, since it may have executed after the balance was read.
	//
	// prunedCost comes off it. A transaction below the committed nonce executed, or another used its
	// nonce, so the balance reflects it, and counting it again would refuse the sender's new transactions
	// until pruning caught up. A diverged range is not in the balance, and spends from it only if
	// another lane uses the nonces it waits on first; that case is accepted, as this mempool does not see
	// other lanes.
	var pending uint256.Int
	if r, ok := c.pending.Get(); ok {
		pending.Sub(&r.totalMaxCost, &prunedCost)
	}
	var need uint256.Int
	_, overflow := need.AddOverflow(&pending, &increase)
	if overflow || balance.Lt(&need) {
		return fmt.Errorf("%w: balance %s, queued cost %s, %s %s", core.ErrInsufficientFunds, balance.Dec(), pending.Dec(), added, increase.Dec())
	}
	return nil
}
