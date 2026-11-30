package evmrpc

// bench_access.go — debug_benchFirstAccess: the first-access (cache-miss)
// mode of the measurement endpoint, written for the SLOAD cache-miss pilot
// (gas-repricing opcodes/sload/PLAN.md §8). Like the rest of the endpoint it
// is experiment-only, disabled unless evm.enable_bench_api is set, and never
// touches canonical state: every execution runs on a discarded overlay.
//
// One request is one batch of up to benchAccessMaxKeys slots of ONE real
// account, executed as a sequence of runs on ONE read view:
//
//	B   read-free control: [PUSH32 key ; PUSH2 off ; MSTORE] × N between the
//	    stamps (stores the key where an A run stores the value)
//	F   first access: [PUSH32 key ; SLOAD ; PUSH2 off ; MSTORE] × N, then
//	    RETURN of the N values — the timed read IS the read that captures the
//	    values, no second read stands in for it
//	R   the same program again in a fresh transaction state (immediate reread)
//	H   the same program on a known-hot control set
//	W   the same program after an SSTORE prologue (outside the stamps) that
//	    writes wValues to the keys in the overlay: the write-layer control
//
// A-runs (F/R/H/W) and B differ by exactly N × SLOAD gas inside the stamps;
// B is padded to equal code length. Protocol-warm (warm: true) marks every
// key through AddSlotToAccessList before the call — the access-list
// interface only, no read; otherwise the first SLOAD is protocol-cold.
//
// View: "sealed" opens the flatkv store's view of the most recently sealed
// block (CommitStore.OpenView: a reservation that keeps that block readable
// and keeps later blocks out of the engine while held) and installs it under
// the evm store key of a cache context of the check state, so every evm-store
// read of the executions is answered from that one height through the same
// view manager, read cache, read pool and engine as the live route. Cosmos
// stores (bank, for the caller's balance) stay on the check state. The view
// is held for the whole request and released on return, bounded by holdMs.
// "check" is the moving-tip cache context of the earlier pilot.
//
// Trace: traceLevel 1 arms the sei-db read tracer (db_engine/view/read_trace.go)
// for the batch's engine keys around each A-run's call — every read of those
// keys in that window is attributed to the layer that answered it (versioned
// / cache / negative / scheduled miss / coalesced miss) with its wait; level 2
// additionally routes the scheduled engine reads through pebble's traced read
// and attaches block bytes, block bytes served from the block cache and block
// fetch time. The attribution is by key: the response says how many listed
// keys saw exactly one event, none, or more than one (the node keeps
// executing blocks), and how many reads of any key the storage manager served
// in the window.
//
// Nothing here chooses keys, orders runs or decides what a miss means; that
// is the client's (opcodes/sload/bench/miss) and the plan's.

import (
	"context"
	"errors"
	"fmt"
	"runtime"
	"time"

	"github.com/ethereum/go-ethereum/common"
	ethtypes "github.com/ethereum/go-ethereum/core/types"
	"github.com/holiman/uint256"

	"github.com/sei-protocol/sei-chain/sei-cosmos/store/cachekv"
	storetypes "github.com/sei-protocol/sei-chain/sei-cosmos/store/types"
	sdk "github.com/sei-protocol/sei-chain/sei-cosmos/types"
	"github.com/sei-protocol/sei-chain/sei-db/common/keys"
	"github.com/sei-protocol/sei-chain/sei-db/db_engine/view"
	gigatypes "github.com/sei-protocol/sei-chain/sei-db/state_db/giga/types"
	"github.com/sei-protocol/sei-chain/sei-db/state_db/sc/flatkv/ktype"
	sctypes "github.com/sei-protocol/sei-chain/sei-db/state_db/sc/types"
)

const (
	benchAccessMaxKeys   = 128
	benchAccessMaxRuns   = 24
	benchAccessMaxHold   = 5 * time.Second
	benchAccessMaxEvents = 8192
	benchAccessValueOff  = 64 // values land at mem[64 + 32 i]; the stamps use mem[32..64]
)

type BenchAccessRequest struct {
	Name       string         `json:"name"`
	Contract   common.Address `json:"contract"`   // the real account whose storage is read (code-only override)
	Keys       []common.Hash  `json:"keys"`       // its slots, in read order
	Runs       []string       `json:"runs"`       // sequence of B | F | R | H | W on the one view
	Warm       bool           `json:"warm"`       // protocol-warm through the access-list interface; false = protocol-cold
	Prepare    bool           `json:"prepare"`    // stateDB.Prepare before every call
	View       string         `json:"view"`       // "sealed" | "check"
	TraceLevel int            `json:"traceLevel"` // 0 none | 1 classify | 2 classify + engine statistics
	Diag       bool           `json:"diag"`       // StateDB-boundary call counts and process-wide faults/allocs per run
	PinCPU     int            `json:"pinCpu"`
	WValues    []common.Hash  `json:"wValues"` // W runs: the values the prologue writes (len == len(keys))
	HoldMs     float64        `json:"holdMs"`  // bound on the time the view is held; default 2000
}

// BenchDBStats is pebble's account of one engine read (trace level 2).
type BenchDBStats struct {
	Ns                int64  `json:"ns"`
	BlockBytes        uint64 `json:"blockBytes"`
	BlockBytesInCache uint64 `json:"blockBytesInCache"`
	BlockReadNs       int64  `json:"blockReadNs"`
	Points            uint64 `json:"points"`
	Seeks             int    `json:"seeks"`
}

// BenchReadEvent is one traced read of one of the batch's keys.
type BenchReadEvent struct {
	Idx     int           `json:"idx"` // index into the request's keys
	Manager string        `json:"manager"`
	Version uint64        `json:"version"`
	Outcome string        `json:"outcome"`
	Found   bool          `json:"found"`
	Len     int           `json:"len"`
	Seq     uint64        `json:"seq"`
	StartNs int64         `json:"startNs"`
	TotalNs int64         `json:"totalNs"`
	WaitNs  int64         `json:"waitNs"`
	DB      *BenchDBStats `json:"db,omitempty"`
}

// BenchTraceSummary reduces one run's events.
type BenchTraceSummary struct {
	Level             int            `json:"level"`
	TotalReads        int64          `json:"totalReads"` // every storage-manager read while armed, any key
	Matched           int64          `json:"matched"`
	Dropped           int64          `json:"dropped"`
	ArmedNs           int64          `json:"armedNs"`
	KeysOne           int            `json:"keysOne"`  // listed keys with exactly one event
	KeysNone          int            `json:"keysNone"` // listed keys with no event (answered above the view manager)
	KeysMore          int            `json:"keysMore"` // listed keys with more than one event (another reader, or a prologue read)
	Outcomes          map[string]int `json:"outcomes"`
	WaitNsSum         int64          `json:"waitNsSum"`
	DBNsSum           int64          `json:"dbNsSum"`
	BlockBytes        uint64         `json:"blockBytes"`
	BlockBytesInCache uint64         `json:"blockBytesInCache"`
	BlockReadNsSum    int64          `json:"blockReadNsSum"`
	FileReads         int            `json:"fileReads"` // scheduled reads whose block bytes were not all in the block cache
}

type BenchAccessRun struct {
	Run        string             `json:"run"`
	Ns         float64            `json:"ns"` // stamped interval
	GasUsed    uint64             `json:"gasUsed"`
	TimedGas   uint64             `json:"timedGas"` // gas1 - gas2
	Height     int64              `json:"height"`
	Values     []common.Hash      `json:"values,omitempty"` // A-runs: the values the timed execution returned
	Events     []BenchReadEvent   `json:"events,omitempty"`
	Trace      *BenchTraceSummary `json:"trace,omitempty"`
	Counts     *benchCounts       `json:"counts,omitempty"`
	MinFlt     int64              `json:"minFlt"`
	MajFlt     int64              `json:"majFlt"`
	AllocBytes uint64             `json:"allocBytes"`
	WallNs     int64              `json:"wallNs"` // whole evm.Call
	Note       string             `json:"note,omitempty"`
}

type BenchAccessResponse struct {
	Name     string           `json:"name"`
	View     string           `json:"view"` // "sealed@<height>" | "check@<height>"
	Height   int64            `json:"height"`
	Store    *BenchStore      `json:"store"`
	Runs     []BenchAccessRun `json:"runs"`
	HoldMs   float64          `json:"holdMs"`
	Pinned   bool             `json:"pinned"`
	PinCPU   int              `json:"pinCpu"`
	Sibling  int              `json:"sibling"`
	Before   BenchRuntime     `json:"before"`
	After    BenchRuntime     `json:"after"`
	BusyPin  float64          `json:"busyPin"`
	BusySib  float64          `json:"busySib"`
	BusyAll  float64          `json:"busyAll"`
	GoVer    string           `json:"goVersion"`
	GateNote string           `json:"gateNote,omitempty"`
}

// ---------- sealed view ----------

// benchSealedView is a reservation on the flatkv store's most recently sealed block.
type benchSealedView struct {
	view   gigatypes.StateView
	height int64
	key    sdk.StoreKey
	t0     time.Time
}

// openSealedView reaches the flatkv backend through the root store's SC accessor and opens its view.
func (api *BenchAPI) openSealedView() (v *benchSealedView, err error) {
	if api.app == nil {
		return nil, errors.New("sealed view: no app handle")
	}
	cms := api.app.CommitMultiStore()
	rs, ok := cms.(interface{ SCStore() sctypes.Committer })
	if !ok {
		return nil, fmt.Errorf("sealed view: root store %T exposes no SC store", cms)
	}
	sc := rs.SCStore()
	fk, ok := sc.(interface {
		FlatKV() gigatypes.LiveStateStore
	})
	if !ok {
		return nil, fmt.Errorf("sealed view: SC store %T is not the composite store", sc)
	}
	store := fk.FlatKV()
	if store == nil {
		return nil, errors.New("sealed view unavailable: flatkv is not engaged on this node")
	}
	defer func() {
		if r := recover(); r != nil {
			v, err = nil, fmt.Errorf("sealed view: %v", r)
		}
	}()
	sv := store.OpenView()
	return &benchSealedView{view: sv, height: sv.GetBlockHeight(), key: api.keeper.GetStoreKey(), t0: time.Now()}, nil
}

func (v *benchSealedView) close() {
	if v != nil && v.view != nil {
		v.view.Close()
		v.view = nil
	}
}

// benchViewKV answers point reads of the evm store from the sealed view and leaves everything else
// (iteration, store type, cache wrapping) to the check-state store it replaces. Writes never reach
// it: the cachekv layer above buffers them and is never written through.
type benchViewKV struct {
	sdk.KVStore
	view gigatypes.StateView
}

func (b *benchViewKV) Get(key []byte) []byte {
	v, found := b.view.Get(keys.EVMStoreKey, key)
	if !found {
		return nil
	}
	return v
}

func (b *benchViewKV) Has(key []byte) bool {
	_, found := b.view.Get(keys.EVMStoreKey, key)
	return found
}

// install swaps the evm store of a cache multistore for a fresh cachekv over the sealed view.
func (v *benchSealedView) install(ms sdk.MultiStore) sdk.MultiStore {
	return ms.SetKVStores(func(k sdk.StoreKey, s sdk.KVStore) sdk.CacheWrap {
		if k.Name() == v.key.Name() {
			return cachekv.NewStore(&benchViewKV{KVStore: s, view: v.view}, k, storetypes.DefaultCacheSizeLimit)
		}
		return s.(sdk.CacheWrap)
	})
}

// ---------- programs ----------

// accessCode builds one run's program. sload=false is the read-free control, padded to equal length.
// Memory is expanded to 64 + 32N bytes first; the stamps use mem[32..64]; values go at mem[64 + 32 i].
func accessCode(ks []common.Hash, sload bool, prologue []byte) []byte {
	n := len(ks)
	last := uint64(benchAccessValueOff + 32*n - 1)
	var code []byte
	code = append(code, opPUSH1, 0x00, opPUSH2, byte(last>>8), byte(last), opMSTORE8)
	code = append(code, prologue...)
	code = append(code, benchStamp...)
	for i, k := range ks {
		off := uint64(benchAccessValueOff + 32*i)
		code = append(code, opPUSH32)
		code = append(code, k[:]...)
		if sload {
			code = append(code, opSLOAD)
		}
		code = append(code, opPUSH2, byte(off>>8), byte(off), opMSTORE)
	}
	code = append(code, benchStamp...)
	size := uint64(32 * n)
	code = append(code, opPUSH2, byte(size>>8), byte(size), opPUSH1, benchAccessValueOff, opRETURN)
	if !sload {
		for range ks {
			code = append(code, opSTOP) // dead bytes: equal code length
		}
	}
	return code
}

// accessWritePrologue is the W control's SSTORE prologue: PUSH32 value PUSH32 key SSTORE per pair.
func accessWritePrologue(ks, vs []common.Hash) []byte {
	var out []byte
	for i := range ks {
		out = append(out, opPUSH32)
		out = append(out, vs[i][:]...)
		out = append(out, opPUSH32)
		out = append(out, ks[i][:]...)
		out = append(out, opSSTORE)
	}
	return out
}

const (
	opSTOP    = 0x00
	opMSTORE  = 0x52
	opMSTORE8 = 0x53
	opSLOAD   = 0x54
	opSSTORE  = 0x55
	opPOP     = 0x50
	opGAS     = 0x5a
	opPUSH1   = 0x60
	opPUSH2   = 0x61
	opPUSH3   = 0x62
	opPUSH32  = 0x7f
	opSCALL   = 0xfa
	opRETURN  = 0xf3

	benchStampGas     = 128
	benchStampColdGas = 2500
	benchColdSload    = 2100
	benchWarmSload    = 100
	benchPerKeyBase   = 9 // PUSH32 3 + PUSH2 3 + MSTORE 3
)

// benchStamp is the timer sequence of the memops study: mem[32..64] = GAS;
// STATICCALL(100000, 0xc10c, 32, 32, 0, 0); POP.
var benchStamp = []byte{
	opGAS,
	opPUSH1, 0x20, opMSTORE,
	opPUSH1, 0x00, opPUSH1, 0x00, opPUSH1, 0x20, opPUSH1, 0x20,
	opPUSH2, 0xc1, 0x0c,
	opPUSH3, 0x01, 0x86, 0xa0,
	opSCALL, opPOP,
}

// ---------- the method ----------

func (api *BenchAPI) BenchFirstAccess(ctx context.Context, req BenchAccessRequest) (*BenchAccessResponse, error) {
	if api == nil {
		return nil, errors.New("bench api not enabled")
	}
	select {
	case api.sem <- struct{}{}:
		defer func() { <-api.sem }()
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	n := len(req.Keys)
	if n == 0 || n > benchAccessMaxKeys {
		return nil, fmt.Errorf("keys must be 1..%d", benchAccessMaxKeys)
	}
	if len(req.Runs) == 0 || len(req.Runs) > benchAccessMaxRuns {
		return nil, fmt.Errorf("runs must be 1..%d", benchAccessMaxRuns)
	}
	for _, r := range req.Runs {
		switch r {
		case "B", "F", "R", "H", "W":
		default:
			return nil, fmt.Errorf("run %q: want B, F, R, H or W", r)
		}
		if r == "W" && len(req.WValues) != n {
			return nil, errors.New("W runs need wValues, one per key")
		}
	}
	if req.TraceLevel < 0 || req.TraceLevel > 2 {
		return nil, errors.New("traceLevel must be 0, 1 or 2")
	}
	hold := time.Duration(req.HoldMs * float64(time.Millisecond))
	if hold <= 0 {
		hold = 2 * time.Second
	}
	if hold > benchAccessMaxHold {
		hold = benchAccessMaxHold
	}

	resp := &BenchAccessResponse{Name: req.Name, PinCPU: req.PinCPU, Sibling: -1, GoVer: runtime.Version()}
	st := api.storeInfo()
	resp.Store = &st

	// ---------- pin ----------
	if req.PinCPU >= 0 {
		runtime.LockOSThread()
		restore, err := benchPin(req.PinCPU)
		if err != nil {
			runtime.UnlockOSThread()
			return nil, fmt.Errorf("pin: %w", err)
		}
		defer func() {
			restore()
			runtime.UnlockOSThread()
		}()
		resp.Pinned = true
		resp.Sibling = benchSiblingOf(req.PinCPU)
	}

	// ---------- view ----------
	opts := benchExecOpts{contract: req.Contract, prepare: req.Prepare, diag: req.Diag}
	switch req.View {
	case "sealed":
		v, err := api.openSealedView()
		if err != nil {
			return nil, err
		}
		defer v.close()
		opts.sealed = v
		resp.Height = v.height
		resp.View = fmt.Sprintf("sealed@%d", v.height)
	case "", "check":
		b0, err := api.build(nil, nil, opts)
		if err != nil {
			return nil, err
		}
		resp.Height = b0.height
		resp.View = fmt.Sprintf("check@%d", b0.height)
	default:
		return nil, fmt.Errorf("view must be sealed or check, got %q", req.View)
	}
	t0 := time.Now()

	// the engine keys the tracer lists: evm/ <storage prefix> addr slot
	physKeys := make([][]byte, n)
	idxOf := make(map[string]int, n)
	for i, k := range req.Keys {
		stripped := make([]byte, 0, 52)
		stripped = append(stripped, req.Contract[:]...)
		stripped = append(stripped, k[:]...)
		physKeys[i] = ktype.BuildPhysicalEVMKey(keys.EVMKeyStorage, stripped)
		idxOf[string(physKeys[i])] = i
	}
	prewarm := accessPrewarm(req)

	// ---------- runs ----------
	cpu0 := benchCPUTimes()
	resp.Before = benchRuntime()
	for _, run := range req.Runs {
		if time.Since(t0) > hold {
			resp.GateNote = fmt.Sprintf("stopped before run %s: view held longer than %s", run, hold)
			break
		}
		if err := ctx.Err(); err != nil {
			resp.GateNote = fmt.Sprintf("stopped before run %s: %v", run, err)
			break
		}
		r := api.accessRun(run, req, opts, prewarm, physKeys, idxOf)
		resp.Runs = append(resp.Runs, r)
		if r.Note != "" && resp.GateNote == "" && len(r.Note) > 4 && r.Note[:4] == "FAIL" {
			resp.GateNote = r.Note
			break
		}
	}
	resp.HoldMs = float64(time.Since(t0).Microseconds()) / 1e3
	resp.After = benchRuntime()
	cpu1 := benchCPUTimes()
	resp.BusyPin, resp.BusySib, resp.BusyAll = -1, -1, -1
	if busy := benchBusyBetween(cpu0, cpu1); len(busy) > 0 {
		sum := 0.0
		for _, v := range busy {
			sum += v
		}
		resp.BusyAll = sum / float64(len(busy))
		if req.PinCPU >= 0 && req.PinCPU < len(busy) {
			resp.BusyPin = busy[req.PinCPU]
			if resp.Sibling >= 0 && resp.Sibling < len(busy) {
				resp.BusySib = busy[resp.Sibling]
			}
		}
	}
	return resp, nil
}

// accessPrewarm is the access-list preparation of a protocol-warm request: every key through the
// interface, no read.
func accessPrewarm(req BenchAccessRequest) ethtypes.AccessList {
	if !req.Warm {
		return nil
	}
	return ethtypes.AccessList{{Address: req.Contract, StorageKeys: req.Keys}}
}

// accessRun executes one run on a fresh build and returns what it saw.
func (api *BenchAPI) accessRun(run string, req BenchAccessRequest, opts benchExecOpts, prewarm ethtypes.AccessList,
	physKeys [][]byte, idxOf map[string]int) BenchAccessRun {
	n := len(req.Keys)
	r := BenchAccessRun{Run: run}
	sload := run != "B"
	var prologue []byte
	if run == "W" {
		prologue = accessWritePrologue(req.Keys, req.WValues)
	}
	arm := &BenchArm{Code: accessCode(req.Keys, sload, prologue)}
	tp := &benchTimer{}
	opts.prewarm = prewarm
	b, err := api.build(arm, tp, opts)
	if err != nil {
		r.Note = "FAIL build: " + err.Error()
		return r
	}
	r.Height = b.height
	b.applyPreparation(opts)
	if b.cdb != nil {
		b.cdb.c = benchCounts{}
	}
	var tr *view.ReadTracer
	if req.TraceLevel > 0 && sload {
		tr, err = view.ArmReadTrace(physKeys, view.ReadTraceConfig{Level: req.TraceLevel, MaxEvents: benchAccessMaxEvents})
		if err != nil {
			r.Note = "FAIL arm trace: " + err.Error()
			return r
		}
	}
	var f0min, f0maj int64
	var alloc0 uint64
	if opts.diag {
		f0min, f0maj = benchFaults()
		alloc0 = benchAllocBytes()
	}
	t0 := time.Now()
	out, left, callErr := b.evm.Call(benchCaller, opts.contract, nil, benchGasLimit, uint256.NewInt(0))
	wall := time.Since(t0)
	var tres *view.ReadTraceResult
	if tr != nil {
		res := tr.Disarm()
		tres = &res
	}
	r.WallNs = wall.Nanoseconds()
	r.GasUsed = benchGasLimit - left
	if opts.diag {
		f1min, f1maj := benchFaults()
		r.MinFlt, r.MajFlt = f1min-f0min, f1maj-f0maj
		r.AllocBytes = benchAllocBytes() - alloc0
		c := b.counts()
		r.Counts = &c
	}
	if callErr != nil {
		r.Note = "FAIL call: " + callErr.Error()
		return r
	}
	if tp.n != 2 {
		r.Note = fmt.Sprintf("FAIL timer stamped %d times, want 2", tp.n)
		return r
	}
	r.Ns = float64(tp.t[1].Sub(tp.t[0]).Nanoseconds())
	r.TimedGas = tp.g[0] - tp.g[1]
	// gate: the stamped section must be the analytic figure (cold or warm timer address)
	opGas := uint64(0)
	if sload {
		opGas = benchColdSload
		if req.Warm || run == "W" {
			opGas = benchWarmSload
		}
	}
	section := uint64(n) * (benchPerKeyBase + opGas)
	switch r.TimedGas {
	case benchStampGas + section:
	case benchStampGas + benchStampColdGas + section:
	default:
		r.Note = fmt.Sprintf("FAIL timed-section gas %d != %d (+%d) with opGas %d", r.TimedGas, benchStampGas+section, benchStampColdGas, opGas)
		return r
	}
	if len(out) != 32*n {
		r.Note = fmt.Sprintf("FAIL return data %d bytes, want %d", len(out), 32*n)
		return r
	}
	if sload {
		r.Values = make([]common.Hash, n)
		for i := range r.Values {
			copy(r.Values[i][:], out[32*i:32*i+32])
		}
	}
	if tres != nil {
		r.Trace, r.Events = summarizeTrace(req.TraceLevel, tres, idxOf, n)
	}
	return r
}

func summarizeTrace(level int, res *view.ReadTraceResult, idxOf map[string]int, n int) (*BenchTraceSummary, []BenchReadEvent) {
	s := &BenchTraceSummary{Level: level, TotalReads: res.TotalReads, Matched: res.Matched, Dropped: res.Dropped,
		ArmedNs: res.Armed.Nanoseconds(), Outcomes: map[string]int{}}
	perKey := make([]int, n)
	events := make([]BenchReadEvent, 0, len(res.Events))
	for _, ev := range res.Events {
		idx, ok := idxOf[ev.Key]
		if !ok {
			idx = -1
		} else {
			perKey[idx]++
		}
		e := BenchReadEvent{Idx: idx, Manager: ev.Manager, Version: ev.Version, Outcome: ev.Outcome.String(), Found: ev.Found,
			Len: ev.Len, Seq: ev.Seq, StartNs: ev.Start.Nanoseconds(), TotalNs: ev.Total.Nanoseconds(), WaitNs: ev.Wait.Nanoseconds()}
		s.Outcomes[e.Outcome]++
		s.WaitNsSum += e.WaitNs
		if ev.DB != nil {
			e.DB = &BenchDBStats{Ns: ev.DB.Duration.Nanoseconds(), BlockBytes: ev.DB.BlockBytes, BlockBytesInCache: ev.DB.BlockBytesInCache,
				BlockReadNs: ev.DB.BlockReadDuration.Nanoseconds(), Points: ev.DB.PointCount, Seeks: ev.DB.Seeks}
			s.DBNsSum += e.DB.Ns
			s.BlockBytes += e.DB.BlockBytes
			s.BlockBytesInCache += e.DB.BlockBytesInCache
			s.BlockReadNsSum += e.DB.BlockReadNs
			if e.DB.BlockBytes > e.DB.BlockBytesInCache {
				s.FileReads++
			}
		}
		events = append(events, e)
	}
	for _, c := range perKey {
		switch {
		case c == 0:
			s.KeysNone++
		case c == 1:
			s.KeysOne++
		default:
			s.KeysMore++
		}
	}
	return s, events
}
