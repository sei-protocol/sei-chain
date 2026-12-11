package producer

import (
	"fmt"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core"
	"github.com/holiman/uint256"

	abevm "github.com/sei-protocol/sei-chain/sei-tendermint/autobahn/evm"
	"github.com/sei-protocol/sei-chain/sei-tendermint/autobahn/types"
	"github.com/sei-protocol/sei-chain/sei-tendermint/libs/utils"
)

// maxSettledCostLookups is the most pending nonces settledPendingCost looks up for one insert.
const maxSettledCostLookups = types.MaxTxsPerLaneBlock

// candidateTx is a transaction ready for the mempool lock: what admission learned about it before
// taking the lock.
type candidateTx struct {
	tx abevm.EvmTxRaw
	// pendingNonces and pendingCost are its sender's pending range and pending cost from before the
	// application read the sender's state.
	pendingNonces utils.Option[pendingRange]
	pendingCost   uint256.Int
	resp          abevm.CheckTxResp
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

// settledPendingCost returns the summed maxCost of the transactions c's sender still has pending at
// nonces of c.pendingNonces below the committed nonce c's CheckTx read, looking up at most
// maxSettledCostLookups of those nonces.
func (m *mempoolInner) settledPendingCost(c *candidateTx) uint256.Int {
	var settled uint256.Int
	r, ok := c.pendingNonces.Get()
	if !ok {
		return settled
	}
	// A transaction below the committed nonce executed or can no longer execute, so the balance read
	// with that nonce reflects it. The lookups run under the mempool lock, hence the bound; costs past
	// it stay counted.
	end := min(c.resp.CommittedNonce, r.next)
	if end > r.first && end-r.first > maxSettledCostLookups {
		end = r.first + maxSettledCostLookups
	}
	for nonce := r.first; nonce < end; nonce++ {
		// Inserts from a sender are serialized, so a transaction pending now was pending at the
		// snapshot, and its cost is in c.pendingCost.
		if p, ok := m.pendingTxs[pendingNonce{addr: c.tx.Sender(), nonce: nonce}]; ok {
			settled.Add(&settled, &p.maxCost)
		}
	}
	return settled
}

// checkCoveredByBalance refuses c when what it adds to its sender's pending cost, on top of the
// pending cost its sender's balance does not reflect yet, exceeds that balance.
func (m *mempoolInner) checkCoveredByBalance(c *candidateTx, replaced utils.Option[*pendingTx]) error {
	balance, ok := c.resp.SenderBalance.Get()
	if !ok {
		return nil
	}
	// Inserts from a sender are serialized, so nothing was added to its pending cost since the
	// snapshot. A transaction pruned since still counts, since it may have executed after the balance
	// was read; one pruned before the snapshot is in the balance already.
	settled := m.settledPendingCost(c)
	var pending uint256.Int
	pending.Sub(&c.pendingCost, &settled)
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

// addToPendingCosts adds p, a new pending transaction, to its sender's pending cost.
func (m *mempoolInner) addToPendingCosts(p *pendingTx) {
	cost := m.pendingCosts[p.addr]
	cost.Add(&cost, &p.maxCost)
	m.setPendingCost(p.addr, cost)
}

// replaceInPendingCosts adds c, which replaces the pending transaction p, to its sender's pending
// cost. Either may execute, so p keeps the larger cost.
func (m *mempoolInner) replaceInPendingCosts(p *pendingTx, c *candidateTx) {
	increase := c.pendingCostIncrease(utils.Some(p))
	p.maxCost.Add(&p.maxCost, &increase)
	cost := m.pendingCosts[p.addr]
	cost.Add(&cost, &increase)
	m.setPendingCost(p.addr, cost)
}

// removeFromPendingCosts undoes addToPendingCosts for a pruned transaction.
func (m *mempoolInner) removeFromPendingCosts(p *pendingTx) {
	cost := m.pendingCosts[p.addr]
	cost.Sub(&cost, &p.maxCost)
	m.setPendingCost(p.addr, cost)
}

// setPendingCost sets addr's pending cost, dropping addr at zero.
func (m *mempoolInner) setPendingCost(addr common.Address, cost uint256.Int) {
	// A zero sum means addr's remaining pending transactions cost nothing, so pruning them later
	// subtracts zero from the dropped entry.
	if cost.IsZero() {
		delete(m.pendingCosts, addr)
		return
	}
	m.pendingCosts[addr] = cost
}
