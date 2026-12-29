package evmrpc

// bench.go — debug_benchProgram: a measurement-only endpoint that times two
// matched EVM programs INSIDE the node process, with the node's own heap,
// allocator, garbage collector and scheduler around them.
//
// This exists for one study (gas-repricing, cross-cutting/memops-in-production)
// and is never meant for a release line. It is disabled unless
// `evm.enable_bench_api = true` is set in app.toml, and it refuses when it
// is not registered. It executes nothing against chain state: every call
// builds its EVM on a cache context of the latest committed state, installs
// the request's contracts there, and discards the context afterwards.
//
// Method shape (one call = one cell):
//
//	debug_benchProgram({name, a:{code,calldata,extra,gas,wantOut,wantTimedGas}, b:{...}|null,
//	                    precompile:{addr,input,wantOut,wantGas}|null,
//	                    n, opGas, gate:"diff"|"equal"|"abs",
//	                    rounds, batchNs, pinCpu, timed, roundGapNs})
//	-> {gateOk, gateNote, gasA, gasB, itersA, itersB, timedGasA, timedGasB,
//	    rounds:[{round, order, nsA, nsB}], runtime:{before, after},
//	    busyPin, busySib, busyAll, height, pinned}
//
// Timed mode (timed: true; the large-working-set cells of PLAN §3): each arm
// carries its own timing boundary — an experiment-only precompile at
// benchTimerAddr that records time.Now() and the GAS value the program
// hands it, twice per call. One call is one batch (itersA = itersB = 1) and
// the round's nsA/nsB are the stamped intervals, so preparation (memory
// expansion, page touch, warm-up sweeps) and verification lie outside the
// clock while the interpreter and opcodes are the release ones. The gate
// checks the return data against wantOut and gas1 − gas2 against
// wantTimedGas; the two arms must use equal total gas. roundGapNs sleeps
// between rounds so the probe does not keep the node under sustained load.
//
// Both arms run in every round, in alternating order; the client differences
// them within the round. Batches are sized by a pilot to ~batchNs. The gas
// gate is the same one the out-of-process harness applies: EVM-reported gas
// per arm must equal the analytic figure the client computed, and the arms
// must differ by exactly n×opGas (or be equal, or — for a precompile — the
// output must equal an independently computed expectation and RequiredGas
// must match).
//
// Programs run through evm.Call on the contract address the code was
// installed at, which is exactly how the parametric harness ran them
// (runtime.Call → evm.Call), so figures are comparable. The precompile
// control calls pc.Run directly — no CALL frame, no result cache.
//
// State mode (bench_state.go): contract, prepare, a.prewarm, pretouch,
// verify, verifyAfter, diag, view — written for the SLOAD pilot; every round
// also carries the height each arm was built on, and the response reports
// the SC store's write mode (memiavl / flatkv) read from the live root store.
//
// Pinning: pinCpu >= 0 locks the handling goroutine to its OS thread and
// sets that thread's affinity to the one vCPU for the duration of the call,
// restoring the previous mask afterwards. It restricts the measuring
// thread; it reserves nothing. GOGC and GOMAXPROCS are never touched.

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"math/big"
	"os"
	"reflect"
	"runtime"
	rtmetrics "runtime/metrics"
	"sync"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/ethereum/go-ethereum/core/tracing"
	ethtypes "github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/core/vm"
	"github.com/holiman/uint256"
	sdk "github.com/sei-protocol/sei-chain/sei-cosmos/types"
	"github.com/sei-protocol/sei-chain/sei-cosmos/version"
	"github.com/sei-protocol/sei-chain/utils/benchscope"
	"github.com/sei-protocol/sei-chain/x/evm/keeper"
	"github.com/sei-protocol/sei-chain/x/evm/state"
	"github.com/sei-protocol/sei-chain/x/evm/types"
)

const (
	benchGasLimit     = 500_000_000
	benchMaxCode      = 64 << 10
	benchMaxCalldata  = 64 << 20 // timed mode ships an address table (32 B per cache line)
	benchMaxRounds    = 2000
	benchMaxBatchNs   = 20e6
	benchMaxIters     = 5_000_000
	benchMaxDuration  = 120 * time.Second
	benchDefaultSlots = 8
)

var benchCaller = common.HexToAddress("0x00000000000000000000000000000000c0de00ca")
var benchContract = common.HexToAddress("0x00000000000000000000000000000000c0de0001")

// benchTimerAddr is the timing boundary of timed mode; the same address the
// out-of-process harness installs (memops-prod pkg/ws.go timerAddr).
var benchTimerAddr = common.HexToAddress("0x000000000000000000000000000000000000c10c")

// benchTimer records the first two stamps of one call.
type benchTimer struct {
	t [2]time.Time
	g [2]uint64
	n int
}

func (t *benchTimer) RequiredGas([]byte) uint64 { return 0 }
func (t *benchTimer) Run(_ *vm.EVM, _, _ common.Address, input []byte, _ *big.Int, _, _ bool, _ *tracing.Hooks) ([]byte, error) {
	now := time.Now()
	if t.n < 2 {
		t.t[t.n] = now
		t.g[t.n] = new(big.Int).SetBytes(input).Uint64()
	}
	t.n++
	return nil, nil
}

type BenchAPI struct {
	keeper      *keeper.Keeper
	ctxProvider func(int64) sdk.Context
	app         benchStoreApp // root multistore handle: SC write mode, SC snapshots (state mode)
	sem         chan struct{}
	// capture mode (bench_capture.go): Memory objects held out of the pool
	held   []*vm.Memory
	heldMu sync.Mutex
}

func NewBenchAPI(k *keeper.Keeper, ctxProvider func(int64) sdk.Context, maxConcurrent uint64, app benchStoreApp) *BenchAPI {
	if maxConcurrent == 0 {
		maxConcurrent = benchDefaultSlots
	}
	return &BenchAPI{keeper: k, ctxProvider: ctxProvider, app: app, sem: make(chan struct{}, maxConcurrent)}
}

type BenchArm struct {
	Code     hexutil.Bytes                    `json:"code"`
	Calldata hexutil.Bytes                    `json:"calldata"`
	Extra    map[common.Address]hexutil.Bytes `json:"extra"`
	Gas      uint64                           `json:"gas"` // analytic expectation; 0 = not checked
	// timed mode only
	WantOut      hexutil.Bytes `json:"wantOut"`      // expected return data
	WantTimedGas uint64        `json:"wantTimedGas"` // expected gas1 - gas2 across the two stamps (cold timer address)
	// state mode only (bench_state.go)
	Prewarm ethtypes.AccessList `json:"prewarm"` // slots marked warm through AddSlotToAccessList before the call; no read
}

type BenchPrecompile struct {
	Addr    common.Address `json:"addr"`
	Input   hexutil.Bytes  `json:"input"`
	WantOut hexutil.Bytes  `json:"wantOut"`
	WantGas uint64         `json:"wantGas"`
}

type BenchRequest struct {
	Name       string           `json:"name"`
	A          *BenchArm        `json:"a"`
	B          *BenchArm        `json:"b"`
	Precompile *BenchPrecompile `json:"precompile"`
	N          int              `json:"n"`
	OpGas      uint64           `json:"opGas"`
	Gate       string           `json:"gate"` // diff | equal | abs
	Rounds     int              `json:"rounds"`
	BatchNs    float64          `json:"batchNs"`
	PinCPU     int              `json:"pinCpu"`
	ItersA     int              `json:"itersA"` // 0 = size by pilot
	ItersB     int              `json:"itersB"`
	Timed      bool             `json:"timed"`      // arms carry their own timing boundary (see header)
	RoundGapNs float64          `json:"roundGapNs"` // sleep between rounds; 0 = none
	// state mode (bench_state.go; SLOAD pilot)
	Contract    *common.Address     `json:"contract"`    // install the arms' code at this real account (code-only override); nil = benchContract
	Prepare     bool                `json:"prepare"`     // stateDB.Prepare before every call, as a transaction does
	Pretouch    ethtypes.AccessList `json:"pretouch"`    // read each listed slot once in a throwaway context before the gate
	Verify      *BenchArm           `json:"verify"`      // separate diagnostic execution: return data must equal its wantOut byte for byte
	VerifyAfter bool                `json:"verifyAfter"` // run the verify execution after the rounds instead of before
	Diag        bool                `json:"diag"`        // one counted execution per arm (StateDB-boundary calls, faults, allocs); rounds still run
	View        string              `json:"view"`        // "" | "check" (check-state cache context, moving tip) | "snapshot" (frozen SC snapshot; error when unavailable)
	TxMode      bool                `json:"txMode"`      // build the StateDB as a deliver transaction does (simulation=false: deliver-tx code memo on); writes still land in the discarded overlay
	// capture mode (bench_capture.go; CODECOPY address-layout study), batch path only
	Capture   bool `json:"capture"`   // per batch: an instrumented execution before and after the timed loop records the code / memory backing slices and operands at captureOp
	CaptureOp byte `json:"captureOp"` // opcode to capture; 0 = CODECOPY (0x39)
	// CaptureOps (capture mode): every instance of any listed opcode — 0x00 (STOP) included — is logged
	// in the instrumented executions (depth, pc, memory length / capacity / base, Memory object), bounded.
	CaptureOps hexutil.Bytes `json:"captureOps"`
	// BatchDiag: process-wide page-fault, allocation and GC-cycle deltas around every timed batch (read outside the clock).
	BatchDiag  bool `json:"batchDiag"`
	SubBatches int  `json:"subBatches"` // timed batches per build (allocation generation); 0 or 1 = one
	HoldMem    int  `json:"holdMem"`    // > 0: after each batch keep the frame's pooled Memory referenced (≤ 32 live) so the next build allocates fresh backing
	// scope stamps (utils/benchscope; P-256 scope study): timed mode only. 1 = P entry/exit, 2 = P and V (nested)
	Scope int `json:"scope"`
	// paired precompile arm (MODEXP declared-length study): direct Run of a second input, AB/BA interleaved like program arms
	PrecompileB *BenchPrecompile `json:"precompileB"`
	// extra EIPs enabled on the bench EVM's own jump table only (vm.Config.ExtraEips; MCOPY gas variants 99001/99002)
	ExtraEips []int `json:"extraEips"`
	// bn256ScalarMul split-stage mode (bench_bn256.go)
	Bn256 *BenchBn256 `json:"bn256"`
	// bytecode-analysis mode (bench_bitmap.go): the production PUSH-data bitmap builder on a supplied code
	Bitmap *BenchBitmap `json:"bitmap"`
	// journal-rollback mode (bench_journal.go): the production journal walk on prepared DBImpl fixtures
	Journal *BenchJournal `json:"journal"`
	// call-output-copy isolation mode (bench_memset.go): the production Memory.Set copy outside a CALL, paired A/B
	Memset *BenchMemset `json:"memset"`
	// direct memory-expansion mode (bench_mexp.go): MemoryGasCost + Resize on fresh frames for a size list, paired A/B
	Mexp *BenchMexp `json:"mexp"`
	// TSTORE map-creation mode (bench_tmap.go): the production DBImpl.SetTransientState call on fresh fixtures, with or without an existing account map, paired A/B
	Tmap *BenchTmap `json:"tmap"`
}

type BenchRound struct {
	Round   int     `json:"round"`
	Order   string  `json:"order"`
	NsA     float64 `json:"nsA"`
	NsB     float64 `json:"nsB"`
	HeightA int64   `json:"heightA"` // height of the state each arm was built on (check view: the node's height at build time)
	HeightB int64   `json:"heightB"`
	// capture mode: every sub-batch mean (NsA/NsB = the minimum) and the address pair
	SubA []float64     `json:"subA,omitempty"`
	SubB []float64     `json:"subB,omitempty"`
	CapA *BenchCapture `json:"capA,omitempty"`
	CapB *BenchCapture `json:"capB,omitempty"`
	// scope stamps (timed mode): P and V intervals of the round's single execution, ns; ScopeOK = every enabled slot stamped exactly once
	ScopeP  float64 `json:"scopeP,omitempty"`
	ScopeV  float64 `json:"scopeV,omitempty"`
	ScopeOK bool    `json:"scopeOk,omitempty"`
	// batchDiag: process-wide deltas around the batch's timed loop
	DiagA *BenchBatchDiag `json:"diagBatchA,omitempty"`
	DiagB *BenchBatchDiag `json:"diagBatchB,omitempty"`
	// bn256 split mode: stage sums of the batch, ns per Run
	Stages *BenchBn256Stages `json:"stages,omitempty"`
}

type BenchRuntime struct {
	GCCycles   uint64  `json:"gcCycles"`
	GCCPUSec   float64 `json:"gcCpuSec"`
	HeapLive   uint64  `json:"heapLive"`
	Goroutines uint64  `json:"goroutines"`
	GOGC       uint64  `json:"gogc"`
	MemLimit   uint64  `json:"memLimit"`
	TotalAlloc uint64  `json:"totalAlloc"`
	NumCPU     int     `json:"numCpu"`
	GOMAXPROCS int     `json:"gomaxprocs"`
	// GC CPU classes (runtime/metrics /cpu/classes/gc/...), cumulative seconds; GCCPUSec is their total
	GCAssistSec    float64 `json:"gcAssistSec"`
	GCDedicatedSec float64 `json:"gcDedicatedSec"`
	GCIdleSec      float64 `json:"gcIdleSec"`
	GCPauseSec     float64 `json:"gcPauseSec"`
	ScavengeSec    float64 `json:"scavengeSec"`
	UserCPUSec     float64 `json:"userCpuSec"`  // /cpu/classes/user
	IdleCPUSec     float64 `json:"idleCpuSec"`  // /cpu/classes/idle
	TotalCPUSec    float64 `json:"totalCpuSec"` // /cpu/classes/total
	AllocObjects   uint64  `json:"allocObjects"`
	HeapObjects    uint64  `json:"heapObjects"`
	MinFlt         int64   `json:"minFlt"` // process page faults (getrusage)
	MajFlt         int64   `json:"majFlt"`
	UnixNano       int64   `json:"unixNano"`
}

// BenchBatchDiag is the process-wide change of a few counters across one timed batch.
type BenchBatchDiag struct {
	MinFlt     int64  `json:"minFlt"`
	MajFlt     int64  `json:"majFlt"`
	AllocBytes uint64 `json:"allocBytes"`
	GCCycles   uint64 `json:"gcCycles"`
}

type BenchResponse struct {
	Name      string       `json:"name"`
	GateOK    bool         `json:"gateOk"`
	GateNote  string       `json:"gateNote"`
	GasA      uint64       `json:"gasA"`
	GasB      uint64       `json:"gasB"`
	ItersA    int          `json:"itersA"`
	ItersB    int          `json:"itersB"`
	TimedGasA uint64       `json:"timedGasA"` // timed mode: gas1 - gas2 observed at the gate
	TimedGasB uint64       `json:"timedGasB"`
	Rounds    []BenchRound `json:"rounds"`
	Before    BenchRuntime `json:"before"`
	After     BenchRuntime `json:"after"`
	BusyPin   float64      `json:"busyPin"`
	BusySib   float64      `json:"busySib"`
	BusyAll   float64      `json:"busyAll"`
	Height    int64        `json:"height"`
	Pinned    bool         `json:"pinned"`
	PinCPU    int          `json:"pinCpu"`
	Sibling   int          `json:"sibling"`
	WallMs    float64      `json:"wallMs"`
	GoVer     string       `json:"goVersion"`
	Mode      string       `json:"mode"`         // "simulation" (the eth_call variant) | "tx" (deliver-transaction variant, txMode)
	CodeMemo  bool         `json:"codeMemo"`     // the gate build's DBImpl had its deliver-tx code memo enabled (inspected, not inferred)
	BuildVer  string       `json:"buildVersion"` // sei-cosmos/version.Version of the running binary (ldflags)
	BuildRev  string       `json:"buildCommit"`  // sei-cosmos/version.Commit of the running binary (ldflags)
	// state mode
	Store      *BenchStore        `json:"store,omitempty"`
	View       string             `json:"view,omitempty"` // "check" or "snapshot@<version>"
	Pretouched int                `json:"pretouched"`
	Verify     *BenchVerifyResult `json:"verify,omitempty"`
	DiagA      *BenchDiagArm      `json:"diagA,omitempty"`
	DiagB      *BenchDiagArm      `json:"diagB,omitempty"`
	// capture mode
	Capture    bool                `json:"capture"`
	CaptureOp  byte                `json:"captureOp"`
	SubBatches int                 `json:"subBatches"`
	HoldMem    int                 `json:"holdMem"`
	Held       int                 `json:"held"`     // Memory objects held out of the pool after this request
	PageSize   int                 `json:"pageSize"` // os.Getpagesize()
	GoArch     string              `json:"goArch"`
	CPUModel   string              `json:"cpuModel"`
	CPUFlags   string              `json:"cpuFlags"` // copy-relevant flags from /proc/cpuinfo
	Scope      int                 `json:"scope"`
	ExtraEips  []int               `json:"extraEips,omitempty"`
	Bn256      *BenchBn256Counters `json:"bn256,omitempty"`
	Bitmap     *BenchBitmapInfo    `json:"bitmap,omitempty"`
	Journal    *BenchJournalInfo   `json:"journal,omitempty"`
	Memset     *BenchMemsetInfo    `json:"memset,omitempty"`
	Mexp       *BenchMexpInfo      `json:"mexp,omitempty"`
	Tmap       *BenchTmapInfo      `json:"tmap,omitempty"`
}

func benchGCCycles() uint64 {
	s := []rtmetrics.Sample{{Name: "/gc/cycles/total:gc-cycles"}}
	rtmetrics.Read(s)
	if s[0].Value.Kind() == rtmetrics.KindUint64 {
		return s[0].Value.Uint64()
	}
	return 0
}

func benchRuntime() BenchRuntime {
	s := []rtmetrics.Sample{
		{Name: "/gc/cycles/total:gc-cycles"},
		{Name: "/cpu/classes/gc/total:cpu-seconds"},
		{Name: "/gc/heap/live:bytes"},
		{Name: "/sched/goroutines:goroutines"},
		{Name: "/gc/gogc:percent"},
		{Name: "/gc/gomemlimit:bytes"},
		{Name: "/gc/heap/allocs:bytes"},
		{Name: "/cpu/classes/gc/mark/assist:cpu-seconds"},
		{Name: "/cpu/classes/gc/mark/dedicated:cpu-seconds"},
		{Name: "/cpu/classes/gc/mark/idle:cpu-seconds"},
		{Name: "/cpu/classes/gc/pause:cpu-seconds"},
		{Name: "/cpu/classes/scavenge/total:cpu-seconds"},
		{Name: "/cpu/classes/user:cpu-seconds"},
		{Name: "/cpu/classes/idle:cpu-seconds"},
		{Name: "/cpu/classes/total:cpu-seconds"},
		{Name: "/gc/heap/allocs:objects"},
		{Name: "/gc/heap/objects:objects"},
	}
	rtmetrics.Read(s)
	u := func(i int) uint64 {
		if s[i].Value.Kind() == rtmetrics.KindUint64 {
			return s[i].Value.Uint64()
		}
		return 0
	}
	f := func(i int) float64 {
		if s[i].Value.Kind() == rtmetrics.KindFloat64 {
			return s[i].Value.Float64()
		}
		return 0
	}
	mn, mj := benchFaults()
	return BenchRuntime{GCCycles: u(0), GCCPUSec: f(1), HeapLive: u(2), Goroutines: u(3), GOGC: u(4),
		MemLimit: u(5), TotalAlloc: u(6), NumCPU: runtime.NumCPU(), GOMAXPROCS: runtime.GOMAXPROCS(0),
		GCAssistSec: f(7), GCDedicatedSec: f(8), GCIdleSec: f(9), GCPauseSec: f(10), ScavengeSec: f(11),
		UserCPUSec: f(12), IdleCPUSec: f(13), TotalCPUSec: f(14), AllocObjects: u(15), HeapObjects: u(16),
		MinFlt: mn, MajFlt: mj, UnixNano: time.Now().UnixNano()}
}

// BenchRuntime (debug_benchRuntime) returns the process-wide runtime counters
// now. Read-only and cheap; it does not take the bench semaphore, so a client
// can sample window boundaries between its own requests.
func (api *BenchAPI) BenchRuntime(ctx context.Context) (*BenchRuntime, error) {
	if api == nil {
		return nil, errors.New("bench api not enabled")
	}
	r := benchRuntime()
	return &r, nil
}

// newBenchEVM builds an EVM on a cache context of the latest committed state,
// the way the keeper builds a read-only EVM for static calls, and installs
// the arm's contracts on its StateDB (at benchContract).
func (api *BenchAPI) newBenchEVM(arm *BenchArm) (*vm.EVM, int64, error) {
	return api.newBenchEVMOpts(arm, benchExecOpts{contract: benchContract})
}

// newBenchEVMOpts is newBenchEVM with the request's state-mode options
// (txMode, prepare, contract) applied, so the batch-timed (non-timed) path
// can build the deliver-transaction DBImpl variant too.
func (api *BenchAPI) newBenchEVMOpts(arm *BenchArm, o benchExecOpts) (*vm.EVM, int64, error) {
	b, err := api.build(arm, nil, o)
	if err != nil {
		return nil, 0, err
	}
	b.applyPreparation(o)
	return b.evm, b.height, nil
}

// build is the one place an EVM is made. A fresh CacheContext of the check
// state (or the frozen snapshot view), a fresh DBImpl, the node's own block
// context, chain config and custom precompiles (cloned when the timer is
// added), the arm's code installed at opts.contract. In diag mode the
// StateDB handed to the EVM is the counting wrapper.
func (api *BenchAPI) build(arm *BenchArm, tp *benchTimer, o benchExecOpts) (*benchBuild, error) {
	sdkCtx := api.ctxProvider(LatestCtxHeight)
	height := sdkCtx.BlockHeight()
	if o.view != nil {
		sdkCtx = sdkCtx.WithMultiStore(o.view.cms)
		height = o.view.version
	}
	cacheCtx, _ := sdkCtx.CacheContext()
	if o.sealed != nil {
		// evm-store point reads answered from the sealed flatkv block; the rest stays on the check state
		cacheCtx = cacheCtx.WithMultiStore(o.sealed.install(cacheCtx.MultiStore()))
		height = o.sealed.height
	}
	executionCtx := cacheCtx.WithGasMeter(sdk.NewInfiniteGasMeterWithMultiplier(cacheCtx))
	// simulation=true is the eth_call variant (no deliver-tx code memo);
	// txMode builds the deliver-transaction variant (simulation=false, memo
	// on). Neither Finalize nor SetBalance is ever called here, and the cache
	// context is discarded, so the deliver variant commits nothing either.
	stateDB := state.NewDBImpl(executionCtx, api.keeper, !o.txMode)
	blockCtx, err := api.keeper.GetVMBlockContext(executionCtx, api.keeper.GetGasPool())
	if err != nil {
		return nil, err
	}
	sstore := api.keeper.GetSstoreSetGasEIP2200(executionCtx)
	cfg := types.DefaultChainConfig().EthereumConfigWithSstore(api.keeper.ChainID(executionCtx), &sstore)
	custom := api.keeper.CustomPrecompiles()
	if tp != nil {
		custom = maps.Clone(custom)
		if custom == nil {
			custom = map[common.Address]vm.PrecompiledContract{}
		}
		custom[benchTimerAddr] = tp
	}
	b := &benchBuild{db: stateDB, height: height, codeMemo: benchCodeMemoEnabled(stateDB)}
	var db vm.StateDB = stateDB
	if o.diag {
		b.cdb = &benchCountingDB{DBImpl: stateDB}
		db = b.cdb
	}
	b.evm = vm.NewEVM(*blockCtx, db, cfg, vm.Config{ExtraEips: o.extraEips}, custom)
	b.evm.SetTxContext(vm.TxContext{Origin: benchCaller, GasPrice: new(big.Int)}) // GasPrice set: opGasprice dereferences it
	if arm != nil {
		for addr, code := range arm.Extra {
			stateDB.SetCode(addr, code)
		}
		stateDB.SetCode(o.contract, arm.Code)
	}
	return b, nil
}

// benchCodeMemoEnabled reports whether the DBImpl carries its deliver-tx
// code memo (the unexported codeCache map is non-nil). Read through reflect
// so the state package is not modified for a measurement-only endpoint.
func benchCodeMemoEnabled(db *state.DBImpl) bool {
	f := reflect.ValueOf(db).Elem().FieldByName("codeCache")
	return f.IsValid() && f.Kind() == reflect.Map && !f.IsNil()
}

// benchExecResult is one execution of one arm.
type benchExecResult struct {
	ns     float64 // stamped interval (timer installed) or 0
	used   uint64
	g1, g2 uint64
	out    []byte
	height int64
	diag   *BenchDiagArm
	// scope stamps (benchscope)
	scopeP, scopeV float64
	scopeOK        bool
}

// exec builds a fresh EVM for the arm, applies the state-mode preparation,
// runs the call and returns the stamped interval when a timer was installed.
// Nothing but the call itself lies between the stamps.
func (api *BenchAPI) exec(a *BenchArm, o benchExecOpts, timed bool) (benchExecResult, error) {
	var r benchExecResult
	var tp *benchTimer
	if timed {
		tp = &benchTimer{}
	}
	o.prewarm = a.Prewarm
	b, err := api.build(a, tp, o)
	if err != nil {
		return r, err
	}
	r.height = b.height
	b.applyPreparation(o)
	if b.cdb != nil {
		b.cdb.c = benchCounts{} // count the call, not the preparation
	}
	var f0min, f0maj int64
	var alloc0 uint64
	t0 := time.Now()
	if o.diag {
		f0min, f0maj = benchFaults()
		alloc0 = benchAllocBytes()
	}
	var sink *benchscope.Sink
	if o.scope > 0 {
		sink = &benchscope.Sink{Level: o.scope}
		benchscope.Arm(sink)
	}
	out, left, err := b.evm.Call(benchCaller, o.contract, a.Calldata, benchGasLimit, uint256.NewInt(0))
	wall := time.Since(t0)
	if sink != nil {
		benchscope.Disarm()
		r.scopeOK = sink.N[benchscope.PEntry] == 1 && sink.N[benchscope.PExit] == 1
		r.scopeP = float64(sink.T[benchscope.PExit].Sub(sink.T[benchscope.PEntry]).Nanoseconds())
		if o.scope >= 2 {
			r.scopeOK = r.scopeOK && sink.N[benchscope.VEntry] == 1 && sink.N[benchscope.VExit] == 1
			r.scopeV = float64(sink.T[benchscope.VExit].Sub(sink.T[benchscope.VEntry]).Nanoseconds())
		}
	}
	r.out, r.used = out, benchGasLimit-left
	if o.diag {
		f1min, f1maj := benchFaults()
		r.diag = &BenchDiagArm{Counts: b.counts(), MinFlt: f1min - f0min, MajFlt: f1maj - f0maj,
			AllocBytes: benchAllocBytes() - alloc0, Ns: float64(wall.Nanoseconds()), Height: b.height, GasUsed: r.used}
	}
	if err != nil {
		return r, err
	}
	if tp != nil {
		if tp.n != 2 {
			return r, fmt.Errorf("timer stamped %d times, want 2", tp.n)
		}
		r.ns = float64(tp.t[1].Sub(tp.t[0]).Nanoseconds())
		r.g1, r.g2 = tp.g[0], tp.g[1]
		if r.diag != nil {
			r.diag.Ns = r.ns
		}
	}
	return r, nil
}

func benchAllocBytes() uint64 {
	s := []rtmetrics.Sample{{Name: "/gc/heap/allocs:bytes"}}
	rtmetrics.Read(s)
	if s[0].Value.Kind() == rtmetrics.KindUint64 {
		return s[0].Value.Uint64()
	}
	return 0
}

func benchBatch(fn func(), iters int) float64 {
	t0 := time.Now()
	for i := 0; i < iters; i++ {
		fn()
	}
	return float64(time.Since(t0).Nanoseconds()) / float64(iters)
}

func benchPilot(fn func(), batchNs float64) int {
	for i := 0; i < 3; i++ {
		fn()
	}
	clamp := func(k int) int {
		if k < 1 {
			return 1
		}
		if k > benchMaxIters {
			return benchMaxIters
		}
		return k
	}
	one := benchBatch(fn, 1)
	if one <= 0 {
		return 1
	}
	k := clamp(int(batchNs / one))
	two := benchBatch(fn, k)
	if two > 0 {
		k = clamp(int(batchNs / two))
	}
	return k
}

// BenchProgram is the RPC method.
func (api *BenchAPI) BenchProgram(ctx context.Context, req BenchRequest) (*BenchResponse, error) {
	if api == nil {
		return nil, errors.New("bench api not enabled")
	}
	select {
	case api.sem <- struct{}{}:
		defer func() { <-api.sem }()
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	if req.Rounds <= 0 || req.Rounds > benchMaxRounds {
		return nil, fmt.Errorf("rounds must be in 1..%d", benchMaxRounds)
	}
	if req.BatchNs <= 0 || req.BatchNs > benchMaxBatchNs {
		return nil, fmt.Errorf("batchNs must be in (0, %.0f]", benchMaxBatchNs)
	}
	for _, a := range []*BenchArm{req.A, req.B} {
		if a == nil {
			continue
		}
		if len(a.Code) > benchMaxCode || len(a.Calldata) > benchMaxCalldata {
			return nil, fmt.Errorf("code above %d or calldata above %d bytes", benchMaxCode, benchMaxCalldata)
		}
		for _, c := range a.Extra {
			if len(c) > benchMaxCode {
				return nil, fmt.Errorf("extra code above %d bytes", benchMaxCode)
			}
		}
	}
	deadline := time.Now().Add(benchMaxDuration)
	if d, ok := ctx.Deadline(); ok && d.Before(deadline) {
		deadline = d
	}

	resp := &BenchResponse{Name: req.Name, PinCPU: req.PinCPU, Sibling: -1, GoVer: runtime.Version(),
		Mode: "simulation", BuildVer: version.Version, BuildRev: version.Commit,
		Capture: req.Capture, CaptureOp: req.CaptureOp, SubBatches: req.SubBatches, HoldMem: req.HoldMem, Scope: req.Scope, ExtraEips: req.ExtraEips,
		PageSize: os.Getpagesize(), GoArch: runtime.GOARCH, CPUModel: benchCPUModel(), CPUFlags: benchCPUFlags()}
	if req.TxMode {
		resp.Mode = "tx"
	}
	if req.CaptureOp == 0 {
		req.CaptureOp = byte(vm.CODECOPY)
		resp.CaptureOp = req.CaptureOp
	}
	if req.SubBatches < 1 {
		req.SubBatches = 1
	}
	if req.SubBatches > 64 {
		return nil, errors.New("subBatches must be at most 64")
	}
	if req.Capture && (req.Timed || req.Precompile != nil) {
		return nil, errors.New("capture needs the batch path (not timed, no precompile)")
	}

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

	// ---------- gate + runners ----------
	// A runner builds a FRESH EVM (fresh CacheContext + StateDB) and returns
	// the function one timed batch calls. The node's DBImpl accumulates
	// journal/cache/event state across calls, so reusing one StateDB for
	// thousands of calls makes every call slower than the last (measured:
	// 15 µs → 90 µs over 60 rounds). A batch of a few dozen calls on a
	// fresh StateDB is what a transaction sees; the build is not timed.
	// A runner also hands back the batch's EVM and calldata (nil for the
	// precompile and timed paths) so capture mode can instrument the very
	// EVM the batch runs on. bn256 split mode publishes the batch's stage sums
	// through stagesOf (set by the runner, read after the batch).
	var runA, runB func() (func(), *vm.EVM, []byte, error)
	var stagesOf func() *BenchBn256Stages
	// afterBatch, when set, runs right after a batch's timed loop, outside the clock (tmap mode: per-batch GC cycle count).
	var afterBatch func()
	// timed mode: one call = one stamped interval (see the header).
	var timedA, timedB func() (benchExecResult, error)
	// state mode preparation (bench_state.go); the defaults reproduce the
	// pre-state-mode behaviour exactly.
	opts := benchExecOpts{contract: benchContract, prepare: req.Prepare, txMode: req.TxMode, extraEips: req.ExtraEips, scope: req.Scope}
	if req.Scope < 0 || req.Scope > 2 {
		return nil, errors.New("scope must be 0, 1 or 2")
	}
	if req.Scope > 0 && !req.Timed {
		return nil, errors.New("scope stamps need timed mode (one execution per round)")
	}
	if req.Precompile == nil && req.A == nil && req.Bn256 == nil && req.Bitmap == nil && req.Journal == nil && req.Memset == nil && req.Mexp == nil && req.Tmap == nil {
		return nil, errors.New("need an arm, a precompile, a bn256, a bitmap, a journal, a memset, a mexp or a tmap request")
	}
	if req.Tmap != nil && (req.ItersA != 1 || req.ItersB != 1 || req.SubBatches != 1 || req.Timed) {
		return nil, errors.New("tmap mode writes each fixture once: itersA, itersB and subBatches must be 1, timed false")
	}
	if req.Journal != nil && req.SubBatches > 1 {
		return nil, errors.New("journal mode traverses each fixture once: subBatches must be 1")
	}
	if req.Contract != nil {
		opts.contract = *req.Contract
	}
	resp.View = "check"
	switch req.View {
	case "", "check":
	case "snapshot":
		v, err := api.openSnapshotView()
		if err != nil {
			return nil, err
		}
		defer v.close()
		opts.view = v
		resp.View = fmt.Sprintf("snapshot@%d", v.version)
	default:
		return nil, fmt.Errorf("view must be check or snapshot, got %q", req.View)
	}
	if req.Contract != nil || req.Prepare || req.Pretouch != nil || req.Verify != nil || req.Diag || req.View != "" {
		st := api.storeInfo()
		resp.Store = &st
	}
	if len(req.Pretouch) > 0 {
		n, err := api.pretouch(req.Pretouch, opts)
		if err != nil {
			return nil, err
		}
		resp.Pretouched = n
	}
	verify := func() {
		if req.Verify == nil {
			return
		}
		r, err := api.exec(req.Verify, opts, false)
		vr := &BenchVerifyResult{Height: r.height, GasUsed: r.used, OutLen: len(r.out), FirstMismatch: -1}
		resp.Verify = vr
		if err != nil {
			vr.Note = "FAIL verify execution: " + err.Error()
			return
		}
		want := []byte(req.Verify.WantOut)
		if len(r.out) != len(want) {
			vr.Note = fmt.Sprintf("FAIL verify: return data %d bytes, want %d", len(r.out), len(want))
		}
		for i := 0; i < len(want) && i < len(r.out); i++ {
			if r.out[i] != want[i] {
				w := i / 32
				vr.FirstMismatch = w
				lo, hi := w*32, (w+1)*32
				if hi > len(r.out) {
					hi = len(r.out)
				}
				vr.NodeValue = hexutil.Encode(r.out[lo:hi])
				if hi2 := (w + 1) * 32; hi2 <= len(want) {
					vr.WantValue = hexutil.Encode(want[lo:hi2])
				}
				if vr.Note == "" {
					vr.Note = fmt.Sprintf("FAIL verify: word %d differs", w)
				}
				return
			}
		}
		vr.OK = vr.Note == ""
	}
	if !req.VerifyAfter {
		verify()
		if resp.Verify != nil && !resp.Verify.OK {
			resp.GateNote = resp.Verify.Note
			return resp, nil
		}
	}
	if req.Timed {
		if req.Precompile != nil || req.A == nil || req.B == nil {
			return nil, errors.New("timed mode needs arms a and b and no precompile")
		}
		check := func(label string, a *BenchArm) (used, timed uint64, note string, ok bool) {
			r, err := api.exec(a, opts, true)
			if err != nil {
				return r.used, 0, fmt.Sprintf("FAIL arm %s: %v", label, err), false
			}
			if string(r.out) != string(a.WantOut) {
				return r.used, r.g1 - r.g2, fmt.Sprintf("FAIL arm %s: return data differs from the client's expectation", label), false
			}
			switch r.g1 - r.g2 {
			case a.WantTimedGas:
			case a.WantTimedGas - 2500:
				note = "timer address warm in the node (timed-section gas 2500 below the cold expectation)"
			default:
				return r.used, r.g1 - r.g2, fmt.Sprintf("FAIL arm %s: timed-section gas %d != analytic %d", label, r.g1-r.g2, a.WantTimedGas), false
			}
			return r.used, r.g1 - r.g2, note, true
		}
		b0, err := api.build(nil, nil, opts)
		if err != nil {
			return nil, err
		}
		resp.Height = b0.height
		resp.CodeMemo = b0.codeMemo
		var ok bool
		var noteA, noteB string
		resp.GasA, resp.TimedGasA, noteA, ok = check("A", req.A)
		if !ok {
			resp.GateNote = noteA
			return resp, nil
		}
		resp.GasB, resp.TimedGasB, noteB, ok = check("B", req.B)
		if !ok {
			resp.GateNote = noteB
			return resp, nil
		}
		switch req.Gate {
		case "equal":
			if resp.GasA != resp.GasB {
				resp.GateNote = fmt.Sprintf("FAIL gas differs by %d (must be equal)", int64(resp.GasA)-int64(resp.GasB))
				return resp, nil
			}
		case "diff":
			// the arms must differ by exactly n x opGas, in total and inside the stamps
			want := uint64(req.N) * req.OpGas
			if resp.GasA < resp.GasB || resp.GasA-resp.GasB != want {
				resp.GateNote = fmt.Sprintf("FAIL gas differential %d != %d x %d", int64(resp.GasA)-int64(resp.GasB), req.N, req.OpGas)
				return resp, nil
			}
			if resp.TimedGasA < resp.TimedGasB || resp.TimedGasA-resp.TimedGasB != want {
				resp.GateNote = fmt.Sprintf("FAIL timed-section gas differential %d != %d x %d", int64(resp.TimedGasA)-int64(resp.TimedGasB), req.N, req.OpGas)
				return resp, nil
			}
		}
		if noteA != "" {
			resp.GateNote = noteA
		}
		if req.Diag {
			dopts := opts
			dopts.diag = true
			if r, err := api.exec(req.A, dopts, true); err == nil {
				resp.DiagA = r.diag
			} else {
				resp.GateNote = "diag A: " + err.Error()
			}
			if r, err := api.exec(req.B, dopts, true); err == nil {
				resp.DiagB = r.diag
			} else {
				resp.GateNote = "diag B: " + err.Error()
			}
		}
		armA, armB := req.A, req.B
		timedA = func() (benchExecResult, error) { return api.exec(armA, opts, true) }
		timedB = func() (benchExecResult, error) { return api.exec(armB, opts, true) }
		runA = func() (func(), *vm.EVM, []byte, error) { return func() {}, nil, nil, nil }
		runB = runA
	} else if req.Journal != nil {
		info, mk, err := benchJournalPrepare(api, req.Journal, opts)
		if err != nil {
			resp.GateNote = "FAIL journal: " + err.Error()
			return resp, nil
		}
		resp.Journal = &info
		if info.CheckPost != "" || info.CheckBack != "" || info.CheckFull != "" {
			resp.GateNote = "FAIL journal validation: post=" + info.CheckPost + " back=" + info.CheckBack + " full=" + info.CheckFull
			return resp, nil
		}
		runA = mk
	} else if req.Mexp != nil {
		req.Mexp.Rounds, req.Mexp.Iters, req.Mexp.SubBatches = req.Rounds, req.ItersA, req.SubBatches
		if req.Mexp.SubBatches < 1 {
			req.Mexp.SubBatches = 1
		}
		info, mkA, mkB, release, err := benchMexpPrepare(req.Mexp)
		defer release() // frames of the last batch per arm, also on errors
		resp.Mexp = info
		if err != nil {
			resp.GateNote = "FAIL mexp: " + err.Error()
			return resp, nil
		}
		if info.Verify != "" {
			resp.GateNote = "FAIL mexp verification: " + info.Verify
			return resp, nil
		}
		runA, runB = mkA, mkB
	} else if req.Tmap != nil {
		info, mkA, mkB, after, release, err := benchTmapPrepare(api, req.Tmap, opts)
		defer release() // settles the last batch of each arm, also on errors
		resp.Tmap = info
		if err != nil {
			resp.GateNote = "FAIL tmap: " + err.Error()
			return resp, nil
		}
		if info.Rollback != "" {
			resp.GateNote = "FAIL tmap rollback check: " + info.Rollback
			return resp, nil
		}
		resp.Height, resp.CodeMemo = info.Height, info.CodeMemo
		runA, runB, afterBatch = mkA, mkB, after
	} else if req.Memset != nil {
		info, mkA, mkB, err := benchMemsetPrepare(req.Memset)
		if err != nil {
			resp.GateNote = "FAIL memset: " + err.Error()
			return resp, nil
		}
		resp.Memset = &info
		if info.Verify != "" {
			resp.GateNote = "FAIL memset verification: " + info.Verify
			return resp, nil
		}
		runA, runB = mkA, mkB
	} else if req.Bitmap != nil {
		info, mk, err := benchBitmapPrepare(req.Bitmap, req.Diag)
		if err != nil {
			resp.GateNote = "FAIL bitmap: " + err.Error()
			return resp, nil
		}
		resp.Bitmap = &info
		runA = mk
	} else if req.Bn256 != nil {
		counters, mk, err := benchBn256Prepare(req.Bn256)
		if err != nil {
			resp.GateNote = "FAIL bn256: " + err.Error()
			return resp, nil
		}
		resp.Bn256 = &counters
		var cur *BenchBn256Stages
		runA = func() (func(), *vm.EVM, []byte, error) {
			fn, st := mk()
			cur = st
			return fn, nil, nil, nil
		}
		stagesOf = func() *BenchBn256Stages { return cur }
	} else if req.Precompile != nil {
		evm, h, err := api.newBenchEVM(nil)
		if err != nil {
			return nil, err
		}
		resp.Height = h
		rules := evm.ChainConfig().Rules(evm.Context.BlockNumber, evm.Context.Random != nil, evm.Context.Time)
		pc, ok := vm.ActivePrecompiledContracts(rules, api.keeper.CustomPrecompiles())[req.Precompile.Addr]
		if !ok {
			resp.GateNote = fmt.Sprintf("FAIL precompile %s not active", req.Precompile.Addr.Hex())
			return resp, nil
		}
		gas := pc.RequiredGas(req.Precompile.Input)
		resp.GasA = gas
		if gas != req.Precompile.WantGas {
			resp.GateNote = fmt.Sprintf("FAIL RequiredGas %d != %d", gas, req.Precompile.WantGas)
			return resp, nil
		}
		out, err := pc.Run(evm, benchCaller, req.Precompile.Addr, req.Precompile.Input, new(big.Int), false, false, nil)
		if err != nil {
			resp.GateNote = "FAIL Run: " + err.Error()
			return resp, nil
		}
		if string(out) != string(req.Precompile.WantOut) {
			resp.GateNote = "FAIL output differs from the client's independent computation"
			return resp, nil
		}
		in, addr := req.Precompile.Input, req.Precompile.Addr
		runA = func() (func(), *vm.EVM, []byte, error) {
			evm, _, err := api.newBenchEVM(nil)
			if err != nil {
				return nil, nil, nil, err
			}
			return func() { pc.Run(evm, benchCaller, addr, in, new(big.Int), false, false, nil) }, nil, nil, nil
		}
		if req.PrecompileB != nil {
			pcB, ok := vm.ActivePrecompiledContracts(rules, api.keeper.CustomPrecompiles())[req.PrecompileB.Addr]
			if !ok {
				resp.GateNote = fmt.Sprintf("FAIL precompile B %s not active", req.PrecompileB.Addr.Hex())
				return resp, nil
			}
			gasB := pcB.RequiredGas(req.PrecompileB.Input)
			resp.GasB = gasB
			if gasB != req.PrecompileB.WantGas {
				resp.GateNote = fmt.Sprintf("FAIL B RequiredGas %d != %d", gasB, req.PrecompileB.WantGas)
				return resp, nil
			}
			outB, err := pcB.Run(evm, benchCaller, req.PrecompileB.Addr, req.PrecompileB.Input, new(big.Int), false, false, nil)
			if err != nil {
				resp.GateNote = "FAIL B Run: " + err.Error()
				return resp, nil
			}
			if string(outB) != string(req.PrecompileB.WantOut) {
				resp.GateNote = "FAIL B output differs from the client's independent computation"
				return resp, nil
			}
			inB, addrB := req.PrecompileB.Input, req.PrecompileB.Addr
			runB = func() (func(), *vm.EVM, []byte, error) {
				evm, _, err := api.newBenchEVM(nil)
				if err != nil {
					return nil, nil, nil, err
				}
				return func() { pcB.Run(evm, benchCaller, addrB, inB, new(big.Int), false, false, nil) }, nil, nil, nil
			}
		}
	} else {
		evmA, h, err := api.newBenchEVMOpts(req.A, opts)
		if err != nil {
			return nil, err
		}
		resp.Height = h
		if req.TxMode { // report the memo state of a build made the way the batches are
			if bb, err := api.build(req.A, nil, opts); err == nil {
				resp.CodeMemo = bb.codeMemo
			}
		}
		once := func(evm *vm.EVM, a *BenchArm) (uint64, error) {
			_, left, err := evm.Call(benchCaller, benchContract, a.Calldata, benchGasLimit, uint256.NewInt(0))
			return benchGasLimit - left, err
		}
		gA, errA := once(evmA, req.A)
		if errA != nil {
			resp.GateNote = "FAIL arm A errored: " + errA.Error()
			return resp, nil
		}
		resp.GasA = gA
		if req.A.Gas != 0 && gA != req.A.Gas {
			resp.GateNote = fmt.Sprintf("FAIL arm A gas %d != analytic %d", gA, req.A.Gas)
			return resp, nil
		}
		armA := req.A
		runA = func() (func(), *vm.EVM, []byte, error) {
			evm, _, err := api.newBenchEVMOpts(armA, opts)
			if err != nil {
				return nil, nil, nil, err
			}
			cd := armA.Calldata
			return func() { evm.Call(benchCaller, benchContract, cd, benchGasLimit, uint256.NewInt(0)) }, evm, cd, nil
		}
		if req.B != nil {
			evmB, _, err := api.newBenchEVMOpts(req.B, opts)
			if err != nil {
				return nil, err
			}
			gB, errB := once(evmB, req.B)
			if errB != nil {
				resp.GateNote = "FAIL arm B errored: " + errB.Error()
				return resp, nil
			}
			resp.GasB = gB
			if req.B.Gas != 0 && gB != req.B.Gas {
				resp.GateNote = fmt.Sprintf("FAIL arm B gas %d != analytic %d", gB, req.B.Gas)
				return resp, nil
			}
			switch req.Gate {
			case "diff":
				if want := uint64(req.N) * req.OpGas; gA < gB || gA-gB != want {
					resp.GateNote = fmt.Sprintf("FAIL gas differential %d != %d x %d", int64(gA)-int64(gB), req.N, req.OpGas)
					return resp, nil
				}
			case "equal":
				if gA != gB {
					resp.GateNote = fmt.Sprintf("FAIL gas differs by %d (must be equal)", int64(gA)-int64(gB))
					return resp, nil
				}
			}
			armB := req.B
			runB = func() (func(), *vm.EVM, []byte, error) {
				evm, _, err := api.newBenchEVMOpts(armB, opts)
				if err != nil {
					return nil, nil, nil, err
				}
				cd := armB.Calldata
				return func() { evm.Call(benchCaller, benchContract, cd, benchGasLimit, uint256.NewInt(0)) }, evm, cd, nil
			}
		}
	}
	resp.GateOK = true

	// ---------- sizing ----------
	resp.ItersA = req.ItersA
	if req.Timed {
		resp.ItersA, resp.ItersB = 1, 1
		for i := 0; i < 3; i++ { // warm calls, as the out-of-process harness does
			if _, err := timedA(); err != nil {
				return nil, err
			}
			if _, err := timedB(); err != nil {
				return nil, err
			}
		}
	} else if resp.ItersA <= 0 {
		fn, _, _, err := runA()
		if err != nil {
			return nil, err
		}
		resp.ItersA = benchPilot(fn, req.BatchNs)
	}
	if runB != nil && !req.Timed {
		resp.ItersB = req.ItersB
		if resp.ItersB <= 0 {
			fn, _, _, err := runB()
			if err != nil {
				return nil, err
			}
			resp.ItersB = benchPilot(fn, req.BatchNs)
		}
	}
	// one build per batch (= one allocation generation), outside the clock;
	// subBatches timed batches on it (the reported ns is their minimum); in
	// capture mode an instrumented execution before and after the timed
	// batches records the backing slices (bench_capture.go).
	type batchOut struct {
		ns      float64
		h       int64
		subs    []float64
		cp      *BenchCapture
		scopeP  float64
		scopeV  float64
		scopeOK bool
		stages  *BenchBn256Stages
		diag    *BenchBatchDiag
	}
	batch := func(mk func() (func(), *vm.EVM, []byte, error), iters int) (batchOut, error) {
		fn, evm, cd, err := mk()
		if err != nil {
			return batchOut{}, err
		}
		var cp *BenchCapture
		if req.Capture && evm != nil {
			cp = &BenchCapture{}
			cp.Before = benchCaptureExec(evm, benchContract, cd, req.CaptureOp, req.CaptureOps)
		}
		subs := make([]float64, req.SubBatches)
		var bd *BenchBatchDiag
		var f0min, f0maj int64
		var a0, g0 uint64
		if req.BatchDiag {
			f0min, f0maj = benchFaults()
			a0, g0 = benchAllocBytes(), benchGCCycles()
		}
		for i := range subs {
			subs[i] = benchBatch(fn, iters)
		}
		if req.BatchDiag {
			f1min, f1maj := benchFaults()
			bd = &BenchBatchDiag{MinFlt: f1min - f0min, MajFlt: f1maj - f0maj, AllocBytes: benchAllocBytes() - a0, GCCycles: benchGCCycles() - g0}
		}
		if afterBatch != nil {
			afterBatch()
		}
		best := subs[0]
		for _, s := range subs[1:] {
			if s < best {
				best = s
			}
		}
		if cp != nil {
			cp.After = benchCaptureExec(evm, benchContract, cd, req.CaptureOp, req.CaptureOps)
			cp.compare()
			if req.HoldMem > 0 {
				cp.HeldBase, cp.HeldCap = api.holdMemory()
			}
		}
		if req.SubBatches == 1 {
			subs = nil
		}
		var st *BenchBn256Stages
		if stagesOf != nil && evm == nil && cd == nil {
			if cur := stagesOf(); cur != nil {
				n := float64(iters * req.SubBatches)
				st = &BenchBn256Stages{Parse: cur.Parse / n, Decomp: cur.Decomp / n, Precomp: cur.Precomp / n, Loop: cur.Loop / n, Output: cur.Output / n}
			}
		}
		return batchOut{ns: best, h: resp.Height, subs: subs, cp: cp, stages: st, diag: bd}, nil
	}
	batchA := func(iters int) (batchOut, error) { return batch(runA, iters) }
	batchB := func(iters int) (batchOut, error) { return batch(runB, iters) }
	if req.Timed {
		batchA = func(int) (batchOut, error) {
			r, err := timedA()
			return batchOut{ns: r.ns, h: r.height, scopeP: r.scopeP, scopeV: r.scopeV, scopeOK: r.scopeOK}, err
		}
		batchB = func(int) (batchOut, error) {
			r, err := timedB()
			return batchOut{ns: r.ns, h: r.height, scopeP: r.scopeP, scopeV: r.scopeV, scopeOK: r.scopeOK}, err
		}
	}

	// ---------- rounds ----------
	cpu0 := benchCPUTimes()
	resp.Before = benchRuntime()
	t0 := time.Now()
	for i := 0; i < req.Rounds; i++ {
		if time.Now().After(deadline) {
			resp.GateNote = fmt.Sprintf("stopped at round %d: duration bound", i)
			break
		}
		if err := ctx.Err(); err != nil {
			resp.GateNote = fmt.Sprintf("stopped at round %d: %v", i, err)
			break
		}
		var a, b batchOut
		var errA, errB error
		order := "AB"
		if i%2 == 0 {
			a, errA = batchA(resp.ItersA)
			if runB != nil {
				b, errB = batchB(resp.ItersB)
			}
		} else {
			order = "BA"
			if runB != nil {
				b, errB = batchB(resp.ItersB)
			}
			a, errA = batchA(resp.ItersA)
		}
		if errA != nil || errB != nil {
			resp.GateNote = fmt.Sprintf("stopped at round %d: %v %v", i, errA, errB)
			break
		}
		resp.Rounds = append(resp.Rounds, BenchRound{Round: i, Order: order, NsA: a.ns, NsB: b.ns, HeightA: a.h, HeightB: b.h,
			SubA: a.subs, SubB: b.subs, CapA: a.cp, CapB: b.cp, ScopeP: a.scopeP, ScopeV: a.scopeV, ScopeOK: a.scopeOK, Stages: a.stages,
			DiagA: a.diag, DiagB: b.diag})
		if req.RoundGapNs > 0 && i+1 < req.Rounds {
			time.Sleep(time.Duration(req.RoundGapNs))
		}
	}
	resp.WallMs = float64(time.Since(t0).Microseconds()) / 1e3
	resp.After = benchRuntime()
	resp.Held = api.heldCount()
	if req.VerifyAfter {
		verify()
		if resp.Verify != nil && !resp.Verify.OK && resp.GateNote == "" {
			resp.GateNote = resp.Verify.Note
		}
	}
	cpu1 := benchCPUTimes()
	// -1 = unknown (no /proc, or not pinned). JSON cannot carry NaN.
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
