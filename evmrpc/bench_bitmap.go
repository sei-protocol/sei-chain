package evmrpc

// bench_bitmap.go — bytecode-analysis mode of debug_benchProgram (gas-repricing,
// cross-cutting/supplementary experiments/bytecode-analysis): times the
// production PUSH-data bitmap builder (core/vm CodeBitmap, the function
// Contract.isCode calls on a cache miss) on a supplied runtime bytecode. Each
// timed call allocates and builds a fresh bitmap (no scratch reuse); the last
// result is kept in a sink so the work cannot be elided. Modes:
//
//	build    k × CodeBitmap(code) per batch
//	control  k × an otherwise matched empty loop body (reads one code byte)
//
// Direct, StateDB-free, like the precompile direct-Run path. The response
// carries the bitmap length and bytes (for the client's independent check)
// and, when diag is requested, the allocation bytes/objects of one build.

import (
	"errors"
	"fmt"
	"runtime"

	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/ethereum/go-ethereum/core/vm"
)

type BenchBitmap struct {
	Code hexutil.Bytes `json:"code"`
	Mode string        `json:"mode"` // build | control
}

type BenchBitmapInfo struct {
	CodeLen     int           `json:"codeLen"`
	BitmapLen   int           `json:"bitmapLen"`
	Bitmap      hexutil.Bytes `json:"bitmap"`
	AllocBytes  uint64        `json:"allocBytes,omitempty"` // one build, runtime.MemStats delta (diag)
	AllocObjs   uint64        `json:"allocObjs,omitempty"`
	ControlMode bool          `json:"controlMode"`
}

var benchBitmapSink vm.Bitvec
var benchBitmapSinkByte byte

func benchBitmapPrepare(req *BenchBitmap, diag bool) (BenchBitmapInfo, func() (func(), *vm.EVM, []byte, error), error) {
	code := []byte(req.Code)
	if len(code) > benchMaxCode {
		return BenchBitmapInfo{}, nil, fmt.Errorf("code above %d bytes", benchMaxCode)
	}
	info := BenchBitmapInfo{CodeLen: len(code)}
	bits := vm.CodeBitmap(code)
	info.BitmapLen = len(bits)
	info.Bitmap = hexutil.Bytes(bits)
	if diag {
		var m0, m1 runtime.MemStats
		runtime.ReadMemStats(&m0)
		b := vm.CodeBitmap(code)
		runtime.ReadMemStats(&m1)
		benchBitmapSink = b
		info.AllocBytes, info.AllocObjs = m1.TotalAlloc-m0.TotalAlloc, m1.Mallocs-m0.Mallocs
	}
	switch req.Mode {
	case "build", "":
		return info, func() (func(), *vm.EVM, []byte, error) {
			return func() { benchBitmapSink = vm.CodeBitmap(code) }, nil, nil, nil
		}, nil
	case "control":
		info.ControlMode = true
		return info, func() (func(), *vm.EVM, []byte, error) {
			return func() {
				if len(code) > 0 {
					benchBitmapSinkByte = code[0]
				}
			}, nil, nil, nil
		}, nil
	}
	return info, nil, errors.New("bitmap mode must be build or control")
}
