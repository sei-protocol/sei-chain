package state

// bench_journal.go — measurement-only access to the journal rollback for the
// gas-repricing journal-rollback study (cross-cutting/supplementary
// experiments/journal-rollback). RevertToSnapshot's journal walk lives in
// revertJournalTo (shared with production, same loop, same order); the bench
// splits RevertToSnapshot into its two halves so the walk can be timed on its
// own: BenchRestoreContext (context restore + Unfreeze, outside the timer)
// and BenchRevertJournal (the walk and the truncation, inside). The
// inspectors below read state for untimed validation only.

import (
	"fmt"

	"github.com/ethereum/go-ethereum/common"
	sdk "github.com/sei-protocol/sei-chain/sei-cosmos/types"
)

// revertJournalTo walks the journal backwards, reverting every entry, until
// (and including) the watermark of revision rev, then truncates the journal
// below that watermark. Returns the number of entries reverted (watermark
// included) or -1 when no such watermark exists. This is the production
// rollback loop; RevertToSnapshot calls it after restoring the context.
func (s *DBImpl) revertJournalTo(rev int) int {
	watermarkIndex := -1
	for i := len(s.journal) - 1; i >= 0; i-- {
		entry := s.journal[i]
		entry.revert(s)
		if wm, ok := entry.(*watermark); ok && wm.version == rev {
			watermarkIndex = i
			break
		}
	}
	// Truncate the journal to remove reverted entries. codeCache mutations are
	// journaled per address (codeCacheChange), so unrelated warmed entries survive.
	if watermarkIndex >= 0 {
		n := len(s.journal) - watermarkIndex
		s.journal = s.journal[:watermarkIndex]
		return n
	}
	return -1
}

// BenchRestoreContext performs the context half of RevertToSnapshot(rev):
// re-expose the snapshotted context, drop the later layers, Unfreeze.
func (s *DBImpl) BenchRestoreContext(rev int) {
	if rev < 0 || rev >= len(s.snapshottedCtxs) {
		panic("invalid revision number")
	}
	s.ctx = s.snapshottedCtxs[rev]
	s.snapshottedCtxs = s.snapshottedCtxs[:rev]
	if f, ok := s.ctx.MultiStore().(interface{ Unfreeze() }); ok {
		f.Unfreeze()
	}
}

// BenchRevertJournal performs the journal half: the production walk to the
// watermark of rev and the truncation. Returns the entries reverted.
func (s *DBImpl) BenchRevertJournal(rev int) int {
	return s.revertJournalTo(rev)
}

// BenchJournalLen returns the journal length.
func (s *DBImpl) BenchJournalLen() int { return len(s.journal) }

// BenchJournalInventory counts the journal entries by type.
func (s *DBImpl) BenchJournalInventory() map[string]int {
	out := map[string]int{}
	for _, e := range s.journal {
		out[fmt.Sprintf("%T", e)[7:]]++ // strip "*state."
	}
	return out
}

// BenchDepth returns the number of snapshotted contexts.
func (s *DBImpl) BenchDepth() int { return len(s.snapshottedCtxs) }

// BenchTransientOccupancy returns the per-account transient map's size and presence.
func (s *DBImpl) BenchTransientOccupancy(addr common.Address) (int, bool) {
	m, ok := s.tempState.transientStates[addr.Hex()]
	return len(m), ok
}

// BenchAccessList returns the access-list address index map size, each slot list's size, and the index of addr.
func (s *DBImpl) BenchAccessList(addr common.Address) (addrs int, slotSizes []int, idx int, present bool) {
	al := s.tempState.transientAccessLists
	for _, m := range al.Slots {
		slotSizes = append(slotSizes, len(m))
	}
	idx, present = al.Addresses[addr]
	return len(al.Addresses), slotSizes, idx, present
}

// BenchAccountStatus returns the transient account mark.
func (s *DBImpl) BenchAccountStatus(addr common.Address) ([]byte, bool) {
	v, ok := s.tempState.transientAccounts[addr]
	return v, ok
}

// BenchSurplus returns the temporary surplus.
func (s *DBImpl) BenchSurplus() sdk.Int { return s.tempState.surplus }

// BenchCodeCacheEntry returns the memo entry for addr.
func (s *DBImpl) BenchCodeCacheEntry(addr common.Address) ([]byte, bool) {
	if s.codeCache == nil {
		return nil, false
	}
	v, ok := s.codeCache[addr]
	return v, ok
}

// BenchLogCount returns the number of logs in the temporary state.
func (s *DBImpl) BenchLogCount() int { return len(s.tempState.logs) }

// --- inspectors for the TSTORE map-creation study (evmrpc/bench_tmap.go); untimed validation only ---

// BenchJournalCap returns the journal slice's capacity.
func (s *DBImpl) BenchJournalCap() int { return cap(s.journal) }

// BenchTransientAccounts returns the number of per-account transient maps (the outer map's size).
func (s *DBImpl) BenchTransientAccounts() int { return len(s.tempState.transientStates) }

// BenchTransientSlot returns the raw value and presence of key in addr's transient map.
func (s *DBImpl) BenchTransientSlot(addr common.Address, key common.Hash) (common.Hash, bool) {
	m, ok := s.tempState.transientStates[addr.Hex()]
	if !ok {
		return common.Hash{}, false
	}
	v, ok := m[key.Hex()]
	return v, ok
}

// BenchLastTransientChange returns the fields of the last journal entry when it is a transient-storage change.
func (s *DBImpl) BenchLastTransientChange() (account common.Address, key, prevalue common.Hash, ok bool) {
	if len(s.journal) == 0 {
		return
	}
	e, ok := s.journal[len(s.journal)-1].(*transientStorageChange)
	if !ok {
		return common.Address{}, common.Hash{}, common.Hash{}, false
	}
	return e.account, e.key, e.prevalue, true
}
