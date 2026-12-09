package producer

import (
	"errors"
	"fmt"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core"
	"github.com/holiman/uint256"

	abevm "github.com/sei-protocol/sei-chain/sei-tendermint/autobahn/evm"
	"github.com/sei-protocol/sei-chain/sei-tendermint/autobahn/types"
)

// maxDelegatedTxSize is the largest transaction admitted from an account whose balance another
// account's transaction can move: one holding an EIP-7702 delegation, or named by a pending
// set-code authorization.
const maxDelegatedTxSize = 4 * 1024

// errInflightTxLimitReached matches geth's txpool.ErrInflightTxLimitReached.
var errInflightTxLimitReached = errors.New("in-flight transaction limit reached for delegated accounts")

// errAuthorityReserved matches geth's legacypool.ErrAuthorityReserved.
var errAuthorityReserved = errors.New("authority already reserved")

var errAuthorityInOtherShard = errors.New("authority is in a different shard from the sender")
var errDelegatedTxTooLarge = errors.New("transaction too large for a delegated account")

// account is what the mempool holds for one address until the lane blocks holding it are pruned:
// the transactions it sent, and the pending set-code authorizations that name it.
type account struct {
	txs   int
	cost  uint256.Int // summed maximum cost of txs.
	auths int
	// Totals ever added, which only grow, so an insert can tell what was added after its snapshot.
	// addedCost wraps, and only differences of it are read.
	addedCost  uint256.Int
	addedAuths uint64
	// Inserts holding a snapshot of this account. The account is kept while any does.
	pins int
}

// accountSnapshot is a sender's account as an insert saw it before reading the sender's state.
type accountSnapshot struct {
	cost       uint256.Int
	addedCost  uint256.Int
	auths      int
	addedAuths uint64
}

// pendingCostSince returns the summed maximum cost of the transactions that were pending at s or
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

// candidate is a transaction ready for the mempool lock: what admission learned about it before
// taking the lock.
type candidate struct {
	tx abevm.EvmTxRaw
	// seen is the sender's account, snapshotted before the application read the sender's state.
	seen     accountSnapshot
	admitted abevm.AdmittedTx
	// cost is tx's gas limit at its fee cap plus its value, which execution requires up front.
	cost uint256.Int
	// authorities are the distinct addresses tx's set-code authorizations name.
	authorities []common.Address
}

// newCandidate returns tx as a candidate, or an error when one of its authorities is outside the
// sender's shard in the committee shardCommittee returns.
func newCandidate(tx abevm.EvmTxRaw, seen accountSnapshot, admitted abevm.AdmittedTx, shardCommittee func() *types.Committee) (*candidate, error) {
	cost, overflow := uint256.FromBig(tx.Cost())
	if overflow {
		return nil, errors.New("transaction cost exceeds 256 bits")
	}
	authorities := tx.SetCodeAuthorities()
	if len(authorities) > 0 {
		if err := checkAuthorityShards(shardCommittee(), tx.Sender(), authorities); err != nil {
			return nil, err
		}
	}
	return &candidate{tx: tx, seen: seen, admitted: admitted, cost: *cost, authorities: authorities}, nil
}

// checkAuthorityShards refuses authorities outside sender's shard.
func checkAuthorityShards(committee *types.Committee, sender common.Address, authorities []common.Address) error {
	// Transactions are routed to their sender's shard, so the mempool checking an authorization
	// against its authority's pending transactions must be the authority's.
	shard := committee.EvmShard(sender)
	for _, authority := range authorities {
		if committee.EvmShard(authority) != shard {
			return fmt.Errorf("%w: %s", errAuthorityInOtherShard, authority)
		}
	}
	return nil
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
	if a.txs == 0 && a.auths == 0 && a.pins == 0 {
		delete(m.accounts, addr)
	}
}

// pinAccount returns addr's account as it is now, and keeps the account until unpinAccount.
func (m *mempool) pinAccount(addr common.Address) accountSnapshot {
	for inner := range m.inner.Lock() {
		a := inner.account(addr)
		a.pins++
		return accountSnapshot{cost: a.cost, addedCost: a.addedCost, auths: a.auths, addedAuths: a.addedAuths}
	}
	panic("unreachable")
}

// unpinAccount releases a pin pinAccount took.
func (m *mempool) unpinAccount(addr common.Address) {
	for inner := range m.inner.Lock() {
		a := inner.accounts[addr]
		a.pins--
		inner.dropIdleAccount(addr, a)
	}
}

// checkAccounts refuses c when its sender's balance does not cover it on top of the sender's other
// pending transactions, or when it breaks a limit on accounts whose balance another account's
// transaction can move.
func (m *mempoolInner) checkAccounts(c *candidate) error {
	sender := m.accounts[c.tx.Sender()]
	if err := checkCoveredByBalance(sender, c); err != nil {
		return err
	}
	if err := checkDelegatedSenderLimit(sender, c); err != nil {
		return err
	}
	return m.checkAuthoritiesHaveNoPendingTxs(c)
}

// checkCoveredByBalance refuses c when its cost and that of every transaction its sender had pending
// when the balance was read, or added since, exceed the sender's balance.
func checkCoveredByBalance(sender *account, c *candidate) error {
	state, ok := c.admitted.SenderState.Get()
	if !ok {
		return nil
	}
	balance := state.Balance
	// A transaction pruned after the snapshot may have executed after the balance was read, so
	// it still counts. One pruned before the snapshot is in the balance already.
	pending, overflow := sender.pendingCostSince(c.seen)
	var need uint256.Int
	_, needOverflow := need.AddOverflow(&pending, &c.cost)
	if overflow || needOverflow || balance.Lt(&need) {
		return fmt.Errorf("%w: balance %s, queued cost %s, tx cost %s", core.ErrInsufficientFunds, balance.Dec(), pending.Dec(), c.cost.Dec())
	}
	return nil
}

// checkDelegatedSenderLimit refuses c when its sender's balance can be moved by another account's
// transaction and the sender already has a pending transaction, or c is larger than
// maxDelegatedTxSize.
func checkDelegatedSenderLimit(sender *account, c *candidate) error {
	if !c.admitted.SenderDelegated && !sender.authorizedSince(c.seen) {
		return nil
	}
	if sender.txs > 0 {
		return errInflightTxLimitReached
	}
	// Moving the balance before c executes leaves c unpaid and takes a call of about 35,000 gas,
	// which pays for about maxDelegatedTxSize bytes of calldata at the EIP-7623 floor.
	if c.tx.Size() > maxDelegatedTxSize {
		return fmt.Errorf("%w: size %d, limit %d", errDelegatedTxTooLarge, c.tx.Size(), maxDelegatedTxSize)
	}
	return nil
}

// checkAuthoritiesHaveNoPendingTxs refuses c when an account its authorizations name, other than
// its sender, has a pending transaction, which c could leave unpaid.
func (m *mempoolInner) checkAuthoritiesHaveNoPendingTxs(c *candidate) error {
	for _, authority := range c.authorities {
		// The sender's own pending transactions precede c in nonce order, so c cannot reach them.
		if authority == c.tx.Sender() {
			continue
		}
		if a, ok := m.accounts[authority]; ok && a.txs > 0 {
			return fmt.Errorf("%w: %s", errAuthorityReserved, authority)
		}
	}
	return nil
}

// addToAccounts records c in its sender's account and its authorizations in their authorities'.
func (m *mempoolInner) addToAccounts(c *candidate) {
	sender := m.accounts[c.tx.Sender()]
	sender.txs++
	sender.cost.Add(&sender.cost, &c.cost)
	sender.addedCost.Add(&sender.addedCost, &c.cost)
	for _, authority := range c.authorities {
		a := m.account(authority)
		a.auths++
		a.addedAuths++
	}
}

// removeFromAccounts undoes addToAccounts for a pruned transaction.
func (m *mempoolInner) removeFromAccounts(tx *pendingTx) {
	sender := m.accounts[tx.addr]
	sender.txs--
	sender.cost.Sub(&sender.cost, &tx.cost)
	m.dropIdleAccount(tx.addr, sender)
	for _, authority := range tx.authorities {
		a := m.accounts[authority]
		a.auths--
		m.dropIdleAccount(authority, a)
	}
}
