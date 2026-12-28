package evmonly

import (
	"bytes"
	"errors"
	"maps"
	"math/big"
	"slices"
	"sort"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/state"
	"github.com/ethereum/go-ethereum/core/stateless"
	"github.com/ethereum/go-ethereum/core/tracing"
	ethtypes "github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/core/types/bal"
	"github.com/ethereum/go-ethereum/core/vm"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/ethereum/go-ethereum/params"
	"github.com/holiman/uint256"
)

var (
	errInsufficientBalance   = errors.New("insufficient balance")
	errStateBalanceOverflow  = errors.New("state balance exceeds uint256")
	errStateBalanceUnderflow = errors.New("state balance is negative")
)

type nativeStateDB struct {
	source StateReader

	accounts map[common.Address]*nativeAccount
	base     map[common.Address]*nativeAccount

	refund    uint64
	logs      []*ethtypes.Log
	preimages map[common.Hash][]byte

	accessList               accessList
	transientStates          map[common.Address]map[common.Hash]common.Hash
	finaliseAddrs            map[common.Address]struct{}
	committedStorage         map[common.Address]map[common.Hash]storageValue
	txStorageWrites          map[common.Address]map[common.Hash]struct{}
	txStorageClears          map[common.Address]struct{}
	commutativeBalanceDeltas map[common.Address]*uint256.Int
	journal                  []nativeJournalEntry
	snapshots                []nativeSnapshot
	trackingAccess           bool
	readAddrs                map[common.Address]uint8
	writeAddrs               map[common.Address]uint8
	readStorage              map[storageChangeKey]struct{}
	writeStorage             map[storageChangeKey]struct{}

	txHash      common.Hash
	txIndex     int
	txIndexUint uint
	err         error
	evm         *vm.EVM
}

type nativeAccount struct {
	Balance        *uint256.Int
	Nonce          uint64
	Code           []byte // Immutable after assignment; SetCode replaces the slice.
	CodeHash       common.Hash
	Storage        map[common.Hash]storageValue
	StorageCleared bool
	SelfDestructed bool
	Created        bool
}

type storageValue struct {
	value common.Hash
}

type nativeSnapshot struct {
	journalLen     int
	refund         uint64
	logsLen        int
	journaledAddrs map[common.Address]struct{}
	err            error
}

type nativeJournalKind uint8

const (
	nativeJournalAccount nativeJournalKind = iota
	nativeJournalAccessAddress
	nativeJournalAccessSlot
	nativeJournalTransientState
	nativeJournalFinaliseAddr
	nativeJournalTxStorageWrite
	nativeJournalTxStorageClear
	nativeJournalCommutativeBalanceDelta
	nativeJournalPreimage
	nativeJournalStorage
	nativeJournalStorageMap
)

type nativeJournalEntry struct {
	kind         nativeJournalKind
	address      common.Address
	key          common.Hash
	hash         common.Hash
	account      *nativeAccount
	balanceDelta *uint256.Int
	preimage     []byte
	storage      map[common.Hash]storageValue
	hadValue     bool
}

type accessList struct {
	addresses map[common.Address]struct{}
	slots     map[common.Address]map[common.Hash]struct{}
}

type stateAccessKind uint8

const (
	stateAccessAccount stateAccessKind = iota
	stateAccessBalance
	stateAccessNonce
	stateAccessCode
	stateAccessStorage
)

const (
	accessBitAccount uint8 = 1 << stateAccessAccount
	accessBitBalance uint8 = 1 << stateAccessBalance
	accessBitNonce   uint8 = 1 << stateAccessNonce
	accessBitCode    uint8 = 1 << stateAccessCode

	// occLinearLookupThreshold is the slice size above which per-tx address
	// slices are sorted so lookups stay O(log N) instead of O(N).
	occLinearLookupThreshold = 16
)

func stateAccessBit(kind stateAccessKind) uint8 {
	return 1 << kind
}

// addrAccess records the non-storage stateAccessKind bitmask touched on one address.
type addrAccess struct {
	address common.Address
	kinds   uint8
}

// occAccessSet stores a transaction's deduplicated state accesses in flat pointer-free slices.
// addrs is sorted ascending by address whenever len(addrs) > occLinearLookupThreshold.
type occAccessSet struct {
	addrs   []addrAccess
	storage []storageChangeKey
}

func sortAddrAccesses(addrs []addrAccess) {
	if len(addrs) <= occLinearLookupThreshold {
		return
	}
	slices.SortFunc(addrs, func(a, b addrAccess) int {
		return bytes.Compare(a.address[:], b.address[:])
	})
}

func (s occAccessSet) findAddr(addr common.Address) (uint8, bool) {
	if len(s.addrs) <= occLinearLookupThreshold {
		for i := range s.addrs {
			if s.addrs[i].address == addr {
				return s.addrs[i].kinds, true
			}
		}
		return 0, false
	}
	idx, ok := slices.BinarySearchFunc(s.addrs, addr, func(entry addrAccess, target common.Address) int {
		return bytes.Compare(entry.address[:], target[:])
	})
	if !ok {
		return 0, false
	}
	return s.addrs[idx].kinds, true
}

func (s occAccessSet) hasBalanceWrite(addr common.Address) bool {
	kinds, ok := s.findAddr(addr)
	return ok && kinds&accessBitBalance != 0
}

func (s occAccessSet) hasKey(key stateAccessKey) bool {
	if key.kind == stateAccessStorage {
		target := storageChangeKey{address: key.address, key: key.slot}
		for i := range s.storage {
			if s.storage[i] == target {
				return true
			}
		}
		return false
	}
	kinds, ok := s.findAddr(key.address)
	return ok && kinds&stateAccessBit(key.kind) != 0
}

func occAccessSetFromKeys(keys ...stateAccessKey) occAccessSet {
	var set occAccessSet
	addrs := make(map[common.Address]uint8, len(keys))
	var storage map[storageChangeKey]struct{}
	for _, key := range keys {
		if key.kind == stateAccessStorage {
			if storage == nil {
				storage = make(map[storageChangeKey]struct{})
			}
			storage[storageChangeKey{address: key.address, key: key.slot}] = struct{}{}
			continue
		}
		addrs[key.address] |= stateAccessBit(key.kind)
	}
	if len(addrs) > 0 {
		set.addrs = make([]addrAccess, 0, len(addrs))
		for addr, kinds := range addrs {
			set.addrs = append(set.addrs, addrAccess{address: addr, kinds: kinds})
		}
		sortAddrAccesses(set.addrs)
	}
	if len(storage) > 0 {
		set.storage = make([]storageChangeKey, 0, len(storage))
		for slot := range storage {
			set.storage = append(set.storage, slot)
		}
	}
	return set
}

type stateAccessKey struct {
	kind    stateAccessKind
	address common.Address
	slot    common.Hash
}

func newNativeStateDB(source StateReader) *nativeStateDB {
	if source == nil {
		source = NewMemoryState()
	}
	stateDB := &nativeStateDB{}
	stateDB.reset(source)
	return stateDB
}

func (s *nativeStateDB) reset(source StateReader) {
	s.source = source
	clearAccountMap(&s.accounts)
	clearAccountMap(&s.base)
	s.refund = 0
	s.clearLogs()
	clearBytesMap(&s.preimages)
	s.accessList.reset()
	clearNestedHashMaps(s.transientStates)
	if s.transientStates == nil {
		s.transientStates = map[common.Address]map[common.Hash]common.Hash{}
	}
	clearAddressSet(&s.finaliseAddrs)
	clearNestedStorageValueMaps(s.committedStorage)
	if s.committedStorage == nil {
		s.committedStorage = map[common.Address]map[common.Hash]storageValue{}
	}
	clearNestedStorageWriteSets(s.txStorageWrites)
	if s.txStorageWrites == nil {
		s.txStorageWrites = map[common.Address]map[common.Hash]struct{}{}
	}
	clearAddressSet(&s.txStorageClears)
	clearUint256Map(&s.commutativeBalanceDeltas)
	if s.journal != nil {
		clear(s.journal)
		s.journal = s.journal[:0]
	}
	if s.snapshots != nil {
		clear(s.snapshots)
		s.snapshots = s.snapshots[:0]
	}
	s.trackingAccess = false
	if s.readAddrs != nil {
		clear(s.readAddrs)
	}
	if s.writeAddrs != nil {
		clear(s.writeAddrs)
	}
	if s.readStorage != nil {
		clear(s.readStorage)
	}
	if s.writeStorage != nil {
		clear(s.writeStorage)
	}
	s.txHash = common.Hash{}
	s.txIndex = 0
	s.txIndexUint = 0
	s.err = nil
	s.evm = nil
}

func (s *nativeStateDB) ChangeSet() StateChangeSet {
	var changes StateChangeSet
	s.ChangeSetInto(&changes)
	return changes
}

func (s *nativeStateDB) ChangeSetInto(changes *StateChangeSet) {
	changes.Reset()
	addresses := make([]common.Address, 0, len(s.accounts))
	for addr := range s.accounts {
		addresses = append(addresses, addr)
	}
	sort.Slice(addresses, func(i, j int) bool {
		return bytes.Compare(addresses[i][:], addresses[j][:]) < 0
	})

	// Taken ahead of the changes so the set is sized once: the key count bounds the storage changes.
	storageKeysByAccount := make([][]common.Hash, len(addresses))
	storageKeyCount := 0
	for i, addr := range addresses {
		if s.accounts[addr].StorageCleared {
			// Committing a replaced storage would mean deleting every stored slot of the account, which the
			// changeset has no way to express.
			panic("cannot produce a changeset after SetStorage replaced an account's storage")
		}
		storageKeysByAccount[i] = storageKeyUnion(s.baseAccount(addr).Storage, s.accounts[addr].Storage)
		storageKeyCount += len(storageKeysByAccount[i])
	}
	changes.Accounts = slices.Grow(changes.Accounts, len(addresses))
	changes.Storage = slices.Grow(changes.Storage, storageKeyCount)

	for i, addr := range addresses {
		acct := s.accounts[addr]
		base := s.baseAccount(addr)

		if !acct.Balance.Eq(base.Balance) || acct.Nonce != base.Nonce || !bytes.Equal(acct.Code, base.Code) {
			changes.Accounts = append(changes.Accounts, AccountChange{
				Address: addr,
				Account: AccountState{Balance: acct.Balance.ToBig(), Nonce: acct.Nonce, Code: acct.Code},
				Prior:   AccountState{Balance: base.Balance.ToBig(), Nonce: base.Nonce, Code: base.Code},
			})
		}
		for _, key := range storageKeysByAccount[i] {
			priorValue := storageHash(base.Storage, key)
			newValue := storageHash(acct.Storage, key)
			if priorValue == newValue {
				continue
			}
			changes.Storage = append(changes.Storage, StorageChange{
				Address:    addr,
				Key:        key,
				Value:      newValue,
				Delete:     newValue == (common.Hash{}),
				PriorValue: priorValue,
			})
		}
	}
}

func (s *nativeStateDB) CreateAccount(addr common.Address) {
	acct := s.account(addr)
	s.recordAccount(addr)
	s.recordStorageMap(addr)
	s.markWrite(stateAccessKey{kind: stateAccessAccount, address: addr})
	balance := acct.Balance.Clone()
	storageCleared := acct.StorageCleared
	selfDestructed := acct.SelfDestructed
	*acct = nativeAccount{
		Balance:        balance,
		Storage:        map[common.Hash]storageValue{},
		StorageCleared: storageCleared,
		SelfDestructed: selfDestructed,
		Created:        true,
	}
	s.markForFinalise(addr)
}

func (s *nativeStateDB) CreateContract(addr common.Address) {
	acct := s.account(addr)
	s.recordAccount(addr)
	s.markWrite(stateAccessKey{kind: stateAccessAccount, address: addr})
	acct.Created = true
	s.markForFinalise(addr)
}

func (s *nativeStateDB) SubBalance(addr common.Address, amount *uint256.Int, _ tracing.BalanceChangeReason) uint256.Int {
	prev := *s.GetBalance(addr)
	if amount == nil || amount.IsZero() {
		return prev
	}
	acct := s.account(addr)
	if acct.Balance.Cmp(amount) < 0 {
		s.err = errInsufficientBalance
		return prev
	}
	s.recordAccount(addr)
	s.markWrite(stateAccessKey{kind: stateAccessBalance, address: addr})
	acct.Balance.Sub(acct.Balance, amount)
	return prev
}

func (s *nativeStateDB) AddBalance(addr common.Address, amount *uint256.Int, reason tracing.BalanceChangeReason) uint256.Int {
	if reason == tracing.BalanceIncreaseRewardTransactionFee {
		return s.addCommutativeBalance(addr, amount)
	}
	prev := *s.GetBalance(addr)
	if amount == nil || amount.IsZero() {
		return prev
	}
	acct := s.account(addr)
	s.recordAccount(addr)
	s.markWrite(stateAccessKey{kind: stateAccessBalance, address: addr})
	acct.Balance.Add(acct.Balance, amount)
	return prev
}

func (s *nativeStateDB) addCommutativeBalance(addr common.Address, amount *uint256.Int) uint256.Int {
	acct := s.account(addr)
	prev := *acct.Balance.Clone()
	if amount == nil || amount.IsZero() {
		return prev
	}
	s.recordAccount(addr)
	acct.Balance.Add(acct.Balance, amount)
	if s.commutativeBalanceDeltas == nil {
		s.commutativeBalanceDeltas = map[common.Address]*uint256.Int{}
	}
	s.recordCommutativeBalanceDelta(addr)
	delta, ok := s.commutativeBalanceDeltas[addr]
	if !ok {
		delta = uint256.NewInt(0)
		s.commutativeBalanceDeltas[addr] = delta
	}
	delta.Add(delta, amount)
	return prev
}

type commutativeBalanceDelta struct {
	address common.Address
	delta   *big.Int
}

func sortCommutativeBalanceDeltas(deltas []commutativeBalanceDelta) {
	if len(deltas) <= occLinearLookupThreshold {
		return
	}
	slices.SortFunc(deltas, func(a, b commutativeBalanceDelta) int {
		return bytes.Compare(a.address[:], b.address[:])
	})
}

func findCommutativeBalanceDelta(deltas []commutativeBalanceDelta, addr common.Address) *big.Int {
	if len(deltas) <= occLinearLookupThreshold {
		for i := range deltas {
			if deltas[i].address == addr {
				return deltas[i].delta
			}
		}
		return nil
	}
	idx, ok := slices.BinarySearchFunc(deltas, addr, func(entry commutativeBalanceDelta, target common.Address) int {
		return bytes.Compare(entry.address[:], target[:])
	})
	if !ok {
		return nil
	}
	return deltas[idx].delta
}

func (s *nativeStateDB) takeCommutativeBalanceDeltas() []commutativeBalanceDelta {
	if len(s.commutativeBalanceDeltas) == 0 {
		return nil
	}
	deltas := make([]commutativeBalanceDelta, 0, len(s.commutativeBalanceDeltas))
	for addr, delta := range s.commutativeBalanceDeltas {
		deltas = append(deltas, commutativeBalanceDelta{address: addr, delta: delta.ToBig()})
	}
	sortCommutativeBalanceDeltas(deltas)
	return deltas
}

func (s *nativeStateDB) commutativeBalanceDeltasBig() map[common.Address]*big.Int {
	if len(s.commutativeBalanceDeltas) == 0 {
		return nil
	}
	deltas := make(map[common.Address]*big.Int, len(s.commutativeBalanceDeltas))
	for addr, delta := range s.commutativeBalanceDeltas {
		deltas[addr] = delta.ToBig()
	}
	return deltas
}

func (s *nativeStateDB) GetBalance(addr common.Address) *uint256.Int {
	s.markRead(stateAccessKey{kind: stateAccessBalance, address: addr})
	return s.account(addr).Balance.Clone()
}

func (s *nativeStateDB) SetBalance(addr common.Address, balance *uint256.Int, _ tracing.BalanceChangeReason) {
	acct := s.account(addr)
	s.recordAccount(addr)
	s.markWrite(stateAccessKey{kind: stateAccessBalance, address: addr})
	if balance == nil {
		acct.Balance = uint256.NewInt(0)
		return
	}
	acct.Balance = balance.Clone()
}

func (s *nativeStateDB) GetNonce(addr common.Address) uint64 {
	s.markRead(stateAccessKey{kind: stateAccessNonce, address: addr})
	return s.account(addr).Nonce
}

func (s *nativeStateDB) SetNonce(addr common.Address, nonce uint64, _ tracing.NonceChangeReason) {
	acct := s.account(addr)
	s.recordAccount(addr)
	s.markWrite(stateAccessKey{kind: stateAccessNonce, address: addr})
	acct.Nonce = nonce
}

func (s *nativeStateDB) GetCodeHash(addr common.Address) common.Hash {
	s.markRead(stateAccessKey{kind: stateAccessCode, address: addr})
	acct := s.account(addr)
	if len(acct.Code) > 0 {
		if acct.CodeHash == (common.Hash{}) {
			acct.CodeHash = crypto.Keccak256Hash(acct.Code)
		}
		return acct.CodeHash
	}
	s.markRead(stateAccessKey{kind: stateAccessBalance, address: addr})
	s.markRead(stateAccessKey{kind: stateAccessNonce, address: addr})
	if acct.Nonce == 0 && acct.Balance.IsZero() {
		return common.Hash{}
	}
	return ethtypes.EmptyCodeHash
}

func (s *nativeStateDB) GetCode(addr common.Address) []byte {
	s.markRead(stateAccessKey{kind: stateAccessCode, address: addr})
	return s.account(addr).Code
}

func (s *nativeStateDB) SetCode(addr common.Address, code []byte, _ tracing.CodeChangeReason) []byte {
	acct := s.account(addr)
	prev := cloneBytes(acct.Code)
	s.recordAccount(addr)
	s.markWrite(stateAccessKey{kind: stateAccessCode, address: addr})
	acct.Code = cloneBytes(code)
	acct.CodeHash = common.Hash{}
	if len(acct.Code) != 0 {
		acct.CodeHash = crypto.Keccak256Hash(acct.Code)
	}
	return prev
}

func (s *nativeStateDB) GetCodeSize(addr common.Address) int {
	s.markRead(stateAccessKey{kind: stateAccessCode, address: addr})
	return len(s.account(addr).Code)
}

func (s *nativeStateDB) AddRefund(gas uint64) {
	s.refund += gas
}

func (s *nativeStateDB) SubRefund(gas uint64) {
	if gas > s.refund {
		panic("refund counter underflow")
	}
	s.refund -= gas
}

func (s *nativeStateDB) GetRefund() uint64 {
	return s.refund
}

func (s *nativeStateDB) GetStateAndCommittedState(addr common.Address, key common.Hash) (common.Hash, common.Hash) {
	return s.GetState(addr, key), s.GetCommittedState(addr, key)
}

func (s *nativeStateDB) GetCommittedState(addr common.Address, key common.Hash) common.Hash {
	s.markRead(stateAccessKey{kind: stateAccessStorage, address: addr, slot: key})
	return s.committedState(addr, key)
}

func (s *nativeStateDB) GetState(addr common.Address, key common.Hash) common.Hash {
	s.markRead(stateAccessKey{kind: stateAccessStorage, address: addr, slot: key})
	s.ensureStorage(addr, key)
	return storageHash(s.account(addr).Storage, key)
}

func (s *nativeStateDB) SetState(addr common.Address, key common.Hash, value common.Hash) common.Hash {
	s.ensureStorage(addr, key)
	acct := s.account(addr)
	prev := storageHash(acct.Storage, key)
	s.recordAccount(addr)
	s.recordStorage(addr, key)
	s.markWrite(stateAccessKey{kind: stateAccessStorage, address: addr, slot: key})
	acct.Storage[key] = storageValue{value: value}
	s.markTxStorageWrite(addr, key)
	return prev
}

// SetStorage replaces the account's storage with states for the life of this StateDB: slots absent from states
// read as zero. A StateDB that has had its storage replaced cannot produce a changeset.
func (s *nativeStateDB) SetStorage(addr common.Address, states map[common.Hash]common.Hash) {
	acct := s.account(addr)
	s.recordAccount(addr)
	s.recordStorageMap(addr)
	s.markWrite(stateAccessKey{kind: stateAccessAccount, address: addr})
	s.markTxStorageClear(addr)
	acct.Storage = map[common.Hash]storageValue{}
	acct.StorageCleared = true
	for key, value := range states {
		acct.Storage[key] = storageValue{value: value}
		s.markTxStorageWrite(addr, key)
	}
}

func (s *nativeStateDB) GetStorageRoot(common.Address) common.Hash {
	return common.Hash{}
}

func (s *nativeStateDB) GetTransientState(addr common.Address, key common.Hash) common.Hash {
	if states, ok := s.transientStates[addr]; ok {
		return states[key]
	}
	return common.Hash{}
}

func (s *nativeStateDB) SetTransientState(addr common.Address, key, value common.Hash) {
	states, ok := s.transientStates[addr]
	if !ok {
		if value == (common.Hash{}) {
			return
		}
		states = map[common.Hash]common.Hash{}
		s.transientStates[addr] = states
	}
	s.recordTransientState(addr, key)
	if value == (common.Hash{}) {
		delete(states, key)
		if len(states) == 0 {
			delete(s.transientStates, addr)
		}
		return
	}
	states[key] = value
}

// SelfDestruct marks addr as self-destructed.
func (s *nativeStateDB) SelfDestruct(addr common.Address) {
	acct := s.account(addr)
	s.recordAccount(addr)
	s.markWrite(stateAccessKey{kind: stateAccessAccount, address: addr})
	s.markWrite(stateAccessKey{kind: stateAccessBalance, address: addr})
	// The balance is left alone: the SELFDESTRUCT opcode transfers or burns it
	// before calling this, and under EIP-8246 deliberately keeps it when the
	// beneficiary is addr itself, so clearing here would burn funds it preserves.
	acct.SelfDestructed = true
	s.markForFinalise(addr)
}

// IsNewContract reports whether addr was created in the current transaction (EIP-6780).
func (s *nativeStateDB) IsNewContract(addr common.Address) bool {
	return s.account(addr).Created
}

// Touch is a no-op; block access lists are not built.
func (s *nativeStateDB) Touch(common.Address) {}

func (s *nativeStateDB) HasSelfDestructed(addr common.Address) bool {
	return s.account(addr).SelfDestructed
}

func (s *nativeStateDB) Exist(addr common.Address) bool {
	s.markRead(stateAccessKey{kind: stateAccessAccount, address: addr})
	acct := s.account(addr)
	return acct.SelfDestructed || acct.Nonce != 0 || !acct.Balance.IsZero() || len(acct.Code) != 0
}

func (s *nativeStateDB) Empty(addr common.Address) bool {
	s.markRead(stateAccessKey{kind: stateAccessAccount, address: addr})
	acct := s.account(addr)
	return acct.Nonce == 0 && acct.Balance.IsZero() && len(acct.Code) == 0
}

func (s *nativeStateDB) AddressInAccessList(addr common.Address) bool {
	_, ok := s.accessList.addresses[addr]
	return ok
}

func (s *nativeStateDB) SlotInAccessList(addr common.Address, slot common.Hash) (bool, bool) {
	_, addressOk := s.accessList.addresses[addr]
	if !addressOk {
		return false, false
	}
	slots, ok := s.accessList.slots[addr]
	if !ok {
		return true, false
	}
	_, slotOk := slots[slot]
	return true, slotOk
}

func (s *nativeStateDB) AddAddressToAccessList(addr common.Address) {
	if _, ok := s.accessList.addresses[addr]; ok {
		return
	}
	s.recordAccessAddress(addr)
	s.accessList.addresses[addr] = struct{}{}
}

func (s *nativeStateDB) AddSlotToAccessList(addr common.Address, slot common.Hash) {
	s.AddAddressToAccessList(addr)
	slots, ok := s.accessList.slots[addr]
	if !ok {
		slots = map[common.Hash]struct{}{}
		s.accessList.slots[addr] = slots
	}
	if _, ok := slots[slot]; ok {
		return
	}
	s.recordAccessSlot(addr, slot)
	slots[slot] = struct{}{}
}

func (s *nativeStateDB) Prepare(rules params.Rules, sender, coinbase common.Address, dest *common.Address, precompiles []common.Address, txAccesses ethtypes.AccessList) {
	s.accessList.reset()
	clearNestedHashMaps(s.transientStates)
	if rules.IsBerlin {
		s.AddAddressToAccessList(sender)
		if dest != nil {
			s.AddAddressToAccessList(*dest)
		}
		for _, addr := range precompiles {
			s.AddAddressToAccessList(addr)
		}
		for _, tuple := range txAccesses {
			s.AddAddressToAccessList(tuple.Address)
			for _, key := range tuple.StorageKeys {
				s.AddSlotToAccessList(tuple.Address, key)
			}
		}
	}
	if rules.IsShanghai {
		s.AddAddressToAccessList(coinbase)
	}
}

func (s *nativeStateDB) Snapshot() int {
	id := len(s.snapshots)
	s.snapshots = append(s.snapshots, nativeSnapshot{
		journalLen: len(s.journal),
		refund:     s.refund,
		logsLen:    len(s.logs),
		err:        s.err,
	})
	return id
}

func (s *nativeStateDB) RevertToSnapshot(id int) {
	if id < 0 || id >= len(s.snapshots) {
		panic("invalid state snapshot")
	}
	snapshot := s.snapshots[id]
	for i := len(s.journal) - 1; i >= snapshot.journalLen; i-- {
		s.journal[i].revert(s)
	}
	s.journal = s.journal[:snapshot.journalLen]
	s.refund = snapshot.refund
	s.logs = s.logs[:snapshot.logsLen]
	s.err = snapshot.err
	s.snapshots = s.snapshots[:id]
}

func (s *nativeStateDB) AddLog(log *ethtypes.Log) {
	log.TxHash = s.txHash
	log.TxIndex = s.txIndexUint
	log.Index = uint(len(s.logs))
	s.logs = append(s.logs, log)
}

// clearLogs drops the logs recorded so far. Log indices restart at zero after it.
func (s *nativeStateDB) clearLogs() {
	if s.logs == nil {
		return
	}
	clear(s.logs)
	s.logs = s.logs[:0]
}

func (s *nativeStateDB) AddPreimage(hash common.Hash, preimage []byte) {
	s.recordPreimage(hash)
	s.preimages[hash] = cloneBytes(preimage)
}

func (s *nativeStateDB) Witness() *stateless.Witness {
	return nil
}

func (s *nativeStateDB) AccessEvents() *state.AccessEvents {
	return nil
}

func (s *nativeStateDB) Finalise(params.Rules) *bal.ConstructionBlockAccessList {
	for addr := range s.finaliseAddrs {
		acct := s.account(addr)
		if acct.SelfDestructed {
			s.recordAccount(addr)
			s.recordStorageMap(addr)
			acct.Code = nil
			acct.CodeHash = common.Hash{}
			acct.Nonce = 0
			acct.SelfDestructed = false
			// Only an account created in this transaction self-destructs, so none of its storage writes
			// belong in the changeset, and later reads see what the state beneath the block holds.
			s.forgetStorage(addr)
		}
		if acct.Created {
			s.recordAccount(addr)
			acct.Created = false
		}
	}
	s.finaliseTxStorage()
	clear(s.finaliseAddrs)
	s.refund = 0
	return nil
}

func (s *nativeStateDB) Error() error {
	return s.err
}

func (s *nativeStateDB) Commit(uint64, bool, bool) (common.Hash, error) {
	return common.Hash{}, s.err
}

func (s *nativeStateDB) SetTxContext(hash common.Hash, index int, _ uint32) {
	s.setTxContext(hash, index, uint(index)) //nolint:gosec // G115: a transaction index is non-negative.
}

func (s *nativeStateDB) setTxContext(hash common.Hash, index int, indexUint uint) {
	s.txHash = hash
	s.txIndex = index
	s.txIndexUint = indexUint
}

func (s *nativeStateDB) Copy() vm.SeiStateDB {
	cp := &nativeStateDB{
		source:                   s.source,
		accounts:                 cloneAccounts(s.accounts),
		base:                     cloneAccounts(s.base),
		refund:                   s.refund,
		logs:                     append([]*ethtypes.Log(nil), s.logs...),
		preimages:                clonePreimages(s.preimages),
		accessList:               cloneAccessList(s.accessList),
		transientStates:          cloneTransientStates(s.transientStates),
		finaliseAddrs:            cloneAddressSet(s.finaliseAddrs),
		committedStorage:         cloneStorageValueMaps(s.committedStorage),
		txStorageWrites:          cloneStorageWriteSet(s.txStorageWrites),
		txStorageClears:          cloneAddressSet(s.txStorageClears),
		commutativeBalanceDeltas: cloneUint256Map(s.commutativeBalanceDeltas),
		journal:                  cloneJournal(s.journal),
		snapshots:                cloneSnapshots(s.snapshots),
		trackingAccess:           s.trackingAccess,
		readAddrs:                maps.Clone(s.readAddrs),
		writeAddrs:               maps.Clone(s.writeAddrs),
		readStorage:              maps.Clone(s.readStorage),
		writeStorage:             maps.Clone(s.writeStorage),
		txHash:                   s.txHash,
		txIndex:                  s.txIndex,
		txIndexUint:              s.txIndexUint,
		err:                      s.err,
		evm:                      s.evm,
	}
	return cp
}

func (s *nativeStateDB) IntermediateRoot(params.Rules) common.Hash {
	return common.Hash{}
}

// GetLogs returns the logs transaction hash emitted.
func (s *nativeStateDB) GetLogs(hash common.Hash, _ uint64, _ common.Hash, _ uint64) []*ethtypes.Log {
	var logs []*ethtypes.Log
	for _, log := range s.logs {
		if log.TxHash == hash {
			logs = append(logs, log)
		}
	}
	return logs
}

func (s *nativeStateDB) TxIndex() int {
	return s.txIndex
}

func (s *nativeStateDB) Preimages() map[common.Hash][]byte {
	return clonePreimages(s.preimages)
}

func (s *nativeStateDB) Logs() []*ethtypes.Log {
	return append([]*ethtypes.Log(nil), s.logs...)
}

func (s *nativeStateDB) SetEVM(evm *vm.EVM) {
	s.evm = evm
}

func (s *nativeStateDB) enableAccessTracking() {
	s.trackingAccess = true
	if s.readAddrs != nil {
		clear(s.readAddrs)
	}
	if s.writeAddrs != nil {
		clear(s.writeAddrs)
	}
	if s.readStorage != nil {
		clear(s.readStorage)
	}
	if s.writeStorage != nil {
		clear(s.writeStorage)
	}
}

// takeAccessSets returns the transaction's deduplicated read and write accesses and stops tracking;
// enableAccessTracking must be called again before further accesses are recorded.
func (s *nativeStateDB) takeAccessSets() (occAccessSet, occAccessSet) {
	s.trackingAccess = false
	var readSet, writeSet occAccessSet
	if totalAddrs := len(s.readAddrs) + len(s.writeAddrs); totalAddrs > 0 {
		buf := make([]addrAccess, 0, totalAddrs)
		for addr, kinds := range s.readAddrs {
			buf = append(buf, addrAccess{address: addr, kinds: kinds})
		}
		readEnd := len(buf)
		readSet.addrs = buf[:readEnd:readEnd]
		sortAddrAccesses(readSet.addrs)
		for addr, kinds := range s.writeAddrs {
			buf = append(buf, addrAccess{address: addr, kinds: kinds})
		}
		writeSet.addrs = buf[readEnd:]
		sortAddrAccesses(writeSet.addrs)
	}
	if totalStorage := len(s.readStorage) + len(s.writeStorage); totalStorage > 0 {
		buf := make([]storageChangeKey, 0, totalStorage)
		for slot := range s.readStorage {
			buf = append(buf, slot)
		}
		readEnd := len(buf)
		readSet.storage = buf[:readEnd:readEnd]
		for slot := range s.writeStorage {
			buf = append(buf, slot)
		}
		writeSet.storage = buf[readEnd:]
	}
	if s.readAddrs != nil {
		clear(s.readAddrs)
	}
	if s.writeAddrs != nil {
		clear(s.writeAddrs)
	}
	if s.readStorage != nil {
		clear(s.readStorage)
	}
	if s.writeStorage != nil {
		clear(s.writeStorage)
	}
	return readSet, writeSet
}

func (s *nativeStateDB) markRead(key stateAccessKey) {
	if !s.trackingAccess {
		return
	}
	if key.kind == stateAccessStorage {
		if s.readStorage == nil {
			s.readStorage = make(map[storageChangeKey]struct{})
		}
		s.readStorage[storageChangeKey{address: key.address, key: key.slot}] = struct{}{}
		return
	}
	if s.readAddrs == nil {
		s.readAddrs = make(map[common.Address]uint8, 4)
	}
	s.readAddrs[key.address] |= stateAccessBit(key.kind)
}

func (s *nativeStateDB) markWrite(key stateAccessKey) {
	if !s.trackingAccess {
		return
	}
	if key.kind == stateAccessStorage {
		if s.writeStorage == nil {
			s.writeStorage = make(map[storageChangeKey]struct{})
		}
		s.writeStorage[storageChangeKey{address: key.address, key: key.slot}] = struct{}{}
		return
	}
	if s.writeAddrs == nil {
		s.writeAddrs = make(map[common.Address]uint8, 4)
	}
	s.writeAddrs[key.address] |= stateAccessBit(key.kind)
}

func (s *nativeStateDB) recordAccount(addr common.Address) {
	if len(s.snapshots) == 0 {
		return
	}
	snapshot := &s.snapshots[len(s.snapshots)-1]
	if _, ok := snapshot.journaledAddrs[addr]; ok {
		return
	}
	if snapshot.journaledAddrs == nil {
		snapshot.journaledAddrs = make(map[common.Address]struct{})
	}
	snapshot.journaledAddrs[addr] = struct{}{}
	s.journal = append(s.journal, nativeJournalEntry{
		kind:    nativeJournalAccount,
		address: addr,
		account: s.account(addr).cloneMetadata(),
	})
}

func (e nativeJournalEntry) revert(s *nativeStateDB) {
	switch e.kind {
	case nativeJournalAccount:
		acct := s.account(e.address)
		storage := acct.Storage
		*acct = *e.account
		acct.Storage = storage
	case nativeJournalAccessAddress:
		delete(s.accessList.addresses, e.address)
	case nativeJournalAccessSlot:
		if slots, ok := s.accessList.slots[e.address]; ok {
			delete(slots, e.key)
			if len(slots) == 0 {
				delete(s.accessList.slots, e.address)
			}
		}
	case nativeJournalTransientState:
		if e.hadValue {
			states, ok := s.transientStates[e.address]
			if !ok {
				states = map[common.Hash]common.Hash{}
				s.transientStates[e.address] = states
			}
			states[e.key] = e.hash
		} else if states, ok := s.transientStates[e.address]; ok {
			delete(states, e.key)
			if len(states) == 0 {
				delete(s.transientStates, e.address)
			}
		}
	case nativeJournalFinaliseAddr:
		delete(s.finaliseAddrs, e.address)
	case nativeJournalTxStorageWrite:
		if slots, ok := s.txStorageWrites[e.address]; ok {
			delete(slots, e.key)
			if len(slots) == 0 {
				delete(s.txStorageWrites, e.address)
			}
		}
	case nativeJournalTxStorageClear:
		delete(s.txStorageClears, e.address)
	case nativeJournalCommutativeBalanceDelta:
		if e.hadValue {
			if s.commutativeBalanceDeltas == nil {
				s.commutativeBalanceDeltas = map[common.Address]*uint256.Int{}
			}
			if e.balanceDelta == nil {
				s.commutativeBalanceDeltas[e.address] = uint256.NewInt(0)
			} else {
				s.commutativeBalanceDeltas[e.address] = e.balanceDelta.Clone()
			}
		} else {
			delete(s.commutativeBalanceDeltas, e.address)
		}
	case nativeJournalPreimage:
		if e.hadValue {
			if s.preimages == nil {
				s.preimages = map[common.Hash][]byte{}
			}
			s.preimages[e.hash] = cloneBytes(e.preimage)
		} else {
			delete(s.preimages, e.hash)
		}
	case nativeJournalStorage:
		acct := s.account(e.address)
		if e.hadValue {
			acct.Storage[e.key] = storageValue{value: e.hash}
		} else {
			delete(acct.Storage, e.key)
		}
	case nativeJournalStorageMap:
		s.account(e.address).Storage = e.storage
	default:
		panic("unknown native state journal entry")
	}
}

func (s *nativeStateDB) recordStorage(addr common.Address, key common.Hash) {
	if len(s.snapshots) == 0 {
		return
	}
	value, ok := s.account(addr).Storage[key]
	s.journal = append(s.journal, nativeJournalEntry{
		kind:     nativeJournalStorage,
		address:  addr,
		key:      key,
		hash:     value.value,
		hadValue: ok,
	})
}

func (s *nativeStateDB) recordStorageMap(addr common.Address) {
	if len(s.snapshots) == 0 {
		return
	}
	s.journal = append(s.journal, nativeJournalEntry{
		kind:    nativeJournalStorageMap,
		address: addr,
		storage: s.account(addr).Storage,
	})
}

func (s *nativeStateDB) recordAccessAddress(addr common.Address) {
	if len(s.snapshots) == 0 {
		return
	}
	s.journal = append(s.journal, nativeJournalEntry{
		kind:    nativeJournalAccessAddress,
		address: addr,
	})
}

func (s *nativeStateDB) recordAccessSlot(addr common.Address, key common.Hash) {
	if len(s.snapshots) == 0 {
		return
	}
	s.journal = append(s.journal, nativeJournalEntry{
		kind:    nativeJournalAccessSlot,
		address: addr,
		key:     key,
	})
}

func (s *nativeStateDB) recordTransientState(addr common.Address, key common.Hash) {
	if len(s.snapshots) == 0 {
		return
	}
	value, ok := s.transientStates[addr][key]
	s.journal = append(s.journal, nativeJournalEntry{
		kind:     nativeJournalTransientState,
		address:  addr,
		key:      key,
		hash:     value,
		hadValue: ok,
	})
}

func (s *nativeStateDB) recordFinaliseAddr(addr common.Address) {
	if len(s.snapshots) == 0 {
		return
	}
	s.journal = append(s.journal, nativeJournalEntry{
		kind:    nativeJournalFinaliseAddr,
		address: addr,
	})
}

func (s *nativeStateDB) recordTxStorageWrite(addr common.Address, key common.Hash) {
	if len(s.snapshots) == 0 {
		return
	}
	s.journal = append(s.journal, nativeJournalEntry{
		kind:    nativeJournalTxStorageWrite,
		address: addr,
		key:     key,
	})
}

func (s *nativeStateDB) recordTxStorageClear(addr common.Address) {
	if len(s.snapshots) == 0 {
		return
	}
	s.journal = append(s.journal, nativeJournalEntry{
		kind:    nativeJournalTxStorageClear,
		address: addr,
	})
}

func (s *nativeStateDB) recordCommutativeBalanceDelta(addr common.Address) {
	if len(s.snapshots) == 0 {
		return
	}
	delta, ok := s.commutativeBalanceDeltas[addr]
	entry := nativeJournalEntry{
		kind:     nativeJournalCommutativeBalanceDelta,
		address:  addr,
		hadValue: ok,
	}
	if ok && delta != nil {
		entry.balanceDelta = delta.Clone()
	}
	s.journal = append(s.journal, entry)
}

func (s *nativeStateDB) recordPreimage(hash common.Hash) {
	if len(s.snapshots) == 0 {
		return
	}
	preimage, ok := s.preimages[hash]
	s.journal = append(s.journal, nativeJournalEntry{
		kind:     nativeJournalPreimage,
		hash:     hash,
		preimage: cloneBytes(preimage),
		hadValue: ok,
	})
}

func (s *nativeStateDB) markForFinalise(addr common.Address) {
	if _, ok := s.finaliseAddrs[addr]; ok {
		return
	}
	s.recordFinaliseAddr(addr)
	s.finaliseAddrs[addr] = struct{}{}
}

func (s *nativeStateDB) clearSnapshots() {
	clear(s.journal)
	s.journal = s.journal[:0]
	clear(s.snapshots)
	s.snapshots = s.snapshots[:0]
}

func (s *nativeStateDB) account(addr common.Address) *nativeAccount {
	if acct, ok := s.accounts[addr]; ok {
		return acct
	}
	base, ok := s.base[addr]
	if !ok {
		base = s.loadAccount(addr)
		s.base[addr] = base.clone()
	}
	s.accounts[addr] = base.clone()
	return s.accounts[addr]
}

func (s *nativeStateDB) baseAccount(addr common.Address) *nativeAccount {
	if acct, ok := s.base[addr]; ok {
		return acct
	}
	acct := s.loadAccount(addr)
	s.base[addr] = acct.clone()
	return s.base[addr]
}

func (s *nativeStateDB) ensureStorage(addr common.Address, key common.Hash) {
	acct := s.account(addr)
	if _, ok := acct.Storage[key]; ok {
		return
	}
	if slots, ok := s.committedStorage[addr]; ok {
		if value, committed := slots[key]; committed {
			acct.Storage[key] = value
			return
		}
	}
	if acct.StorageCleared {
		return
	}
	if value := s.baseState(addr, key); value != (common.Hash{}) {
		acct.Storage[key] = storageValue{value: value}
	}
}

func (s *nativeStateDB) committedState(addr common.Address, key common.Hash) common.Hash {
	if slots, ok := s.committedStorage[addr]; ok {
		if value, committed := slots[key]; committed {
			return value.value
		}
	}
	if acct, ok := s.accounts[addr]; ok && acct.StorageCleared {
		return common.Hash{}
	}
	return s.baseState(addr, key)
}

// baseState returns the slot's value before the block. A non-zero value is kept in base, so the
// source is read for it once.
func (s *nativeStateDB) baseState(addr common.Address, key common.Hash) common.Hash {
	base := s.baseAccount(addr)
	if _, ok := base.Storage[key]; !ok {
		if value := s.source.GetState(addr, key); value != (common.Hash{}) {
			base.Storage[key] = storageValue{value: value}
		}
	}
	return storageHash(base.Storage, key)
}

func (s *nativeStateDB) markTxStorageWrite(addr common.Address, key common.Hash) {
	if s.txStorageWrites == nil {
		s.txStorageWrites = map[common.Address]map[common.Hash]struct{}{}
	}
	slots, ok := s.txStorageWrites[addr]
	if !ok {
		slots = map[common.Hash]struct{}{}
		s.txStorageWrites[addr] = slots
	}
	if _, ok := slots[key]; ok {
		return
	}
	s.recordTxStorageWrite(addr, key)
	slots[key] = struct{}{}
}

// forgetStorage discards every value held in memory for the account's storage, so later reads return
// what the state beneath the block holds and the changeset carries no storage change for it.
func (s *nativeStateDB) forgetStorage(addr common.Address) {
	s.account(addr).Storage = map[common.Hash]storageValue{}
	s.baseAccount(addr).Storage = map[common.Hash]storageValue{}
	delete(s.committedStorage, addr)
}

func (s *nativeStateDB) markTxStorageClear(addr common.Address) {
	if s.txStorageClears == nil {
		s.txStorageClears = map[common.Address]struct{}{}
	}
	if _, ok := s.txStorageClears[addr]; ok {
		return
	}
	s.recordTxStorageClear(addr)
	s.txStorageClears[addr] = struct{}{}
}

func (s *nativeStateDB) finaliseTxStorage() {
	if s.committedStorage == nil {
		s.committedStorage = map[common.Address]map[common.Hash]storageValue{}
	}
	for addr := range s.txStorageClears {
		s.committedStorage[addr] = map[common.Hash]storageValue{}
	}
	for addr, keys := range s.txStorageWrites {
		if len(keys) == 0 {
			continue
		}
		slots, ok := s.committedStorage[addr]
		if !ok {
			slots = map[common.Hash]storageValue{}
			s.committedStorage[addr] = slots
		}
		acct := s.account(addr)
		for key := range keys {
			value, ok := acct.Storage[key]
			if !ok {
				delete(slots, key)
				continue
			}
			slots[key] = value
		}
	}
	clearNestedStorageWriteSets(s.txStorageWrites)
	clear(s.txStorageClears)
}

// baseAccountReader is an optional StateReader capability that reads an account's fields in one
// lookup. ReadAccount returns the account's code hash when it knows it and the zero hash otherwise,
// and false when the caller must fall back to the per-field accessors.
type baseAccountReader interface {
	ReadAccount(common.Address) (AccountState, common.Hash, bool)
}

func (s *nativeStateDB) loadAccount(addr common.Address) *nativeAccount {
	if reader, ok := s.source.(baseAccountReader); ok {
		if account, codeHash, served := reader.ReadAccount(addr); served {
			balance, err := uint256FromBig(account.Balance)
			if err != nil && s.err == nil {
				s.err = err
			}
			acct := &nativeAccount{
				Balance: balance,
				Nonce:   account.Nonce,
				Code:    account.Code,
				Storage: map[common.Hash]storageValue{},
			}
			if len(account.Code) > 0 {
				acct.CodeHash = codeHash
			}
			return acct
		}
	}
	balance, err := uint256FromBig(s.source.GetBalance(addr))
	if err != nil && s.err == nil {
		s.err = err
	}
	acct := &nativeAccount{
		Balance: balance,
		Nonce:   s.source.GetNonce(addr),
		Code:    cloneBytes(s.source.GetCode(addr)),
		Storage: map[common.Hash]storageValue{},
	}
	return acct
}

func (a *nativeAccount) clone() *nativeAccount {
	if a == nil {
		return &nativeAccount{Balance: uint256.NewInt(0), Storage: map[common.Hash]storageValue{}}
	}
	cp := &nativeAccount{
		Balance:        uint256.NewInt(0),
		Nonce:          a.Nonce,
		Code:           a.Code,
		CodeHash:       a.CodeHash,
		Storage:        map[common.Hash]storageValue{},
		StorageCleared: a.StorageCleared,
		SelfDestructed: a.SelfDestructed,
		Created:        a.Created,
	}
	if a.Balance != nil {
		cp.Balance = a.Balance.Clone()
	}
	for key, value := range a.Storage {
		cp.Storage[key] = value
	}
	return cp
}

func (a *nativeAccount) cloneMetadata() *nativeAccount {
	if a == nil {
		return &nativeAccount{Balance: uint256.NewInt(0)}
	}
	cp := *a
	cp.Storage = nil
	if a.Balance == nil {
		cp.Balance = uint256.NewInt(0)
	} else {
		cp.Balance = a.Balance.Clone()
	}
	return &cp
}

func newAccessList() accessList {
	return accessList{
		addresses: map[common.Address]struct{}{},
		slots:     map[common.Address]map[common.Hash]struct{}{},
	}
}

func (al *accessList) reset() {
	if al.addresses == nil {
		al.addresses = map[common.Address]struct{}{}
	} else {
		clear(al.addresses)
	}
	if al.slots == nil {
		al.slots = map[common.Address]map[common.Hash]struct{}{}
		return
	}
	for _, slots := range al.slots {
		clear(slots)
	}
	clear(al.slots)
}

func cloneAccessList(al accessList) accessList {
	cp := newAccessList()
	for addr := range al.addresses {
		cp.addresses[addr] = struct{}{}
	}
	for addr, slots := range al.slots {
		cp.slots[addr] = map[common.Hash]struct{}{}
		for slot := range slots {
			cp.slots[addr][slot] = struct{}{}
		}
	}
	return cp
}

func cloneAccounts(accounts map[common.Address]*nativeAccount) map[common.Address]*nativeAccount {
	cp := make(map[common.Address]*nativeAccount, len(accounts))
	for addr, acct := range accounts {
		cp[addr] = acct.clone()
	}
	return cp
}

func cloneTransientStates(states map[common.Address]map[common.Hash]common.Hash) map[common.Address]map[common.Hash]common.Hash {
	cp := make(map[common.Address]map[common.Hash]common.Hash, len(states))
	for addr, slots := range states {
		cp[addr] = map[common.Hash]common.Hash{}
		for key, value := range slots {
			cp[addr][key] = value
		}
	}
	return cp
}

func cloneStorageValueMaps(states map[common.Address]map[common.Hash]storageValue) map[common.Address]map[common.Hash]storageValue {
	cp := make(map[common.Address]map[common.Hash]storageValue, len(states))
	for addr, slots := range states {
		cp[addr] = map[common.Hash]storageValue{}
		for key, value := range slots {
			cp[addr][key] = value
		}
	}
	return cp
}

func cloneStorageWriteSet(states map[common.Address]map[common.Hash]struct{}) map[common.Address]map[common.Hash]struct{} {
	cp := make(map[common.Address]map[common.Hash]struct{}, len(states))
	for addr, slots := range states {
		cp[addr] = map[common.Hash]struct{}{}
		for key := range slots {
			cp[addr][key] = struct{}{}
		}
	}
	return cp
}

func cloneAddressSet(addrs map[common.Address]struct{}) map[common.Address]struct{} {
	cp := make(map[common.Address]struct{}, len(addrs))
	for addr := range addrs {
		cp[addr] = struct{}{}
	}
	return cp
}

func cloneUint256Map(values map[common.Address]*uint256.Int) map[common.Address]*uint256.Int {
	if values == nil {
		return nil
	}
	cp := make(map[common.Address]*uint256.Int, len(values))
	for addr, value := range values {
		if value == nil {
			cp[addr] = uint256.NewInt(0)
		} else {
			cp[addr] = value.Clone()
		}
	}
	return cp
}

func clonePreimages(preimages map[common.Hash][]byte) map[common.Hash][]byte {
	cp := make(map[common.Hash][]byte, len(preimages))
	for hash, preimage := range preimages {
		cp[hash] = cloneBytes(preimage)
	}
	return cp
}

func clearNestedHashMaps(values map[common.Address]map[common.Hash]common.Hash) {
	for _, slots := range values {
		clear(slots)
	}
	clear(values)
}

func clearNestedStorageWriteSets(values map[common.Address]map[common.Hash]struct{}) {
	for _, slots := range values {
		clear(slots)
	}
	clear(values)
}

func clearNestedStorageValueMaps(values map[common.Address]map[common.Hash]storageValue) {
	for _, slots := range values {
		clear(slots)
	}
	clear(values)
}

func clearAccountMap(values *map[common.Address]*nativeAccount) {
	if *values == nil {
		*values = map[common.Address]*nativeAccount{}
		return
	}
	clear(*values)
}

func clearAddressSet(values *map[common.Address]struct{}) {
	if *values == nil {
		*values = map[common.Address]struct{}{}
		return
	}
	clear(*values)
}

func clearBytesMap(values *map[common.Hash][]byte) {
	if *values == nil {
		*values = map[common.Hash][]byte{}
		return
	}
	clear(*values)
}

func clearUint256Map(values *map[common.Address]*uint256.Int) {
	if *values == nil {
		*values = map[common.Address]*uint256.Int{}
		return
	}
	clear(*values)
}

func cloneJournal(journal []nativeJournalEntry) []nativeJournalEntry {
	cp := make([]nativeJournalEntry, len(journal))
	for i, entry := range journal {
		cp[i] = entry
		if entry.account != nil {
			cp[i].account = entry.account.cloneMetadata()
		}
		if entry.balanceDelta != nil {
			cp[i].balanceDelta = entry.balanceDelta.Clone()
		}
		cp[i].preimage = cloneBytes(entry.preimage)
		cp[i].storage = cloneStorageValues(entry.storage)
	}
	return cp
}

func cloneStorageValues(values map[common.Hash]storageValue) map[common.Hash]storageValue {
	if values == nil {
		return nil
	}
	cp := make(map[common.Hash]storageValue, len(values))
	for key, value := range values {
		cp[key] = value
	}
	return cp
}

func cloneSnapshots(snapshots []nativeSnapshot) []nativeSnapshot {
	cp := make([]nativeSnapshot, len(snapshots))
	for i, snapshot := range snapshots {
		cp[i] = nativeSnapshot{
			journalLen:     snapshot.journalLen,
			refund:         snapshot.refund,
			logsLen:        snapshot.logsLen,
			journaledAddrs: cloneAddressSet(snapshot.journaledAddrs),
			err:            snapshot.err,
		}
	}
	return cp
}

func storageHash(values map[common.Hash]storageValue, key common.Hash) common.Hash {
	return values[key].value
}

func storageKeyUnion(a, b map[common.Hash]storageValue) []common.Hash {
	seen := map[common.Hash]struct{}{}
	for key := range a {
		seen[key] = struct{}{}
	}
	for key := range b {
		seen[key] = struct{}{}
	}
	keys := make([]common.Hash, 0, len(seen))
	for key := range seen {
		keys = append(keys, key)
	}
	sort.Slice(keys, func(i, j int) bool {
		return bytes.Compare(keys[i][:], keys[j][:]) < 0
	})
	return keys
}

func uint256FromBig(v *big.Int) (*uint256.Int, error) {
	if v == nil {
		return uint256.NewInt(0), nil
	}
	if v.Sign() < 0 {
		return uint256.NewInt(0), errStateBalanceUnderflow
	}
	u, overflow := uint256.FromBig(v)
	if overflow {
		return uint256.NewInt(0), errStateBalanceOverflow
	}
	if u == nil {
		return uint256.NewInt(0), nil
	}
	return u, nil
}

var _ vm.SeiStateDB = (*nativeStateDB)(nil)
