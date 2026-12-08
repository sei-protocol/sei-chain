package evmrpc

// bench_state.go — the state mode of debug_benchProgram, written for the
// SLOAD pilot (gas-repricing opcodes/sload/PLAN.md). Everything here runs on
// the same discarded overlay as the rest of the endpoint; nothing reaches the
// canonical state.
//
// State mode adds, per request:
//
//   contract     install the arms' code at a REAL account address (code-only
//                override in the overlay) so SLOAD reads that account's live
//                storage through DBImpl -> keeper -> cachekv -> SC backend;
//   prepare      stateDB.Prepare(...) before the call, as a transaction does
//                (sender, destination, coinbase and the standard precompiles
//                enter the access list; one more cache layer);
//   a.prewarm    slots marked warm through AddSlotToAccessList before the
//                call — the access-list interface only, no read;
//   pretouch     one GetState per listed slot in a throwaway context before
//                the gate, so the data path is warm while the measured
//                transaction state stays protocol-cold;
//   verify       a separate diagnostic execution whose return data is compared
//                byte for byte with wantOut (every read, not a checksum);
//   diag         StateDB-boundary call counts and process-wide fault/alloc
//                deltas for one execution per arm (never during timed rounds);
//   view         "check" (default): a cache context of the node's check state,
//                the execution path, at whatever height the node is at when
//                the arm is built (recorded per round); "snapshot": a frozen
//                SC snapshot (SnapshotSCStore), which the composite store only
//                provides while flatkv is not engaged — the response says
//                which one served.
//
// The response's store block reports the composite SC store's effective and
// configured write modes, i.e. which backend (memiavl / flatkv) serves the
// evm store, read from the live root store rather than from configuration.

import (
	"errors"
	"fmt"

	"github.com/ethereum/go-ethereum/common"
	ethtypes "github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/core/vm"
	sdk "github.com/sei-protocol/sei-chain/sei-cosmos/types"
	sctypes "github.com/sei-protocol/sei-chain/sei-db/state_db/sc/types"
	"github.com/sei-protocol/sei-chain/x/evm/state"
)

// benchStoreApp is what the endpoint needs from the application: a handle on
// the root multistore, to report the SC write mode and to open SC snapshots.
type benchStoreApp interface {
	CommitMultiStore() sdk.CommitMultiStore
}

// BenchStore reports which state-commit backend serves the evm store.
type BenchStore struct {
	WriteMode  string `json:"writeMode"`  // effective write mode of the composite SC store; "" when the store does not expose one
	Configured string `json:"configured"` // configured mode ("auto" or a pin)
	BatchSize  int    `json:"batchSize"`  // migration batch size the node currently applies (NumKeysToMigratePerBlock)
	Note       string `json:"note"`
}

func (api *BenchAPI) storeInfo() BenchStore {
	var s BenchStore
	if api.app == nil {
		s.Note = "no app handle"
		return s
	}
	cms := api.app.CommitMultiStore()
	if g, ok := cms.(interface {
		GetWriteMode() (sctypes.WriteMode, bool)
	}); ok {
		if m, ok := g.GetWriteMode(); ok {
			s.WriteMode = string(m)
		}
	}
	if g, ok := cms.(interface {
		ConfiguredWriteMode() (sctypes.WriteMode, bool)
	}); ok {
		if m, ok := g.ConfiguredWriteMode(); ok {
			s.Configured = string(m)
		}
	}
	if g, ok := cms.(interface{ GetMigrationBatchSize() (int, bool) }); ok {
		if n, ok := g.GetMigrationBatchSize(); ok {
			s.BatchSize = n
		}
	}
	switch sctypes.WriteMode(s.WriteMode) {
	case sctypes.MemiavlOnly:
		s.Note = "evm store reads served by memiavl"
	case sctypes.MigrateEVM:
		s.Note = "evm migration in flight: migrated keys read from flatkv, the rest from memiavl with a flatkv fallback on miss (per-key boundary not exposed)"
	case sctypes.EVMMigrated, sctypes.MigrateCosmos, sctypes.FlatKVOnly:
		s.Note = "evm store reads served by flatkv"
	case "":
		s.Note = fmt.Sprintf("root store %T does not expose a write mode", cms)
	default:
		s.Note = "unrecognised write mode"
	}
	return s
}

// benchView is a frozen SC snapshot the arms can be built on instead of the
// moving check state. Nil means "check state".
type benchView struct {
	cms     sdk.CacheMultiStore
	version int64
	close   func()
}

// openSnapshotView tries SnapshotSCStore on the root store. The composite
// store returns nil once flatkv is engaged, which is reported as an error so
// the client can fall back explicitly rather than silently.
func (api *BenchAPI) openSnapshotView() (*benchView, error) {
	if api.app == nil {
		return nil, errors.New("snapshot view: no app handle")
	}
	cms := api.app.CommitMultiStore()
	rs, ok := cms.(interface {
		SnapshotSCStore() sctypes.Committer
		CacheMultiStoreFromCommitter(sctypes.Committer) (sdk.CacheMultiStore, error)
	})
	if !ok {
		return nil, fmt.Errorf("snapshot view: root store %T has no SC snapshot", cms)
	}
	snap := rs.SnapshotSCStore()
	if snap == nil {
		return nil, errors.New("snapshot view unavailable: SnapshotSCStore returned nil (flatkv engaged or no SC store)")
	}
	ms, err := rs.CacheMultiStoreFromCommitter(snap)
	if err != nil {
		if c, ok := snap.(interface{ Close() error }); ok {
			_ = c.Close()
		}
		return nil, fmt.Errorf("snapshot view: %w", err)
	}
	v := &benchView{cms: ms, version: snap.Version()}
	v.close = func() {
		if c, ok := snap.(interface{ Close() error }); ok {
			_ = c.Close()
		}
	}
	return v, nil
}

// benchCounts are the StateDB-boundary calls one execution made (diag mode).
type benchCounts struct {
	GetState               int `json:"getState"`
	GetCommittedState      int `json:"getCommittedState"`
	SlotInAccessList       int `json:"slotInAccessList"`
	AddSlotToAccessList    int `json:"addSlotToAccessList"`
	AddressInAccessList    int `json:"addressInAccessList"`
	AddAddressToAccessList int `json:"addAddressToAccessList"`
	SetState               int `json:"setState"`
}

// benchCountingDB wraps DBImpl and counts the calls the opcodes make across
// the StateDB boundary. Diag mode only: the timed path never sees it.
type benchCountingDB struct {
	*state.DBImpl
	c benchCounts
}

func (d *benchCountingDB) GetState(a common.Address, k common.Hash) common.Hash {
	d.c.GetState++
	return d.DBImpl.GetState(a, k)
}
func (d *benchCountingDB) GetCommittedState(a common.Address, k common.Hash) common.Hash {
	d.c.GetCommittedState++
	return d.DBImpl.GetCommittedState(a, k)
}
func (d *benchCountingDB) SlotInAccessList(a common.Address, k common.Hash) (bool, bool) {
	d.c.SlotInAccessList++
	return d.DBImpl.SlotInAccessList(a, k)
}
func (d *benchCountingDB) AddSlotToAccessList(a common.Address, k common.Hash) {
	d.c.AddSlotToAccessList++
	d.DBImpl.AddSlotToAccessList(a, k)
}
func (d *benchCountingDB) AddressInAccessList(a common.Address) bool {
	d.c.AddressInAccessList++
	return d.DBImpl.AddressInAccessList(a)
}
func (d *benchCountingDB) AddAddressToAccessList(a common.Address) {
	d.c.AddAddressToAccessList++
	d.DBImpl.AddAddressToAccessList(a)
}
func (d *benchCountingDB) SetState(a common.Address, k, v common.Hash) common.Hash {
	d.c.SetState++
	return d.DBImpl.SetState(a, k, v)
}

// BenchDiagArm is diag mode's record of one execution of one arm.
type BenchDiagArm struct {
	Counts     benchCounts `json:"counts"`
	MinFlt     int64       `json:"minFlt"`     // process-wide minor faults during the execution (aggregate: block execution included)
	MajFlt     int64       `json:"majFlt"`     // process-wide major faults
	AllocBytes uint64      `json:"allocBytes"` // process-wide Go heap allocation during the execution (aggregate)
	Ns         float64     `json:"ns"`         // stamped interval when the arm carries the timer, else whole call
	Height     int64       `json:"height"`
	GasUsed    uint64      `json:"gasUsed"`
}

// BenchVerifyResult is the outcome of the separate verification execution.
type BenchVerifyResult struct {
	OK            bool   `json:"ok"`
	Height        int64  `json:"height"`
	GasUsed       uint64 `json:"gasUsed"`
	OutLen        int    `json:"outLen"`
	FirstMismatch int    `json:"firstMismatch"` // index of the first differing 32-byte word, -1 when none
	NodeValue     string `json:"nodeValue"`     // the node's value at that word
	WantValue     string `json:"wantValue"`
	Note          string `json:"note"`
}

// benchExecOpts is the state-mode preparation applied to one execution.
type benchExecOpts struct {
	contract common.Address
	prepare  bool
	prewarm  ethtypes.AccessList
	view     *benchView       // frozen SC snapshot (memiavl only); nil = check state
	sealed   *benchSealedView // flatkv sealed-block view under the evm store key (bench_access.go); nil = check state
	diag     bool
	txMode   bool // deliver-transaction DBImpl variant (code memo on); see build
	// measurement-only extras (bench.go): extra EIPs for the bench EVM's own
	// jump table (vm.Config.ExtraEips) and the benchscope stamp level
	extraEips []int
	scope     int
}

// benchBuild is one freshly built EVM: a fresh cache context (or the snapshot
// view), a fresh DBImpl, the arm's code installed at opts.contract.
type benchBuild struct {
	evm      *vm.EVM
	db       *state.DBImpl
	cdb      *benchCountingDB // non-nil in diag mode
	codeMemo bool             // the DBImpl's deliver-tx code memo is enabled
	height   int64
}

func (b *benchBuild) counts() benchCounts {
	if b.cdb == nil {
		return benchCounts{}
	}
	return b.cdb.c
}

// applyPreparation runs Prepare and the prewarm list on a fresh build, in the
// order a transaction would see them, outside any clock.
func (b *benchBuild) applyPreparation(o benchExecOpts) {
	var db vm.StateDB = b.db
	if b.cdb != nil {
		db = b.cdb
	}
	if o.prepare {
		rules := b.evm.ChainConfig().Rules(b.evm.Context.BlockNumber, b.evm.Context.Random != nil, b.evm.Context.Time)
		dest := o.contract
		db.Prepare(rules, benchCaller, b.evm.Context.Coinbase, &dest, vm.ActivePrecompiles(rules), nil)
	}
	for _, t := range o.prewarm {
		db.AddAddressToAccessList(t.Address)
		for _, k := range t.StorageKeys {
			db.AddSlotToAccessList(t.Address, k)
		}
	}
}

// pretouch reads every listed slot once through a throwaway build.
func (api *BenchAPI) pretouch(list ethtypes.AccessList, o benchExecOpts) (int, error) {
	o.diag = false
	b, err := api.build(nil, nil, o)
	if err != nil {
		return 0, err
	}
	n := 0
	for _, t := range list {
		for _, k := range t.StorageKeys {
			_ = b.db.GetState(t.Address, k)
			n++
		}
	}
	return n, nil
}
