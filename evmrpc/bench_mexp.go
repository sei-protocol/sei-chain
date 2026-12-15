package evmrpc

// bench_mexp.go — direct memory-expansion mode of debug_benchProgram
// (gas-repricing, cross-cutting/supplementary experiments/memory-expansion,
// PLAN "Group D follow-up: deploy and measure the direct expansion path"):
// times the production expansion path — the fork's exported vm.MemoryGasCost
// (gas_table.go) followed by Memory.Resize, in the interpreter's order (size
// check, gas calculation, resize; checks that do not expand are kept) — for a
// list of requested end sizes applied to fresh, zero-length Memory objects
// prepared OUTSIDE the timer, without PUSH, interpreter dispatch or the MSTORE
// write. Production gas and memory code is untouched.
//
//	A: for each of count fresh frames { for every size in sizesA: fee += MemoryGasCost; Resize }
//	B: the same with sizesB
//
// Lifecycle. The endpoint calls the arm builder once per batch (one build per
// round, outside the clock) and runs the returned body ItersA × SubBatches
// times. The builder takes exactly count × iters × subBatches fresh frames
// from vm.NewMemory() (the production pool) for that batch, records their
// starting capacities, and the body consumes them in order — one frame per
// body call × count — so no timed ring is ever wrapped (a wrap would be a
// non-fresh frame; it is counted in Exhausted and never expected). The
// previous batch's frames are capacity-checked (Realloc) and freed in the
// next build; the last batch's in the request's deferred release, which also
// runs on errors. Verification (fee total, final length, expanding checks
// against the production formula) and the pool warm-up (frames resized to
// Capacity and freed, so the pool hands back warmed buffers) use their own
// frames. The allocation budget — both arms, all batches, Capacity bytes per
// frame — is checked before anything is allocated. Timed bookkeeping that
// remains inside the body: the fee/length sum consumed into a sink and the
// ring cursor.
//
// STATUS: written 2026-12-15 for the four-way pilot (draft, scope4 build
// 898719c) and reworked per the group-D follow-up plan.

import (
	"errors"
	"fmt"
	"reflect"

	"github.com/ethereum/go-ethereum/core/vm"
)

// memCap reads the real capacity of a Memory's backing array. Memory.Store()
// clamps its capacity to the length (so callers cannot append into the tail),
// which hides whether a fresh pooled frame already holds a warm buffer; the
// unexported field is read through reflect, outside timing only.
func memCap(m *vm.Memory) int {
	return reflect.ValueOf(m).Elem().FieldByName("store").Cap()
}

type BenchMexp struct {
	SizesA   []uint64 `json:"sizesA"`   // requested end sizes (offset + 32) in program order, arm A
	SizesB   []uint64 `json:"sizesB"`   // arm B
	Count    int      `json:"count"`    // fresh frames per body call (k); 0 = empty loop
	Capacity uint64   `json:"capacity"` // warm buffer capacity to prepare before timing (e.g. 16384)
	// filled by the endpoint from the request (frames per batch = count × iters × subBatches; batches = rounds per arm)
	Rounds     int `json:"-"`
	Iters      int `json:"-"`
	SubBatches int `json:"-"`
}

type BenchMexpInfo struct {
	Count        int    `json:"count"`
	Capacity     uint64 `json:"capacity"`
	FramesPerArm int    `json:"framesPerArm"` // budget: count × iters × subBatches × rounds (fresh frames taken per arm over the request)
	BudgetBytes  uint64 `json:"budgetBytes"`  // framesPerArm × 2 × capacity
	FramesA      int    `json:"framesA"`      // fresh frames actually prepared for the timed batches, arm A
	FramesB      int    `json:"framesB"`
	Cap0Min      int    `json:"cap0Min"` // starting capacities of the prepared timed frames (min / max over both arms)
	Cap0Max      int    `json:"cap0Max"`
	PooledWarm   int    `json:"pooledWarm"` // prepared timed frames whose starting capacity ≥ capacity
	FeeA         uint64 `json:"feeA"`       // expansion fee of one frame per arm (verification frame, outside timing)
	FeeB         uint64 `json:"feeB"`
	FinalA       uint64 `json:"finalA"` // final memory length of the verification frame per arm
	FinalB       uint64 `json:"finalB"`
	ExpandA      int    `json:"expandA"` // size checks that expand (fee > 0) per frame, in the requested order
	ExpandB      int    `json:"expandB"`
	ExhaustedA   int    `json:"exhaustedA"` // body calls that found no fresh frame (never expected)
	ExhaustedB   int    `json:"exhaustedB"`
	ReallocA     int    `json:"reallocA"` // timed frames whose backing capacity changed during their batch (checked outside timing)
	ReallocB     int    `json:"reallocB"`
	Released     int    `json:"released"` // frames returned to the pool by the request (timed + verification + warm-up)
	Verify       string `json:"verify"`   // "" = fee totals, final lengths and expanding checks match the production formula
}

type mexpBatch struct {
	frames []*vm.Memory
	cap0   []int
	cur    int
}

type mexpArm struct {
	sizes   []uint64
	n       int // frames per batch
	cur     *mexpBatch
	prepped *int
	exh     *int
	re      *int
	info    *BenchMexpInfo
	rel     *int
}

var benchMexpSink uint64

const benchMexpBudget = 256 << 20 // bytes of warm frame capacity a request may hold at once (both arms, all batches)

func mexpWords(sz uint64) uint64 { return vm.ToWordSize(sz) * 32 }

// mexpRun replays the interpreter's expansion path for one frame: for every
// size check, memorySize = ToWordSize(size)·32, the dynamic-gas memory term
// (vm.MemoryGasCost: zero exit when nothing expands, otherwise the fee delta
// and the lastGasCost write), then Resize when memorySize > 0 (a no-op below
// the current length, as in production). Returns the fee sum.
func mexpRun(mem *vm.Memory, sizes []uint64) uint64 {
	var fee uint64
	for _, sz := range sizes {
		ms := mexpWords(sz)
		f, _ := vm.MemoryGasCost(mem, ms)
		fee += f
		if ms > 0 {
			mem.Resize(ms)
		}
	}
	return fee
}

// mexpRunCounted is mexpRun with the expanding-check count (verification only).
func mexpRunCounted(mem *vm.Memory, sizes []uint64) (fee uint64, expand int) {
	for _, sz := range sizes {
		ms := mexpWords(sz)
		f, _ := vm.MemoryGasCost(mem, ms)
		if f > 0 {
			expand++
		}
		fee += f
		if ms > 0 {
			mem.Resize(ms)
		}
	}
	return fee, expand
}

func mexpExpected(sizes []uint64) (fee uint64, final uint64, expand int) {
	var last uint64
	for _, sz := range sizes {
		w := vm.ToWordSize(sz)
		if w*32 > final {
			total := w*3 + w*w/512
			fee += total - last
			last = total
			final = w * 32
			expand++
		}
	}
	return
}

// release returns the arm's current batch frames to the pool after the
// capacity check (outside timing).
func (a *mexpArm) release() {
	if a.cur == nil {
		return
	}
	for i, m := range a.cur.frames {
		if memCap(m) != a.cur.cap0[i] {
			*a.re++
		}
		m.Free()
		*a.rel++
	}
	a.cur = nil
}

// build is the per-batch arm builder: releases the previous batch, takes n
// fresh frames, returns the body.
func (a *mexpArm) build() (func(), *vm.EVM, []byte, error) {
	a.release()
	b := &mexpBatch{frames: make([]*vm.Memory, 0, a.n), cap0: make([]int, 0, a.n)}
	for i := 0; i < a.n; i++ {
		m := vm.NewMemory()
		if m.Len() != 0 {
			return nil, nil, nil, errors.New("mexp: the pool handed back a non-empty Memory")
		}
		c := memCap(m)
		b.frames = append(b.frames, m)
		b.cap0 = append(b.cap0, c)
		if *a.prepped == 0 && a.info.FramesA+a.info.FramesB == 0 || c < a.info.Cap0Min {
			a.info.Cap0Min = c
		}
		if c > a.info.Cap0Max {
			a.info.Cap0Max = c
		}
		if a.info.Capacity > 0 && uint64(c) >= a.info.Capacity {
			a.info.PooledWarm++
		}
		*a.prepped++
	}
	a.cur = b
	count := a.n
	if a.info.Count < count {
		count = a.info.Count
	}
	sizes := a.sizes
	exh := a.exh
	return func() {
		var total uint64
		for i := 0; i < count; i++ {
			if b.cur >= len(b.frames) {
				b.cur = 0
				*exh++
			}
			m := b.frames[b.cur]
			b.cur++
			total += mexpRun(m, sizes) + uint64(m.Len())
		}
		benchMexpSink += total
	}, nil, nil, nil
}

// benchMexpPrepare validates the request, checks the budget, warms the pool,
// verifies both size lists on separate frames and returns the two per-batch
// builders plus the release function the endpoint must defer.
func benchMexpPrepare(req *BenchMexp) (*BenchMexpInfo, func() (func(), *vm.EVM, []byte, error), func() (func(), *vm.EVM, []byte, error), func(), error) {
	info := &BenchMexpInfo{Count: req.Count, Capacity: req.Capacity}
	noop := func() {}
	if req.Count < 0 || req.Count > 1<<12 || req.Capacity > benchMaxCode || len(req.SizesA) > 1<<16 || len(req.SizesB) > 1<<16 {
		return info, nil, nil, noop, errors.New("mexp: count 0..4096, capacity ≤ 64 KiB, ≤ 65536 sizes per arm")
	}
	if req.Rounds < 1 || req.Rounds > 1000 || req.Iters < 1 || req.Iters > 1000 || req.SubBatches < 1 || req.SubBatches > 64 {
		return info, nil, nil, noop, errors.New("mexp: rounds 1..1000, itersA 1..1000, subBatches 1..64 (set itersA = itersB = 1 for one body call per batch)")
	}
	for _, s := range req.SizesA {
		if s > benchMaxCode {
			return info, nil, nil, noop, fmt.Errorf("mexp: size %d exceeds 64 KiB", s)
		}
	}
	for _, s := range req.SizesB {
		if s > benchMaxCode {
			return info, nil, nil, noop, fmt.Errorf("mexp: size %d exceeds 64 KiB", s)
		}
	}
	perBatch := req.Count * req.Iters * req.SubBatches
	info.FramesPerArm = perBatch * req.Rounds
	capEff := req.Capacity
	if capEff == 0 {
		capEff = benchMaxCode // budget the worst case when no warm capacity is requested
	}
	info.BudgetBytes = uint64(perBatch) * 2 * capEff // held at once: one batch per arm (the previous batch is freed at the next build)
	if info.BudgetBytes > benchMexpBudget || perBatch > 1<<16 {
		return info, nil, nil, noop, fmt.Errorf("mexp: %d frames per batch × 2 arms × %d B = %d B exceeds the %d B budget", perBatch, capEff, info.BudgetBytes, benchMexpBudget)
	}
	var released int
	// warm the pool with as many frames as one batch per arm needs (separate from the timed frames)
	if req.Capacity > 0 {
		warm := make([]*vm.Memory, 0, 2*perBatch)
		for i := 0; i < 2*perBatch; i++ {
			m := vm.NewMemory()
			m.Resize(req.Capacity)
			warm = append(warm, m)
		}
		for _, m := range warm {
			m.Free()
			released++
		}
	}
	// verification on one separate frame per arm, outside timing
	for arm, sizes := range [][]uint64{req.SizesA, req.SizesB} {
		m := vm.NewMemory()
		fee, expand := mexpRunCounted(m, sizes)
		wfee, wfinal, wexpand := mexpExpected(sizes)
		if fee != wfee || uint64(m.Len()) != wfinal || expand != wexpand {
			info.Verify = fmt.Sprintf("arm %c: fee %d (want %d), final %d (want %d), expanding checks %d (want %d)", 'A'+arm, fee, wfee, m.Len(), wfinal, expand, wexpand)
		}
		if arm == 0 {
			info.FeeA, info.FinalA, info.ExpandA = fee, uint64(m.Len()), expand
		} else {
			info.FeeB, info.FinalB, info.ExpandB = fee, uint64(m.Len()), expand
		}
		m.Free()
		released++
	}
	info.Released = released
	armA := &mexpArm{sizes: req.SizesA, n: perBatch, prepped: &info.FramesA, exh: &info.ExhaustedA, re: &info.ReallocA, info: info, rel: &info.Released}
	armB := &mexpArm{sizes: req.SizesB, n: perBatch, prepped: &info.FramesB, exh: &info.ExhaustedB, re: &info.ReallocB, info: info, rel: &info.Released}
	release := func() { armA.release(); armB.release() }
	return info, armA.build, armB.build, release, nil
}
