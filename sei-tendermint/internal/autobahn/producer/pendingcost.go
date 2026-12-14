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

// retireSettledTxs removes from c's sender's pending range the transactions that the state c's
// CheckTx read rules out: those below its committed nonce, or the whole range when that nonce is below
// c.pending. It returns their summed maxCost.
func (m *mempoolInner) retireSettledTxs(c *candidateTx) uint256.Int {
	var retired uint256.Int
	snapshot, ok := c.pending.Get()
	if !ok {
		return retired
	}
	addr := c.tx.Sender()
	r, ok := m.pendingRanges[addr]
	if !ok {
		return retired
	}
	// A transaction below the committed nonce executed, or another one used its nonce, so the balance
	// read with that nonce reflects it.
	end := min(c.resp.CommittedNonce, r.next)
	// A committed nonce below the snapshot means the transactions that were to use the nonces in
	// between were pruned without using them, so in this lane the whole range fails on its nonces. The
	// stored range does not tell this apart: a transaction pruned while CheckTx ran also leaves it
	// starting above the committed nonce.
	if c.resp.CommittedNonce < snapshot.first {
		end = r.next
	}
	for ; r.first < end; r.first++ {
		key := pendingNonce{addr: addr, nonce: r.first}
		if p, ok := m.pendingTxs[key]; ok {
			retired.Add(&retired, &p.maxCost)
			delete(m.pendingTxs, key)
		}
	}
	r.cost.Sub(&r.cost, &retired)
	m.setPendingRange(addr, r)
	return retired
}

// checkCoveredByBalance refuses c when what it adds to its sender's pending cost, on top of the
// pending cost its sender's balance does not reflect yet, exceeds that balance. retired is the cost
// retireSettledTxs removed for c.
func (c *candidateTx) checkCoveredByBalance(retired uint256.Int, replaced utils.Option[*pendingTx]) error {
	balance, ok := c.resp.SenderBalance.Get()
	if !ok {
		return nil
	}
	// Inserts from a sender are serialized, so nothing was added to its pending range since the
	// snapshot. A transaction pruned since still counts, since it may have executed after the balance
	// was read; one pruned before the snapshot is in the balance already.
	var pending uint256.Int
	if r, ok := c.pending.Get(); ok {
		pending.Sub(&r.cost, &retired)
	}
	increase := c.pendingCostIncrease(replaced)
	var need uint256.Int
	_, overflow := need.AddOverflow(&pending, &increase)
	if overflow || balance.Lt(&need) {
		added := "tx cost"
		if replaced.IsPresent() {
			added = "tx bumped"
		}
		return fmt.Errorf("%w: balance %s, queued cost %s, %s %s", core.ErrInsufficientFunds, balance.Dec(), pending.Dec(), added, increase.Dec())
	}
	return nil
}
