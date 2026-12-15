package evmrpc

import (
	"testing"

	"github.com/stretchr/testify/require"
)

func mexpSizes(E int) (target, control []uint64) {
	step := 512 / E
	words := make([]int, 0, 512)
	for i := 1; i <= E; i++ {
		words = append(words, i*step)
	}
	for len(words) < 512 {
		words = append(words, 1)
	}
	for _, w := range words {
		target = append(target, uint64(32*w))
	}
	rev := make([]uint64, len(target))
	for i := range target {
		rev[i] = target[len(target)-1-i]
	}
	for k := range rev {
		if rev[k] == 16384 {
			rev[0], rev[k] = rev[k], rev[0]
			break
		}
	}
	return target, rev
}

func TestBenchMexpVerificationAndAccounting(t *testing.T) {
	tgt, ctl := mexpSizes(16)
	req := &BenchMexp{SizesA: tgt, SizesB: ctl, Count: 4, Capacity: 16384, Rounds: 3, Iters: 1, SubBatches: 1}
	info, mkA, mkB, release, err := benchMexpPrepare(req)
	require.NoError(t, err)
	defer release()
	require.Equal(t, "", info.Verify)
	require.EqualValues(t, 2048, info.FeeA)
	require.EqualValues(t, 2048, info.FeeB)
	require.EqualValues(t, 16384, info.FinalA)
	require.EqualValues(t, 16384, info.FinalB)
	require.Equal(t, 16, info.ExpandA)
	require.Equal(t, 1, info.ExpandB)
	require.Equal(t, 12, info.FramesPerArm)
	// three batches per arm, one body call each (iters = subBatches = 1)
	for r := 0; r < 3; r++ {
		fnA, _, _, err := mkA()
		require.NoError(t, err)
		fnA()
		fnB, _, _, err := mkB()
		require.NoError(t, err)
		fnB()
	}
	release()
	require.Equal(t, 12, info.FramesA)
	require.Equal(t, 12, info.FramesB)
	require.Equal(t, 0, info.ExhaustedA)
	require.Equal(t, 0, info.ExhaustedB)
	require.Equal(t, 0, info.ReallocA, "warm frames must not grow")
	require.Equal(t, 0, info.ReallocB)
	require.GreaterOrEqual(t, info.Cap0Min, 16384, "pool warm-up must hand back ≥ capacity")
	require.Equal(t, info.FramesA+info.FramesB, info.PooledWarm)
	// released = warm-up (2 × 4) + verification (2) + timed (24)
	require.Equal(t, 8+2+24, info.Released)
	require.Greater(t, benchMexpSink, uint64(0))
}

func TestBenchMexpSwappedArmsAndIdentical(t *testing.T) {
	tgt, ctl := mexpSizes(512)
	info, _, _, release, err := benchMexpPrepare(&BenchMexp{SizesA: ctl, SizesB: tgt, Count: 1, Capacity: 16384, Rounds: 2, Iters: 1, SubBatches: 1})
	require.NoError(t, err)
	release()
	require.Equal(t, 1, info.ExpandA)
	require.Equal(t, 512, info.ExpandB)
	info, _, _, release, err = benchMexpPrepare(&BenchMexp{SizesA: tgt, SizesB: tgt, Count: 1, Capacity: 16384, Rounds: 2, Iters: 1, SubBatches: 1})
	require.NoError(t, err)
	release()
	require.Equal(t, 512, info.ExpandA)
	require.Equal(t, 512, info.ExpandB)
	require.EqualValues(t, 2048, info.FeeA)
	require.EqualValues(t, info.FeeA, info.FeeB)
}

func TestBenchMexpEmptyLoopAndCold(t *testing.T) {
	tgt, ctl := mexpSizes(1)
	info, mkA, _, release, err := benchMexpPrepare(&BenchMexp{SizesA: tgt, SizesB: ctl, Count: 0, Capacity: 16384, Rounds: 1, Iters: 1, SubBatches: 1})
	require.NoError(t, err)
	fn, _, _, err := mkA()
	require.NoError(t, err)
	fn()
	release()
	require.Equal(t, 0, info.FramesA)
	require.Equal(t, 0, info.ExhaustedA)
	// no warm-up requested: frames may start cold and grow; that must show up as realloc, never as exhaustion
	info, mkA, _, release, err = benchMexpPrepare(&BenchMexp{SizesA: tgt, SizesB: ctl, Count: 2, Capacity: 0, Rounds: 1, Iters: 1, SubBatches: 1})
	require.NoError(t, err)
	fn, _, _, err = mkA()
	require.NoError(t, err)
	fn()
	release()
	require.Equal(t, 2, info.FramesA)
	require.Equal(t, 0, info.ExhaustedA)
	require.Equal(t, 0, info.PooledWarm)
}

func TestBenchMexpRejects(t *testing.T) {
	tgt, ctl := mexpSizes(4)
	bad := []*BenchMexp{
		{SizesA: tgt, SizesB: ctl, Count: -1, Capacity: 16384, Rounds: 1, Iters: 1, SubBatches: 1},
		{SizesA: tgt, SizesB: ctl, Count: 1, Capacity: 1 << 20, Rounds: 1, Iters: 1, SubBatches: 1},
		{SizesA: []uint64{1 << 20}, SizesB: ctl, Count: 1, Capacity: 16384, Rounds: 1, Iters: 1, SubBatches: 1},
		{SizesA: tgt, SizesB: ctl, Count: 4096, Capacity: 65536, Rounds: 1, Iters: 1, SubBatches: 1}, // 4096 × 2 × 64 KiB = 512 MiB > budget
		{SizesA: tgt, SizesB: ctl, Count: 1, Capacity: 16384, Rounds: 0, Iters: 1, SubBatches: 1},
		{SizesA: tgt, SizesB: ctl, Count: 1, Capacity: 16384, Rounds: 1, Iters: 0, SubBatches: 1},
	}
	for i, r := range bad {
		_, _, _, release, err := benchMexpPrepare(r)
		release()
		require.Error(t, err, "case %d", i)
	}
}
