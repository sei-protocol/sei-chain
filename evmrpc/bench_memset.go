package evmrpc

// bench_memset.go — call-output-copy isolation mode of debug_benchProgram
// (gas-repricing, cross-cutting/supplementary experiments/call-output-copy,
// PLAN §4 Step A): times the exact production Memory.Set(o, q, ret) call that
// the CALL handler uses for the automatic return-data copy, outside a complete
// CALL. ret comes from the production RETURN path (Memory.GetCopy on a child
// memory obtained through the pool), the destination from the caller path
// (vm.NewMemory() from the pool, Resize). Buffers are prepared and expanded
// outside timing and their owning references are held for the request.
//
//	A: count × dst.Set(o, q, ret)      B: count × dst.Set(o, 0, ret)   (mode "set")
//	A: count × dst.Set(o, 0, ret)      B: the same                     (mode "null": the zero-vs-zero pair)
//
// The timed body is the whole count loop (ItersA = ItersB = 1 from the client),
// so count = 0 is an empty loop and the count regression's intercept is the
// timer and loop overhead. pool > 1 rotates through independently generated
// (dst, ret) pairs with an identical traversal in A and B. The response records
// every pair's lengths, capacities, pooled origin, and the residues modulo 32,
// 64 and 4096 of the copy addresses (dst base + o, ret base); exact addresses
// stay out of the response.

import (
	"errors"
	"fmt"
	"unsafe"

	"github.com/ethereum/go-ethereum/core/vm"
)

type BenchMemset struct {
	C     uint64 `json:"c"`     // child return length (source bytes)
	Q     uint64 `json:"q"`     // requested output length (copied m = min(q, c) by Set's caller contract? no: Set copies min(size, len(value)); here size = q, value = ret of c bytes)
	O     uint64 `json:"o"`     // destination offset
	Dst   uint64 `json:"dst"`   // destination memory size (pre-expanded)
	Pool  int    `json:"pool"`  // (dst, ret) pairs rotated per call; 0 or 1 = one pair
	Count int    `json:"count"` // Set calls per timed batch (k); 0 = empty loop
	Mode  string `json:"mode"`  // set | null
}

type BenchMemsetPair struct {
	Gen        int    `json:"gen"`
	DstLen     int    `json:"dstLen"`
	DstCap     int    `json:"dstCap"`
	DstPooled  bool   `json:"dstPooled"` // the pool handed back a Memory with an existing backing store
	RetLen     int    `json:"retLen"`
	RetCap     int    `json:"retCap"`
	DstMod32   uint64 `json:"dstMod32"` // of dst base + o (the copy destination)
	DstMod64   uint64 `json:"dstMod64"`
	DstMod4096 uint64 `json:"dstMod4096"`
	RetMod32   uint64 `json:"retMod32"` // of ret base (the copy source)
	RetMod64   uint64 `json:"retMod64"`
	RetMod4096 uint64 `json:"retMod4096"`
	DMod4096   uint64 `json:"dMod4096"` // (dst+o − ret) mod 4096
	Overlap    bool   `json:"overlap"`  // the two backing arrays overlap (never expected: separate allocations)
}

type BenchMemsetInfo struct {
	C, Q, O, Dst uint64
	M            uint64            `json:"m"` // bytes Set copies: min(q, c)
	Pool         int               `json:"pool"`
	Count        int               `json:"count"`
	Mode         string            `json:"mode"`
	Pairs        []BenchMemsetPair `json:"pairs"`
	Verify       string            `json:"verify"` // "" = copied bytes and sentinels correct after one execution of the body
}

type memsetPair struct {
	dst *vm.Memory
	ret []byte
}

var benchMemsetSink byte

func benchMemsetPrepare(req *BenchMemset) (BenchMemsetInfo, func() (func(), *vm.EVM, []byte, error), func() (func(), *vm.EVM, []byte, error), error) {
	info := BenchMemsetInfo{C: req.C, Q: req.Q, O: req.O, Dst: req.Dst, Pool: req.Pool, Count: req.Count, Mode: req.Mode}
	if req.Dst == 0 || req.Dst > benchMaxCode || req.C > benchMaxCode || req.Count < 0 || req.Count > 1<<16 || req.Pool < 0 || req.Pool > 64 {
		return info, nil, nil, errors.New("memset: dst 1..64 KiB, c ≤ 64 KiB, count 0..65536, pool 0..64")
	}
	if req.O+req.Q > req.Dst {
		return info, nil, nil, fmt.Errorf("memset: o + q = %d exceeds the destination size %d", req.O+req.Q, req.Dst)
	}
	switch req.Mode {
	case "set", "null":
	default:
		return info, nil, nil, errors.New("memset mode must be set or null")
	}
	pool := req.Pool
	if pool < 1 {
		pool = 1
	}
	info.Pool = pool
	m := req.Q
	if req.C < m {
		m = req.C
	}
	info.M = m
	pairs := make([]memsetPair, pool)
	for i := range pairs {
		// source: the production RETURN path — a child memory from the pool, resized, then GetCopy
		child := vm.NewMemory()
		child.Resize(req.C)
		cs := child.Store()
		for j := range cs {
			cs[j] = byte(0x11*(i+1)) ^ byte(j)
		}
		ret := child.GetCopy(0, req.C)
		child.Free()
		// destination: the caller path — a Memory from the pool, resized to the pre-expanded size, filled with a sentinel
		dst := vm.NewMemory()
		pooled := cap(dst.Store()) > 0
		dst.Resize(req.Dst)
		ds := dst.Store()
		for j := range ds {
			ds[j] = 0xA5 ^ byte(i)
		}
		pairs[i] = memsetPair{dst: dst, ret: ret}
		var retBase, dstBase uintptr
		if len(ret) > 0 {
			retBase = uintptr(unsafe.Pointer(&ret[0]))
		}
		dstBase = uintptr(unsafe.Pointer(&ds[0]))
		dcopy := dstBase + uintptr(req.O)
		p := BenchMemsetPair{Gen: i, DstLen: len(ds), DstCap: cap(ds), DstPooled: pooled, RetLen: len(ret), RetCap: cap(ret),
			DstMod32: uint64(dcopy % 32), DstMod64: uint64(dcopy % 64), DstMod4096: uint64(dcopy % 4096),
			RetMod32: uint64(retBase % 32), RetMod64: uint64(retBase % 64), RetMod4096: uint64(retBase % 4096),
			DMod4096: uint64((dcopy - retBase) % 4096)}
		if len(ret) > 0 {
			rEnd := retBase + uintptr(cap(ret))
			dEnd := dstBase + uintptr(cap(ds))
			p.Overlap = retBase < dEnd && dstBase < rEnd
		}
		info.Pairs = append(info.Pairs, p)
	}
	count, o := req.Count, req.O
	qA, qB := req.Q, uint64(0)
	if req.Mode == "null" {
		qA = 0
	}
	body := func(q uint64) func() {
		return func() {
			for i := 0; i < count; i++ {
				p := &pairs[i%pool]
				p.dst.Set(o, q, p.ret)
			}
			benchMemsetSink = pairs[0].dst.Store()[o]
		}
	}
	// verification: run the A body once, then check the copied range and the sentinels of every pair
	body(qA)()
	for i := range pairs {
		ds := pairs[i].dst.Store()
		want := byte(0xA5 ^ byte(i))
		copied := uint64(0)
		if qA > 0 && count > 0 {
			copied = m // Set copies min(size, len(value)) bytes via copy()
		}
		for j := uint64(0); j < uint64(len(ds)); j++ {
			var exp byte
			if j >= o && j < o+copied {
				exp = pairs[i].ret[j-o]
			} else {
				exp = want
			}
			if ds[j] != exp {
				info.Verify = fmt.Sprintf("pair %d: byte %d = %#x, want %#x (o %d, copied %d)", i, j, ds[j], exp, o, copied)
				break
			}
		}
		if info.Verify != "" {
			break
		}
	}
	mkA := func() (func(), *vm.EVM, []byte, error) { return body(qA), nil, nil, nil }
	mkB := func() (func(), *vm.EVM, []byte, error) { return body(qB), nil, nil, nil }
	return info, mkA, mkB, nil
}
