package giga

import (
	"bytes"
	"slices"
	"sync"

	"github.com/ethereum/go-ethereum/crypto"
	"github.com/sei-protocol/sei-chain/sei-db/state_db/giga/stateview"
	gigatypes "github.com/sei-protocol/sei-chain/sei-db/state_db/giga/types"
)

// archiveTail holds the immutable changes between the archive's committed tip and live state.
type archiveTail struct {
	latest func() uint64
	mu     sync.Mutex
	blocks []*pendingUndo
}

type pendingUndo struct {
	height   int64
	accounts []gigatypes.AccountChange
	slots    []gigatypes.StorageChange
}

// TrackArchiveTip enables views at the archive's committed tip on a node without historical state.
// Call it before the first commit.
func (s *StateDB) TrackArchiveTip(latest func() uint64) {
	if s.historicalStateDB == nil {
		s.tail = &archiveTail{latest: latest}
	}
}

func (a *archiveTail) record(height int64, changes *gigatypes.StateChangeSet) {
	a.mu.Lock()
	defer a.mu.Unlock()
	tip := a.latest()
	for len(a.blocks) > 0 && uint64(a.blocks[0].height) <= tip { //nolint:gosec // committed heights are non-negative
		a.blocks[0] = nil
		a.blocks = a.blocks[1:]
	}
	if uint64(height) <= tip { //nolint:gosec // committed heights are non-negative
		return
	}
	// The executor publishes sorted, immutable slices. Keep only the EVM
	// changes and search them directly, including on the first read.
	a.blocks = append(a.blocks, &pendingUndo{height: height, accounts: changes.Accounts, slots: changes.Storage})
}

// ArchiveSnapshot is the local state needed to resolve an archived account, slot or code.
type ArchiveSnapshot interface {
	GetBlockHeight() int64
	ReadAccount(gigatypes.Address) (gigatypes.Account, bool)
	GetStorage(gigatypes.Address, gigatypes.Hash) gigatypes.Hash
	GetCode(gigatypes.Address) []byte
	Close()
}

// OpenArchiveTip returns a local snapshot between minimum and the committed archive head.
// The caller must close the snapshot.
func (s *StateDB) OpenArchiveTip(minimum int64) ArchiveSnapshot {
	if s.tail == nil {
		return nil
	}
	live := s.liveStateDB.OpenView()
	head := live.GetBlockHeight()
	if head >= minimum {
		if blocks, ok := s.tail.snapshot(head, minimum); ok {
			if len(blocks) == 0 {
				return stateview.New(live)
			}
			return &archiveTipView{ArchiveSnapshot: stateview.New(live), blocks: blocks}
		}
	}
	live.Close()
	return nil
}

// snapshot returns the undo records between the committed tip and live, in block order.
func (a *archiveTail) snapshot(live, minimum int64) ([]*pendingUndo, bool) {
	a.mu.Lock()
	defer a.mu.Unlock()
	// Sample under the same lock as record. A concurrent commit cannot
	// discard any block needed by this snapshot before we pin its records.
	tip := a.latest()
	if minimum > 0 && tip < uint64(minimum) {
		return nil, false
	}
	if uint64(live) <= tip { //nolint:gosec // live heights are non-negative
		return nil, true
	}
	if len(a.blocks) == 0 {
		return nil, false
	}
	first := a.blocks[0].height
	start := int64(tip) + 1 - first //nolint:gosec // tip is below live
	end := live + 1 - first
	if start < 0 || end > int64(len(a.blocks)) {
		return nil, false
	}
	// The state WAL requires consecutive block numbers, including empty blocks.
	return slices.Clone(a.blocks[start:end]), true
}

type archiveTipView struct {
	ArchiveSnapshot
	blocks []*pendingUndo
}

func (v *archiveTipView) GetBlockHeight() int64 { return v.blocks[0].height - 1 }

// priorAccount returns the account before its first change after the snapshot.
func (v *archiveTipView) priorAccount(addr gigatypes.Address) *gigatypes.AccountState {
	for _, block := range v.blocks {
		i, ok := slices.BinarySearchFunc(block.accounts, addr, func(c gigatypes.AccountChange, a gigatypes.Address) int {
			return bytes.Compare(c.Address[:], a[:])
		})
		if ok {
			return &block.accounts[i].Prior
		}
	}
	return nil
}

func (v *archiveTipView) ReadAccount(addr gigatypes.Address) (gigatypes.Account, bool) {
	prior := v.priorAccount(addr)
	if prior == nil {
		return v.ArchiveSnapshot.ReadAccount(addr)
	}
	account := gigatypes.Account{Nonce: prior.Nonce, CodeHash: gigatypes.EmptyCodeHash}
	if prior.Balance != nil {
		prior.Balance.FillBytes(account.Balance[:])
	}
	if len(prior.Code) > 0 {
		account.CodeHash = crypto.Keccak256Hash(prior.Code)
	}
	if account.Nonce == 0 && account.Balance == (gigatypes.Hash{}) && len(prior.Code) == 0 {
		return gigatypes.Account{}, false
	}
	return account, true
}

func (v *archiveTipView) GetCode(addr gigatypes.Address) []byte {
	if prior := v.priorAccount(addr); prior != nil {
		return prior.Code
	}
	return v.ArchiveSnapshot.GetCode(addr)
}

func (v *archiveTipView) GetStorage(addr gigatypes.Address, key gigatypes.Hash) gigatypes.Hash {
	for _, block := range v.blocks {
		i, ok := slices.BinarySearchFunc(block.slots, key, func(c gigatypes.StorageChange, k gigatypes.Hash) int {
			if order := bytes.Compare(c.Address[:], addr[:]); order != 0 {
				return order
			}
			return bytes.Compare(c.Key[:], k[:])
		})
		if ok {
			return block.slots[i].PriorValue
		}
	}
	return v.ArchiveSnapshot.GetStorage(addr, key)
}
