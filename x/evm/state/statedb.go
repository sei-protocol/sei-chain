package state

import (
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/state"
	"github.com/ethereum/go-ethereum/core/stateless"
	"github.com/ethereum/go-ethereum/core/tracing"
	ethtypes "github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/core/types/bal"
	"github.com/ethereum/go-ethereum/core/vm"
	"github.com/ethereum/go-ethereum/params"
	sdk "github.com/sei-protocol/sei-chain/sei-cosmos/types"
	"github.com/sei-protocol/sei-chain/utils"
	"github.com/sei-protocol/seilog"
)

var logger = seilog.NewLogger("x", "evm", "state")

// Initialized for each transaction individually
type DBImpl struct {
	ctx             sdk.Context
	snapshottedCtxs []sdk.Context

	tempState *TemporaryState
	journal   []journalEntry

	// codeCache memos runtime bytecode so repeated GetCode calls do not re-read
	// the KV store. nil disables caching (never lazily allocated): simulation /
	// RPC / trace DBs leave it nil so those paths do not retain large bytecode
	// for the statedb lifetime. Wasmd-entry deliver txs also leave it nil (see
	// NewDBImpl) so a nested CallEVM DBImpl cannot Finalize code into the same
	// Multistore while this memo stays warm. Mutations (SetCode /
	// RefreshCodeCache / account-code clear) are journaled per address so
	// RevertToSnapshot restores only those entries; GetCode fills are not
	// journaled. Cleanup / tracer reset clear the whole map. Copy() starts
	// empty when the parent had caching enabled.
	codeCache map[common.Address][]byte

	// If err is not nil at the end of the execution, the transaction will be rolled
	// back.
	err error
	// whenever this is set, the same error would also cause EVM to revert, which is
	// why we don't put it in `tempState`, since we still want to be able to access it later.
	precompileErr error

	// a temporary address that collects fees for this particular transaction so that there is
	// no single bottleneck for fee collection. Its account state and balance will be deleted
	// before the block commits
	coinbaseAddress    sdk.AccAddress
	coinbaseEvmAddress common.Address

	k          EVMKeeper
	simulation bool

	// finalised is whether Finalise completed for the current transaction. Only tracing reads it.
	finalised bool

	// for cases like bank.send_native, we want to suppress transfer events
	eventsSuppressed bool

	logger *tracing.Hooks
}

func NewDBImpl(ctx sdk.Context, k EVMKeeper, simulation bool) *DBImpl {
	feeCollector, _ := k.GetFeeCollectorAddress(ctx)
	s := &DBImpl{
		ctx:                ctx,
		k:                  k,
		snapshottedCtxs:    []sdk.Context{},
		coinbaseAddress:    GetCoinbaseAddress(ctx.TxIndex()),
		simulation:         simulation,
		tempState:          NewTemporaryState(),
		journal:            []journalEntry{},
		coinbaseEvmAddress: feeCollector,
	}
	// Enable the memo only for ordinary deliver txs. Wasmd-entry txs can nest a
	// second deliver DBImpl via CallEVM that Finalizes into this Multistore; a
	// warm outer memo would then disagree with store. Leave nil until wasm is
	// decommissioned and that nest path is gone. Nested CallEVM itself clears
	// EVMEntryViaWasmdPrecompile before NewDBImpl, so the inner DB still memos.
	if !simulation && !ctx.EVMEntryViaWasmdPrecompile() {
		s.codeCache = make(map[common.Address][]byte)
	}
	s.Snapshot() // take an initial snapshot for GetCommitted
	return s
}

func (s *DBImpl) DisableEvents() {
	s.eventsSuppressed = true
}

func (s *DBImpl) EnableEvents() {
	s.eventsSuppressed = false
}

func (s *DBImpl) SetLogger(logger *tracing.Hooks) {
	s.logger = logger
}

// for interface compliance
func (s *DBImpl) SetEVM(evm *vm.EVM) {}

// AddPreimage records a SHA3 preimage seen by the VM.
// AddPreimage performs a no-op since the EnablePreimageRecording flag is disabled
// on the vm.Config during state transitions. No store trie preimages are written
// to the database.
func (s *DBImpl) AddPreimage(_ common.Hash, _ []byte) {}

func (s *DBImpl) Cleanup() {
	s.tempState = nil
	s.logger = nil
	s.snapshottedCtxs = nil
	clear(s.codeCache)
}

func (s *DBImpl) CleanupForTracer() {
	txIdx := s.ctx.TxIndex()
	s.flushCtxs()
	if len(s.snapshottedCtxs) > 0 {
		s.ctx = s.snapshottedCtxs[0].WithTxIndex(txIdx)
	}
	s.beginTracedTx()
}

// ResetForTracer resets in-memory state for a new transaction without flushing
// the CacheMultiStore hierarchy. This is safe for concurrent use when copies of
// this statedb are being read from other goroutines, since it never calls
// CacheMultiStore.Write() on any shared store layer.
func (s *DBImpl) ResetForTracer() {
	// Freeze the superseded layer before clearing snapshottedCtxs, because
	// Snapshot() skips freezing when snapshottedCtxs is empty.
	if f, ok := s.ctx.MultiStore().(interface{ Freeze() }); ok {
		f.Freeze()
	}
	s.beginTracedTx()
}

// DiscardUnfinalisedForTracer drops the current transaction's changes unless Finalise completed
// and they are still in place. It reports whether the state is back to where the transaction began.
func (s *DBImpl) DiscardUnfinalisedForTracer() bool {
	// Reverting to the base snapshot removes it, so none left means the changes are already gone.
	if len(s.snapshottedCtxs) > 0 {
		if s.finalised {
			return false
		}
		s.ctx = s.snapshottedCtxs[0]
	}
	// This branches a new layer, because copies of this statedb may be reading the base.
	s.beginTracedTx()
	return true
}

// beginTracedTx clears the per-transaction state and takes the base snapshot of a new transaction.
func (s *DBImpl) beginTracedTx() {
	feeCollector, _ := s.k.GetFeeCollectorAddress(s.Ctx())
	s.coinbaseEvmAddress = feeCollector
	s.tempState = NewTemporaryState()
	s.journal = []journalEntry{}
	s.snapshottedCtxs = []sdk.Context{}
	s.err = nil
	s.precompileErr = nil
	s.finalised = false
	clear(s.codeCache)
	s.Snapshot()
}

func (s *DBImpl) Finalize() (surplus sdk.Int, err error) {
	if s.simulation {
		panic("should never call finalize on a simulation DB")
	}
	if s.err != nil {
		err = s.err
		return
	}

	// delete state of self-destructed accounts
	s.handleResidualFundsInDestructedAccounts(s.tempState)
	s.clearAccountStateIfDestructed(s.tempState)

	s.flushCtxs()
	// write all events in order
	for i := 1; i < len(s.snapshottedCtxs); i++ {
		s.flushEvents(s.snapshottedCtxs[i])
	}
	s.flushEvents(s.ctx)

	surplus = s.tempState.surplus
	return
}

func (s *DBImpl) flushCtxs() {
	if len(s.snapshottedCtxs) == 0 {
		return
	}
	// remove transient states
	// write cache to underlying
	s.flushCtx(s.ctx)
	// write all snapshotted caches in reverse order, except the very first one (base) which will be written by baseapp::runTx
	for i := len(s.snapshottedCtxs) - 1; i > 0; i-- {
		s.flushCtx(s.snapshottedCtxs[i])
	}
}

func (s *DBImpl) flushCtx(ctx sdk.Context) {
	ctx.MultiStore().(sdk.CacheMultiStore).Write()
}

func (s *DBImpl) flushEvents(ctx sdk.Context) {
	s.snapshottedCtxs[0].EventManager().EmitEvents(ctx.EventManager().Events())
}

// Backward-compatibility functions
func (s *DBImpl) Error() error {
	return s.Err()
}

func (s *DBImpl) GetStorageRoot(common.Address) common.Hash {
	return common.Hash{}
}

func (s *DBImpl) Copy() vm.SeiStateDB {
	newCtx := s.ctx.WithMultiStore(s.ctx.MultiStore().CacheMultiStore()).WithEventManager(sdk.NewEventManager())
	journal := make([]journalEntry, len(s.journal))
	copy(journal, s.journal)
	snapshots := make([]sdk.Context, len(s.snapshottedCtxs)+1)
	copy(snapshots, s.snapshottedCtxs)
	snapshots[len(s.snapshottedCtxs)] = s.ctx
	copied := &DBImpl{
		ctx:                newCtx,
		snapshottedCtxs:    snapshots,
		tempState:          s.tempState.DeepCopy(),
		journal:            journal,
		k:                  s.k,
		coinbaseAddress:    s.coinbaseAddress,
		coinbaseEvmAddress: s.coinbaseEvmAddress,
		simulation:         s.simulation,
		err:                s.err,
		precompileErr:      s.precompileErr,
		finalised:          s.finalised,
		logger:             s.logger,
	}
	// Deliver copies start with an empty cache (reload on demand). If the parent
	// had caching disabled (nil), keep it disabled — do not allocate.
	if s.codeCache != nil {
		copied.codeCache = make(map[common.Address][]byte)
	}
	return copied
}

// Finalise clears state and pre-SeiAmsterdam residual funds for accounts
// self-destructed in the current transaction.
func (s *DBImpl) Finalise(params.Rules) *bal.ConstructionBlockAccessList {
	if s.err != nil {
		return nil
	}
	s.handleResidualFundsInDestructedAccounts(s.tempState)
	s.clearAccountStateIfDestructed(s.tempState)
	clear(s.tempState.transientAccounts)
	s.finalised = true
	return nil
}

func (s *DBImpl) Commit(uint64, bool, bool) (common.Hash, error) {
	panic("Commit is not implemented and called unexpectedly")
}

// SetTxContext updates the context tx index and per-transaction coinbase address.
func (s *DBImpl) SetTxContext(_ common.Hash, txIndex int, _ uint32) {
	s.ctx = s.ctx.WithTxIndex(txIndex)
	s.coinbaseAddress = GetCoinbaseAddress(txIndex)
}

func (s *DBImpl) AccessEvents() *state.AccessEvents { return nil }

// CreateContract marks the account as created for EIP-6780 purposes.
// This is called regardless of whether the account previously existed
// (e.g., prefunded addresses), ensuring that contracts created and
// self-destructed in the same transaction are properly destroyed.
func (s *DBImpl) CreateContract(acc common.Address) {
	s.MarkAccount(acc, AccountCreated)
}

func (s *DBImpl) Witness() *stateless.Witness { return nil }

func (s *DBImpl) IntermediateRoot(params.Rules) common.Hash {
	panic("IntermediateRoot is not implemented and called unexpectedly")
}

func (s *DBImpl) TxIndex() int {
	return s.ctx.TxIndex()
}

func (s *DBImpl) Preimages() map[common.Hash][]byte {
	return map[common.Hash][]byte{}
}

func (s *DBImpl) SetPrecompileError(err error) {
	s.precompileErr = err
}

func (s *DBImpl) GetPrecompileError() error {
	return s.precompileErr
}

// ** TEST ONLY FUNCTIONS **//
func (s *DBImpl) Err() error {
	return s.err
}

func (s *DBImpl) WithErr(err error) {
	s.err = err
}

func (s *DBImpl) Ctx() sdk.Context {
	return s.ctx
}

func (s *DBImpl) WithCtx(ctx sdk.Context) {
	s.ctx = ctx
}

// storageOverride masks an account's persisted storage during simulation.
// committed is frozen at SetStorage time (tx-start view); current is mutable.
// A masked account never reads persisted slots; missing keys read as zero.
type storageOverride struct {
	committed map[string]common.Hash
	current   map[string]common.Hash
}

// deepCopy returns an independent copy of the overlay so mutations on one
// simulation/trace copy never bleed into another that shares a journal entry.
func (o *storageOverride) deepCopy() *storageOverride {
	cp := &storageOverride{
		committed: make(map[string]common.Hash, len(o.committed)),
		current:   make(map[string]common.Hash, len(o.current)),
	}
	for k, v := range o.committed {
		cp.committed[k] = v
	}
	for k, v := range o.current {
		cp.current[k] = v
	}
	return cp
}

// in-memory state that's generated by a specific
// EVM snapshot in a single transaction
type TemporaryState struct {
	logs                  []*ethtypes.Log
	transientStates       map[string]map[string]common.Hash
	transientAccounts     map[common.Address][]byte
	transientModuleStates map[string][]byte
	transientAccessLists  *accessList
	storageOverrides      map[common.Address]*storageOverride
	surplus               sdk.Int // in wei
}

func NewTemporaryState() *TemporaryState {
	return &TemporaryState{
		logs:                  []*ethtypes.Log{},
		transientStates:       make(map[string]map[string]common.Hash),
		transientAccounts:     make(map[common.Address][]byte),
		transientModuleStates: make(map[string][]byte),
		transientAccessLists:  &accessList{Addresses: make(map[common.Address]int), Slots: []map[common.Hash]struct{}{}},
		storageOverrides:      make(map[common.Address]*storageOverride),
		surplus:               utils.Sdk0,
	}
}

func (ts *TemporaryState) DeepCopy() *TemporaryState {
	res := &TemporaryState{}
	res.logs = make([]*ethtypes.Log, len(ts.logs))
	copy(res.logs, ts.logs)
	res.transientStates = make(map[string]map[string]common.Hash, len(ts.transientStates))
	for k, v := range ts.transientStates {
		res.transientStates[k] = make(map[string]common.Hash, len(v))
		for k2, v2 := range v {
			res.transientStates[k][k2] = v2
		}
	}
	res.transientAccounts = make(map[common.Address][]byte, len(ts.transientAccounts))
	for k, v := range ts.transientAccounts {
		res.transientAccounts[k] = v
	}
	res.transientModuleStates = make(map[string][]byte, len(ts.transientModuleStates))
	for k, v := range ts.transientModuleStates {
		res.transientModuleStates[k] = v
	}
	res.transientAccessLists = &accessList{}
	res.transientAccessLists.Addresses = make(map[common.Address]int, len(ts.transientAccessLists.Addresses))
	for k, v := range ts.transientAccessLists.Addresses {
		res.transientAccessLists.Addresses[k] = v
	}
	res.transientAccessLists.Slots = make([]map[common.Hash]struct{}, len(ts.transientAccessLists.Slots))
	for i, v := range ts.transientAccessLists.Slots {
		res.transientAccessLists.Slots[i] = make(map[common.Hash]struct{}, len(v))
		for k2, v2 := range v {
			res.transientAccessLists.Slots[i][k2] = v2
		}
	}
	res.storageOverrides = make(map[common.Address]*storageOverride, len(ts.storageOverrides))
	for k, v := range ts.storageOverrides {
		res.storageOverrides[k] = v.deepCopy()
	}
	res.surplus = sdk.NewIntFromBigInt(ts.surplus.BigInt())
	return res
}

func GetDBImpl(vmsdb vm.StateDB) *DBImpl {
	if sdb, ok := vmsdb.(*DBImpl); ok {
		return sdb
	}
	if inner, ok := state.UnwrapHookedState(vmsdb).(vm.StateDB); ok && inner != vmsdb {
		return GetDBImpl(inner)
	}
	return nil
}

var _ vm.SeiStateDB = (*DBImpl)(nil)
