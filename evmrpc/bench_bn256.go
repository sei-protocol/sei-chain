package evmrpc

// bench_bn256.go — bn256ScalarMul split-stage mode of debug_benchProgram
// (gas-repricing, cross-cutting/supplementary experiments/bn256-scalarmul).
// Direct, StateDB-free, like the precompile direct-Run path; uses the pinned
// Cloudflare implementation's measurement-only split API
// (crypto/bn256/cloudflare/bench_split.go). The timed function of a batch is
// chosen by Mode; everything else (parsing, decomposition, table, prepared
// points) is built once per batch outside the clock:
//
//	run      the unmodified precompile Run (reference; same as precompile mode)
//	split    BenchScalarMulSplit: all five stages with diagnostic stage timers
//	parse    BenchParse of the 64-byte point
//	decomp   BenchDecompose of the scalar
//	precomp  BenchPrecompute of the parsed point
//	loop     BenchLoop over the prepared table and digits (digits may be synthetic)
//	output   BenchCopy + BenchOutput of the prepared projective loop result
//	copy     BenchCopy only (the output mode's control)
//
// The response carries the counters of the input (L, N, additions by branch,
// inversion) and, for split, the stage sums of every batch.

import (
	"bytes"
	"errors"
	"fmt"
	"math/big"

	"github.com/ethereum/go-ethereum/common/hexutil"
	bn256 "github.com/ethereum/go-ethereum/crypto/bn256/cloudflare"
)

type BenchBn256 struct {
	Input   hexutil.Bytes `json:"input"`   // 96-byte precompile input (shorter inputs are right-padded like getData)
	Mode    string        `json:"mode"`    // run | split | parse | decomp | precomp | loop | output | copy
	Digits  []uint8       `json:"digits"`  // loop mode: synthetic digit sequence (values 0–3) instead of the scalar's decomposition
	WantOut hexutil.Bytes `json:"wantOut"` // expected precompile output (checked for run / split / the natural loop)
}

type BenchBn256Counters struct {
	ScalarBits int     `json:"scalarBits"`
	Popcount   int     `json:"popcount"`
	L          int     `json:"L"`
	N          int     `json:"N"`
	AddFull    int     `json:"addFull"`
	AddCheap   int     `json:"addCheap"`
	AddDouble  int     `json:"addDouble"`
	Inverted   bool    `json:"inverted"`
	Digits     []uint8 `json:"digits"`
	OutLen     int     `json:"outLen"`
	LoopDigits int     `json:"loopDigits"` // digits the timed loop actually ran (synthetic or natural)
	LoopN      int     `json:"loopN"`
	LoopFull   int     `json:"loopAddFull"`
	LoopCheap  int     `json:"loopAddCheap"`
	LoopDouble int     `json:"loopAddDouble"`
}

type BenchBn256Stages struct {
	Parse, Decomp, Precomp, Loop, Output float64 // ns per Run, averaged over the batch
}

func benchBn256Pad(in []byte) []byte {
	out := make([]byte, 96)
	copy(out, in)
	return out
}

// benchBn256Prepare validates the input against the production path and
// returns the batch runner factory for the mode.
func benchBn256Prepare(req *BenchBn256) (counters BenchBn256Counters, mk func() (func(), *BenchBn256Stages), err error) {
	input := benchBn256Pad(req.Input)
	out, _, c, err := bn256.BenchScalarMulSplit(input)
	if err != nil {
		return counters, nil, err
	}
	ref := new(bn256.G1)
	p, err := bn256.BenchParse(input[:64])
	if err != nil {
		return counters, nil, err
	}
	ref.ScalarMult(p, new(big.Int).SetBytes(input[64:96]))
	if !bytes.Equal(ref.Marshal(), out) {
		return counters, nil, errors.New("split output differs from the production ScalarMult")
	}
	if len(req.WantOut) > 0 && !bytes.Equal(out, req.WantOut) {
		return counters, nil, errors.New("output differs from the client's independent expectation")
	}
	counters = BenchBn256Counters{ScalarBits: c.ScalarBits, Popcount: c.Popcount, L: c.L, N: c.N, AddFull: c.AddFull, AddCheap: c.AddCheap, AddDouble: c.AddDouble, Inverted: c.Inverted, Digits: c.Digits, OutLen: len(out)}
	k := new(big.Int).SetBytes(input[64:96])
	digits := c.Digits
	if len(req.Digits) > 0 {
		for _, d := range req.Digits {
			if d > 3 {
				return counters, nil, errors.New("synthetic digits must be 0–3")
			}
		}
		digits = req.Digits
	}
	// counters of the loop that will actually be timed
	{
		tab := bn256.BenchPrecompute(p)
		var lc bn256.BenchSplitCounters
		bn256.BenchLoop(new(bn256.G1), tab, digits, &lc)
		counters.LoopDigits, counters.LoopFull, counters.LoopCheap, counters.LoopDouble = len(digits), lc.AddFull, lc.AddCheap, lc.AddDouble
		for _, d := range digits {
			if d != 0 {
				counters.LoopN++
			}
		}
	}
	var sink []byte
	switch req.Mode {
	case "run", "":
		mk = func() (func(), *BenchBn256Stages) {
			return func() {
				r := new(bn256.G1)
				q, _ := bn256.BenchParse(input[:64])
				r.ScalarMult(q, new(big.Int).SetBytes(input[64:96]))
				sink = r.Marshal()
			}, nil
		}
	case "split":
		mk = func() (func(), *BenchBn256Stages) {
			st := &BenchBn256Stages{}
			n := 0
			return func() {
				o, s, _, _ := bn256.BenchScalarMulSplit(input)
				sink = o
				st.Parse += float64(s.Parse)
				st.Decomp += float64(s.Decomp)
				st.Precomp += float64(s.Precomp)
				st.Loop += float64(s.Loop)
				st.Output += float64(s.Output)
				n++
			}, st
		}
	case "parse":
		mk = func() (func(), *BenchBn256Stages) {
			return func() { q, _ := bn256.BenchParse(input[:64]); _ = q }, nil
		}
	case "decomp":
		mk = func() (func(), *BenchBn256Stages) {
			return func() { d := bn256.BenchDecompose(k); _ = d }, nil
		}
	case "precomp":
		mk = func() (func(), *BenchBn256Stages) {
			return func() { t := bn256.BenchPrecompute(p); _ = t }, nil
		}
	case "loop":
		mk = func() (func(), *BenchBn256Stages) {
			tab := bn256.BenchPrecompute(p)
			res := new(bn256.G1)
			return func() { bn256.BenchLoop(res, tab, digits, nil) }, nil
		}
	case "output", "copy":
		mk = func() (func(), *BenchBn256Stages) {
			tab := bn256.BenchPrecompute(p)
			res := new(bn256.G1)
			bn256.BenchLoop(res, tab, digits, nil)
			if req.Mode == "copy" {
				return func() { cp := bn256.BenchCopy(res); _ = cp }, nil
			}
			return func() { cp := bn256.BenchCopy(res); sink = bn256.BenchOutput(cp) }, nil
		}
	default:
		return counters, nil, fmt.Errorf("unknown bn256 mode %q", req.Mode)
	}
	_ = sink
	return counters, mk, nil
}
