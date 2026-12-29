package evmrpc

// bench_capture.go — backing-buffer address capture for the CODECOPY
// address-layout study (gas-repricing, cross-cutting/supplementary
// experiments/codecopy-address-layout). Batch path only; measurement-only.
//
// With capture: true the endpoint runs, for every batch (one fresh build =
// one allocation generation), one instrumented execution BEFORE and one
// AFTER the timed loop. The instrumented execution installs an OnOpcode hook
// on the batch's own EVM (evm.Config.Tracer), runs the arm once and removes
// the hook again; the interpreter evaluates its `debug` flag once per Run,
// so the timed executions in between take the release fast path with no
// tracer. The hook records, at every instance of captureOp in the frame,
// the two backing slices the opcode copies between — scope.ContractCode() is
// contract.Code (in txMode the DBImpl code memo's own copy of the installed
// code, made at build time) and scope.MemoryData() is the EVM memory store
// at that moment (the hook fires before this op's memory growth, so the
// fixtures must pre-expand memory) — plus the three stack operands
// (destination offset on top, then source offset, then length). The
// before/after pair shows whether the batch's code and memory backing
// storage stayed the same while the timed loop used them: vm.Memory is a
// sync.Pool object whose Free() keeps stores up to 16 KiB, and the code
// slice is the build's memo entry.
//
// holdMem: after a batch, take the Memory the frame just returned to the
// pool out again (vm.NewMemory) and keep it referenced, so the next build's
// executions get a freshly allocated backing array. At most benchHoldMax
// objects are held; the oldest is dropped for the garbage collector. A
// layout-diversity diagnostic, not the production allocation pattern.
//
// Raw addresses go back to the measurement client as integers for that
// study's local records; they are never gas variables.

import (
	"os"
	"reflect"
	"strings"
	"unsafe"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/tracing"
	"github.com/ethereum/go-ethereum/core/vm"
	"github.com/holiman/uint256"
)

const benchHoldMax = 32

// BenchAddrs is what one instrumented execution saw at captureOp.
type BenchAddrs struct {
	Ops      int    `json:"ops"`     // instances of captureOp seen
	Uniform  bool   `json:"uniform"` // every instance saw the same bases, lengths and operands
	Depth    int    `json:"depth"`   // call depth at the first instance
	CodeBase uint64 `json:"codeBase"`
	CodeLen  int    `json:"codeLen"`
	CodeCap  int    `json:"codeCap"`
	MemBase  uint64 `json:"memBase"`
	MemLen   int    `json:"memLen"`
	MemCap   int    `json:"memCap"` // the Memory object's store capacity (read through reflect)
	Dst      uint64 `json:"dst"`
	Src      uint64 `json:"src"`
	N        uint64 `json:"n"`
	GCCycles uint64 `json:"gcCycles"` // runtime GC cycles right after the execution
	OutLen   int    `json:"outLen"`
	GasUsed  uint64 `json:"gasUsed"`
	Err      string `json:"err,omitempty"`
	// captureOps: one record per instance of a listed opcode, in execution order (at most benchCapLogMax)
	Log       []BenchCapRec `json:"log,omitempty"`
	LogCapped bool          `json:"logCapped,omitempty"`
}

const benchCapLogMax = 1024

// BenchCapRec is what the hook saw at one instance of a listed opcode. The
// hook fires before the opcode runs, so memory is as the previous instruction
// left it: at a frame's first instruction that is the buffer the frame got
// from the pool, at its STOP the buffer it is about to release.
type BenchCapRec struct {
	Op      byte   `json:"op"`
	Depth   int    `json:"depth"`
	PC      uint64 `json:"pc"`
	MemLen  int    `json:"memLen"`
	MemCap  int    `json:"memCap"`
	MemBase uint64 `json:"memBase"` // address of the backing array (0 = none)
	MemObj  uint64 `json:"memObj"`  // address of the vm.Memory object (the pooled wrapper)
}

// BenchCapture is the before/after pair of one batch.
type BenchCapture struct {
	Before   BenchAddrs `json:"before"`
	After    BenchAddrs `json:"after"`
	SameCode bool       `json:"sameCode"`
	SameMem  bool       `json:"sameMem"`
	HeldBase uint64     `json:"heldBase,omitempty"` // holdMem: store base of the Memory taken out of the pool after the batch
	HeldCap  int        `json:"heldCap,omitempty"`
}

type benchCapturer struct {
	op     byte
	rec    *BenchAddrs
	logOps [256]bool
	logOn  bool
}

func (c *benchCapturer) onOpcode(pc uint64, op byte, gas, cost uint64, scope tracing.OpContext, rData []byte, depth int, err error) {
	if c.logOn && c.logOps[op] {
		if len(c.rec.Log) >= benchCapLogMax {
			c.rec.LogCapped = true
		} else {
			mem := scope.MemoryData()
			r := BenchCapRec{Op: op, Depth: depth, PC: pc, MemLen: len(mem), MemCap: len(mem), MemBase: uint64(uintptr(unsafe.Pointer(unsafe.SliceData(mem))))}
			if sc, ok := scope.(*vm.ScopeContext); ok && sc.Memory != nil {
				st := reflect.ValueOf(sc.Memory).Elem().FieldByName("store")
				r.MemCap, r.MemObj = st.Cap(), uint64(reflect.ValueOf(sc.Memory).Pointer())
				if st.Cap() > 0 {
					r.MemBase = uint64(st.Pointer())
				}
			}
			c.rec.Log = append(c.rec.Log, r)
		}
	}
	if op != c.op {
		return
	}
	r := c.rec
	code := scope.ContractCode()
	mem := scope.MemoryData()
	st := scope.StackData()
	var dst, src, n uint64
	if len(st) >= 3 {
		dst, src, n = st[len(st)-1].Uint64(), st[len(st)-2].Uint64(), st[len(st)-3].Uint64()
	}
	cb := uint64(uintptr(unsafe.Pointer(unsafe.SliceData(code))))
	mb := uint64(uintptr(unsafe.Pointer(unsafe.SliceData(mem))))
	memCap := len(mem)
	if sc, ok := scope.(*vm.ScopeContext); ok && sc.Memory != nil {
		memCap = reflect.ValueOf(sc.Memory).Elem().FieldByName("store").Cap()
	}
	if r.Ops == 0 {
		r.Depth = depth
		r.CodeBase, r.CodeLen, r.CodeCap = cb, len(code), cap(code)
		r.MemBase, r.MemLen, r.MemCap = mb, len(mem), memCap
		r.Dst, r.Src, r.N = dst, src, n
		r.Uniform = true
	} else if cb != r.CodeBase || len(code) != r.CodeLen || mb != r.MemBase || len(mem) != r.MemLen || dst != r.Dst || src != r.Src || n != r.N {
		r.Uniform = false
	}
	r.Ops++
}

// benchCaptureExec runs the arm once on the batch's EVM with the capture
// hook installed, then removes it. Outside the clock.
func benchCaptureExec(evm *vm.EVM, contract common.Address, calldata []byte, op byte, logOps []byte) BenchAddrs {
	rec := BenchAddrs{}
	c := &benchCapturer{op: op, rec: &rec, logOn: len(logOps) > 0}
	for _, o := range logOps {
		c.logOps[o] = true
	}
	evm.Config.Tracer = &tracing.Hooks{OnOpcode: c.onOpcode}
	out, left, err := evm.Call(benchCaller, contract, calldata, benchGasLimit, uint256.NewInt(0))
	evm.Config.Tracer = nil
	rec.OutLen, rec.GasUsed = len(out), benchGasLimit-left
	if err != nil {
		rec.Err = err.Error()
	}
	rec.GCCycles = benchGCCycles()
	return rec
}

func (c *BenchCapture) compare() {
	c.SameCode = c.Before.CodeBase == c.After.CodeBase && c.Before.CodeLen == c.After.CodeLen && c.Before.Ops > 0 && c.After.Ops > 0
	c.SameMem = c.Before.MemBase == c.After.MemBase && c.Before.MemLen == c.After.MemLen && c.Before.Ops > 0 && c.After.Ops > 0
}

// holdMemory takes the Memory the last frame returned to the pool and keeps
// it referenced (bounded), so the next frame allocates a fresh store.
func (api *BenchAPI) holdMemory() (base uint64, capn int) {
	m := vm.NewMemory()
	st := reflect.ValueOf(m).Elem().FieldByName("store")
	base, capn = uint64(st.Pointer()), st.Cap()
	api.heldMu.Lock()
	api.held = append(api.held, m)
	if len(api.held) > benchHoldMax {
		copy(api.held, api.held[1:])
		api.held[len(api.held)-1] = nil
		api.held = api.held[:len(api.held)-1]
	}
	api.heldMu.Unlock()
	return
}

func (api *BenchAPI) heldCount() int {
	api.heldMu.Lock()
	defer api.heldMu.Unlock()
	return len(api.held)
}

// benchCPUFlags returns the copy-relevant CPU feature flags of the host
// (from /proc/cpuinfo where it exists; "" otherwise).
func benchCPUFlags() string {
	b, err := os.ReadFile("/proc/cpuinfo")
	if err != nil {
		return ""
	}
	want := map[string]bool{"sse2": true, "ssse3": true, "avx": true, "avx2": true, "avx512f": true, "avx512bw": true, "erms": true, "fsrm": true, "clflush": true, "clwb": true}
	for _, line := range strings.Split(string(b), "\n") {
		if !strings.HasPrefix(line, "flags") {
			continue
		}
		var out []string
		for _, f := range strings.Fields(line) {
			if want[f] {
				out = append(out, f)
			}
		}
		return strings.Join(out, " ")
	}
	return ""
}

func benchCPUModel() string {
	b, err := os.ReadFile("/proc/cpuinfo")
	if err != nil {
		return ""
	}
	for _, line := range strings.Split(string(b), "\n") {
		if strings.HasPrefix(line, "model name") {
			if i := strings.Index(line, ":"); i >= 0 {
				return strings.TrimSpace(line[i+1:])
			}
		}
	}
	return ""
}
