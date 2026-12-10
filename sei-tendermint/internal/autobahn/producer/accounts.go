package producer

import (
	"fmt"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core"
	"github.com/ethereum/go-ethereum/core/txpool"
	"github.com/ethereum/go-ethereum/core/txpool/legacypool"
	"github.com/holiman/uint256"

	abevm "github.com/sei-protocol/sei-chain/sei-tendermint/autobahn/evm"
	"github.com/sei-protocol/sei-chain/sei-tendermint/libs/utils"
)

// maxDelegatedTxBytes is the largest encoded size, in bytes, of a transaction admitted from an
// account whose balance another account's transaction can move: one holding an EIP-7702 delegation,
// or named by a pending set-code authorization.
const maxDelegatedTxBytes = 4 * 1024

var errInflightTxLimitReached = txpool.ErrInflightTxLimitReached
var errAuthorityReserved = legacypool.ErrAuthorityReserved

// account is what the mempool holds for one address until the lane blocks holding it are pruned:
// the transactions it sent, and the pending set-code authorizations that name it.
type account struct {
	// txs is the number of pending transactions the address sent.
	txs  int
	cost uint256.Int // summed maxCost of txs.
	// auths is the number of pending set-code authorizations that name the address.
	auths int
	// Totals ever added, which only grow, so an insert can tell what was added after its snapshot.
	// addedCost wraps, and only differences of it are read.
	addedCost  uint256.Int
	addedAuths uint64
	// refCount is the number of inserts from the address that hold a reference to the account: they
	// have snapshotted it and not yet finished. Their transactions are not in txs, and may still be
	// refused. The account is kept while refCount is nonzero, even with no txs or auths, so their
	// snapshots can still be compared with it.
	refCount int
}

// accountSnapshot is a sender's account as an insert saw it before reading the sender's state.
type accountSnapshot struct {
	cost       uint256.Int
	addedCost  uint256.Int
	auths      int
	addedAuths uint64
}

// pendingCostSince returns the summed maxCost of the transactions that were pending at s or
// were added after it, pruned or not, and whether that sum overflows 256 bits.
func (a *account) pendingCostSince(s accountSnapshot) (uint256.Int, bool) {
	var added, total uint256.Int
	added.Sub(&a.addedCost, &s.addedCost)
	_, overflow := total.AddOverflow(&s.cost, &added)
	return total, overflow
}

// authorizedSince reports whether a set-code authorization naming the account was pending at s or
// was added after it.
func (a *account) authorizedSince(s accountSnapshot) bool {
	return s.auths > 0 || a.addedAuths != s.addedAuths
}

// candidateTx is a transaction ready for the mempool lock: what admission learned about it before
// taking the lock.
type candidateTx struct {
	tx abevm.EvmTxRaw
	// seen is the sender's account, snapshotted before the application read the sender's state.
	seen accountSnapshot
	resp abevm.CheckTxResp
	// cost is tx's gas limit at its fee cap plus its value, which execution requires up front, or
	// None when that exceeds 256 bits.
	cost utils.Option[uint256.Int]
	// authorities are the distinct addresses tx's set-code authorizations name.
	authorities []common.Address
}

// maxUint256 is the largest 256-bit value, to which a candidateTx's cost saturates.
var maxUint256 = *new(uint256.Int).SetAllOne()

// newCandidateTx returns what admission learned about tx before taking the mempool lock.
func newCandidateTx(tx abevm.EvmTxRaw, seen accountSnapshot, resp abevm.CheckTxResp) *candidateTx {
	cost := utils.None[uint256.Int]()
	if c, overflow := uint256.FromBig(tx.Cost()); !overflow {
		cost = utils.Some(*c)
	}
	// Each authorization costs a signature recovery, as much as recovering the sender, and a
	// transaction within the EIP-7825 gas cap can carry about 670: roughly 11 ms at about 17 µs each.
	// Like geth's pool, admission recovers every one and does not cap their number. If this becomes an
	// admission bottleneck, cap the authorizations an admitted transaction may carry, or recover them
	// only once the balance and delegation checks have passed.
	authorities := tx.SetCodeAuthorities()
	return &candidateTx{
		tx:          tx,
		seen:        seen,
		resp:        resp,
		cost:        cost,
		authorities: authorities,
	}
}

// pendingCostIncrease returns how much c adds to its sender's pending cost: its cost, or, when it
// replaces a pending transaction, how far its cost exceeds that one's, since either may execute.
func pendingCostIncrease(c *candidateTx, replaced utils.Option[*pendingTx]) uint256.Int {
	cost := c.cost.Or(maxUint256)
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

// account returns addr's account, adding an empty one when there is none.
func (m *mempoolInner) account(addr common.Address) *account {
	a, ok := m.accounts[addr]
	if !ok {
		a = &account{}
		m.accounts[addr] = a
	}
	return a
}

// dropIdleAccount removes addr's account once nothing it records is pending.
func (m *mempoolInner) dropIdleAccount(addr common.Address, a *account) {
	if a.txs == 0 && a.auths == 0 && a.refCount == 0 {
		delete(m.accounts, addr)
	}
}

// addAccountRef takes a reference to addr's account, which keeps it until remAccountRef, and returns
// the account as it is now.
func (m *mempoolInner) addAccountRef(addr common.Address) accountSnapshot {
	a := m.account(addr)
	a.refCount++
	return accountSnapshot{cost: a.cost, addedCost: a.addedCost, auths: a.auths, addedAuths: a.addedAuths}
}

// remAccountRef releases a reference addAccountRef took.
func (m *mempool) remAccountRef(addr common.Address) {
	for inner := range m.inner.Lock() {
		a := inner.accounts[addr]
		a.refCount--
		inner.dropIdleAccount(addr, a)
	}
}

// checkAccounts refuses c when its sender's balance does not cover it on top of the sender's other
// pending transactions, or when it breaks a limit on accounts whose balance another account's
// transaction can move. replaced is the pending transaction c replaces, if any, and followed reports
// whether c's sender has pending transactions at nonces after c's.
func (m *mempoolInner) checkAccounts(c *candidateTx, replaced utils.Option[*pendingTx], followed bool) error {
	sender := m.accounts[c.tx.Sender()]
	if err := checkCoveredByBalance(sender, c, replaced); err != nil {
		return err
	}
	if err := checkDelegatedSenderLimit(sender, c, replaced.IsPresent()); err != nil {
		return err
	}
	return m.checkAuthoritiesHaveNoPendingTxs(c, followed)
}

// checkCoveredByBalance refuses c when what it adds to its sender's pending cost, on top of the cost
// of every transaction the sender had pending when the balance was read or added since, exceeds the
// sender's balance.
func checkCoveredByBalance(sender *account, c *candidateTx, replaced utils.Option[*pendingTx]) error {
	balance, ok := c.resp.SenderBalance.Get()
	if !ok {
		return nil
	}
	// A transaction pruned after the snapshot may have executed after the balance was read, so
	// it still counts. One pruned before the snapshot is in the balance already.
	pending, overflow := sender.pendingCostSince(c.seen)
	increase := pendingCostIncrease(c, replaced)
	var need uint256.Int
	_, needOverflow := need.AddOverflow(&pending, &increase)
	if !c.cost.IsPresent() || overflow || needOverflow || balance.Lt(&need) {
		cost := c.cost.Or(maxUint256)
		return fmt.Errorf("%w: balance %s, queued cost %s, tx cost %s", core.ErrInsufficientFunds, balance.Dec(), pending.Dec(), cost.Dec())
	}
	return nil
}

// checkDelegatedSenderLimit refuses c when its sender's balance can be moved by another account's
// transaction and c neither replaces a pending transaction nor is its sender's only one, or when c is
// larger than maxDelegatedTxBytes.
func checkDelegatedSenderLimit(sender *account, c *candidateTx, replacing bool) error {
	if !c.resp.SenderDelegated && !sender.authorizedSince(c.seen) {
		return nil
	}
	if sender.txs > 0 && !replacing {
		return errInflightTxLimitReached
	}
	// Moving the balance before c executes leaves c unpaid and takes a call of about 35,000 gas,
	// which pays for about maxDelegatedTxBytes bytes of calldata at the EIP-7623 floor.
	if c.tx.Size() > maxDelegatedTxBytes {
		return fmt.Errorf("%w: delegated account, transaction size %d, limit %d", errOversizedData, c.tx.Size(), maxDelegatedTxBytes)
	}
	return nil
}

// checkAuthoritiesHaveNoPendingTxs refuses c when an account its authorizations name has a pending
// transaction that may execute after c, which c could leave unpaid.
func (m *mempoolInner) checkAuthoritiesHaveNoPendingTxs(c *candidateTx, followed bool) error {
	for _, authority := range c.authorities {
		a, ok := m.accounts[authority]
		if !ok || a.txs == 0 {
			continue
		}
		// The sender's pending transactions at nonces before c's execute before it, so c cannot
		// reach them.
		if authority == c.tx.Sender() && !followed {
			continue
		}
		return fmt.Errorf("%w: %s", errAuthorityReserved, authority)
	}
	return nil
}

// addToAccounts records p, a new pending transaction, in its sender's account and its
// authorizations in their authorities'.
func (m *mempoolInner) addToAccounts(p *pendingTx) {
	sender := m.accounts[p.addr]
	sender.txs++
	sender.addCost(&p.maxCost)
	m.addAuthorizations(p.authorities)
}

// replaceInAccounts records c, which replaces the pending transaction p, in the accounts. Either may
// execute, so p keeps the larger cost and the authorizations of both.
func (m *mempoolInner) replaceInAccounts(p *pendingTx, c *candidateTx) {
	increase := pendingCostIncrease(c, utils.Some(p))
	m.accounts[p.addr].addCost(&increase)
	p.maxCost.Add(&p.maxCost, &increase)
	p.authorities = append(p.authorities, c.authorities...)
	m.addAuthorizations(c.authorities)
}

// addCost adds cost to the account's pending cost.
func (a *account) addCost(cost *uint256.Int) {
	a.cost.Add(&a.cost, cost)
	a.addedCost.Add(&a.addedCost, cost)
}

// addAuthorizations records a pending set-code authorization naming each of authorities.
func (m *mempoolInner) addAuthorizations(authorities []common.Address) {
	for _, authority := range authorities {
		a := m.account(authority)
		a.auths++
		a.addedAuths++
	}
}

// removeFromAccounts undoes addToAccounts for a pruned transaction.
func (m *mempoolInner) removeFromAccounts(tx *pendingTx) {
	sender := m.accounts[tx.addr]
	sender.txs--
	sender.cost.Sub(&sender.cost, &tx.maxCost)
	m.dropIdleAccount(tx.addr, sender)
	for _, authority := range tx.authorities {
		a := m.accounts[authority]
		a.auths--
		m.dropIdleAccount(authority, a)
	}
}
