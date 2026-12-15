package producer

import (
	"fmt"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core"
	"github.com/holiman/uint256"

	abevm "github.com/sei-protocol/sei-chain/sei-tendermint/autobahn/evm"
	"github.com/sei-protocol/sei-chain/sei-tendermint/libs/utils"
)

// account is what the mempool holds for one address: the cost of the pending transactions it sent.
// The mempool keeps it while any of those transactions, or an insert from the address, references
// it.
type account struct {
	cost uint256.Int // summed maxCost of the pending transactions.
	// addedCost is the total cost ever added, which only grows, so an insert can tell what was added
	// after its snapshot. It wraps, and only differences of it are read.
	addedCost uint256.Int
}

// accountSnapshot is a sender's account as an insert saw it before reading the sender's state.
type accountSnapshot struct {
	cost      uint256.Int
	addedCost uint256.Int
}

// pendingCostSince returns the summed maxCost of the transactions that were pending at s or
// were added after it, pruned or not, and whether that sum overflows 256 bits.
func (a *account) pendingCostSince(s accountSnapshot) (uint256.Int, bool) {
	var added, total uint256.Int
	added.Sub(&a.addedCost, &s.addedCost)
	_, overflow := total.AddOverflow(&s.cost, &added)
	return total, overflow
}

// candidateTx is a transaction ready for the mempool lock: what admission learned about it before
// taking the lock.
type candidateTx struct {
	tx abevm.EvmTxRaw
	// seen is the sender's account, snapshotted before the application read the sender's state.
	seen accountSnapshot
	resp abevm.CheckTxResp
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

// referencedAccount returns addr's account, which the caller knows to be referenced.
func (m *mempoolInner) referencedAccount(addr common.Address) *account {
	return m.accounts.get(addr).OrPanic("account is not referenced")
}

// addAccountRef takes a reference to addr's account for an insert from addr, and returns the account
// as it is now. The insert's transaction is not in the account and may still be refused; the
// reference keeps the account, even with nothing pending, so the snapshot can still be compared with
// it, until remAccountRef.
func (m *mempoolInner) addAccountRef(addr common.Address) accountSnapshot {
	a := m.accounts.addRef(addr)
	return accountSnapshot{cost: a.cost, addedCost: a.addedCost}
}

// remAccountRef releases a reference addAccountRef took.
func (m *mempool) remAccountRef(addr common.Address) {
	for inner := range m.inner.Lock() {
		inner.accounts.remRef(addr)
	}
}

// checkCoveredByBalance refuses c, a transaction the account sent, when what it adds to the account's
// pending cost, on top of the cost of every transaction the account had pending when the balance was
// read or added since, exceeds the account's balance.
func (a *account) checkCoveredByBalance(c *candidateTx, replaced utils.Option[*pendingTx]) error {
	balance, ok := c.resp.SenderBalance.Get()
	if !ok {
		return nil
	}
	// A transaction pruned after the snapshot may have executed after the balance was read, so
	// it still counts. One pruned before the snapshot is in the balance already.
	pending, overflow := a.pendingCostSince(c.seen)
	increase := c.pendingCostIncrease(replaced)
	var need uint256.Int
	_, needOverflow := need.AddOverflow(&pending, &increase)
	if overflow || needOverflow || balance.Lt(&need) {
		cost := c.tx.Cost()
		return fmt.Errorf("%w: balance %s, queued cost %s, tx cost %s", core.ErrInsufficientFunds, balance.Dec(), pending.Dec(), cost.Dec())
	}
	return nil
}

// addToAccounts records p, a new pending transaction, in its sender's account.
func (m *mempoolInner) addToAccounts(p *pendingTx) {
	m.accounts.addRef(p.addr).addCost(&p.maxCost)
}

// replaceInAccounts records c, which replaces the pending transaction p, in its sender's account.
// Either may execute, so p keeps the larger cost.
func (m *mempoolInner) replaceInAccounts(p *pendingTx, c *candidateTx) {
	increase := c.pendingCostIncrease(utils.Some(p))
	m.referencedAccount(p.addr).addCost(&increase)
	p.maxCost.Add(&p.maxCost, &increase)
}

// addCost adds cost to the account's pending cost.
func (a *account) addCost(cost *uint256.Int) {
	a.cost.Add(&a.cost, cost)
	a.addedCost.Add(&a.addedCost, cost)
}

// removeFromAccounts undoes addToAccounts for a pruned transaction.
func (m *mempoolInner) removeFromAccounts(tx *pendingTx) {
	sender := m.referencedAccount(tx.addr)
	sender.cost.Sub(&sender.cost, &tx.maxCost)
	m.accounts.remRef(tx.addr)
}
