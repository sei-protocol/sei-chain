package producer

import (
	"fmt"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core"
	"github.com/holiman/uint256"

	abevm "github.com/sei-protocol/sei-chain/sei-tendermint/autobahn/evm"
	"github.com/sei-protocol/sei-chain/sei-tendermint/libs/utils"
)

// candidateTx is a transaction ready for the mempool lock: what admission learned about it before
// taking the lock.
type candidateTx struct {
	tx abevm.EvmTxRaw
	// pendingCost is its sender's pending cost from before the application read the sender's state.
	pendingCost uint256.Int
	resp        abevm.CheckTxResp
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

// checkCoveredByBalance refuses c when what it adds to its sender's pending cost, on top of the
// pending cost from before the sender's balance was read, exceeds that balance.
func (c *candidateTx) checkCoveredByBalance(replaced utils.Option[*pendingTx]) error {
	balance, ok := c.resp.SenderBalance.Get()
	if !ok {
		return nil
	}
	// Inserts from a sender are serialized, so nothing was added to its pending cost since the
	// snapshot. A transaction pruned since may have executed after the balance was read, so it still
	// counts; one pruned before the snapshot is in the balance already.
	increase := c.pendingCostIncrease(replaced)
	var need uint256.Int
	_, overflow := need.AddOverflow(&c.pendingCost, &increase)
	if overflow || balance.Lt(&need) {
		cost := c.tx.Cost()
		return fmt.Errorf("%w: balance %s, queued cost %s, tx cost %s", core.ErrInsufficientFunds, balance.Dec(), c.pendingCost.Dec(), cost.Dec())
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
