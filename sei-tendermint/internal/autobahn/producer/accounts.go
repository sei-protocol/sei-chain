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

// account is what the mempool holds for one address: the pending transactions it sent, and the
// pending set-code authorizations that name it. The mempool keeps it while any of those, or an
// insert from the address, references it.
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

// authorizedAtOrAfter reports whether a set-code authorization naming the account was pending at
// s, or one was added after s, whether or not it is still pending.
func (a *account) authorizedAtOrAfter(s accountSnapshot) bool {
	return s.auths > 0 || a.addedAuths != s.addedAuths
}

// candidateTx is a transaction ready for the mempool lock: what admission learned about it before
// taking the lock.
type candidateTx struct {
	tx abevm.EvmTxRaw
	// seen is the sender's account, snapshotted before the application read the sender's state.
	seen accountSnapshot
	resp abevm.CheckTxResp
	// authorities are the distinct addresses tx's set-code authorizations name.
	authorities []common.Address
}

// newCandidateTx returns what admission learned about tx before taking the mempool lock.
func newCandidateTx(tx abevm.EvmTxRaw, seen accountSnapshot, resp abevm.CheckTxResp) *candidateTx {
	// SetCodeAuthorities recovers a signature for each authorization on every call, about 17 µs each,
	// so the authorities are recovered once, here, outside the mempool lock, and kept for the checks
	// under the lock and for pruning. Parsing does not recover them: block execution parses every
	// transaction and geth's state transition recovers the authorities again from the authorization
	// list, and admission parses transactions before the application refuses them.
	//
	// A transaction within the EIP-7825 gas cap can carry about 670 authorizations, roughly 11 ms. Like
	// geth's pool, admission recovers every one and does not cap their number. If this becomes an
	// admission bottleneck, cap the authorizations an admitted transaction may carry, or recover them
	// only once the balance and delegation checks have passed.
	authorities := tx.SetCodeAuthorities()
	return &candidateTx{
		tx:          tx,
		seen:        seen,
		resp:        resp,
		authorities: authorities,
	}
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
// reference keeps the account, even with no txs or auths, so the snapshot can still be compared with
// it, until remAccountRef.
func (m *mempoolInner) addAccountRef(addr common.Address) accountSnapshot {
	a := m.accounts.addRef(addr)
	return accountSnapshot{cost: a.cost, addedCost: a.addedCost, auths: a.auths, addedAuths: a.addedAuths}
}

// remAccountRef releases a reference addAccountRef took.
func (m *mempool) remAccountRef(addr common.Address) {
	for inner := range m.inner.Lock() {
		inner.accounts.remRef(addr)
	}
}

// checkAccounts refuses c when its sender's balance does not cover it on top of the sender's other
// pending transactions, or when it breaks a limit on accounts whose balance another account's
// transaction can move. replaced is the pending transaction c replaces, if any, and followed reports
// whether c's sender has pending transactions at nonces after c's.
func (m *mempoolInner) checkAccounts(c *candidateTx, replaced utils.Option[*pendingTx], followed bool) error {
	sender := m.referencedAccount(c.tx.Sender())
	if err := sender.checkCoveredByBalance(c, replaced); err != nil {
		return err
	}
	if err := sender.checkDelegatedSenderLimit(c, replaced.IsPresent()); err != nil {
		return err
	}
	return m.checkAuthoritiesHaveNoPendingTxs(c, followed)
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

// checkDelegatedSenderLimit refuses c, a transaction the account sent, when another account's
// transaction can move the account's balance and c neither replaces a pending transaction nor is the
// account's only one, or when c is larger than maxDelegatedTxBytes.
func (a *account) checkDelegatedSenderLimit(c *candidateTx, replacing bool) error {
	if !c.resp.SenderDelegated && !a.authorizedAtOrAfter(c.seen) {
		return nil
	}
	if a.txs > 0 && !replacing {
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
		a, ok := m.accounts.get(authority).Get()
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
	sender := m.accounts.addRef(p.addr)
	sender.txs++
	sender.addCost(&p.maxCost)
	m.addAuthorizations(p.authorities)
}

// replaceInAccounts records c, which replaces the pending transaction p, in the accounts. Either may
// execute, so p keeps the larger cost and the authorizations of both.
func (m *mempoolInner) replaceInAccounts(p *pendingTx, c *candidateTx) {
	increase := c.pendingCostIncrease(utils.Some(p))
	m.referencedAccount(p.addr).addCost(&increase)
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
		a := m.accounts.addRef(authority)
		a.auths++
		a.addedAuths++
	}
}

// removeFromAccounts undoes addToAccounts for a pruned transaction.
func (m *mempoolInner) removeFromAccounts(tx *pendingTx) {
	sender := m.referencedAccount(tx.addr)
	sender.txs--
	sender.cost.Sub(&sender.cost, &tx.maxCost)
	m.accounts.remRef(tx.addr)
	for _, authority := range tx.authorities {
		m.referencedAccount(authority).auths--
		m.accounts.remRef(authority)
	}
}
