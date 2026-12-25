package logfilter

import (
	"sync"
	"sync/atomic"
	"testing"
	"unsafe"

	"github.com/ethereum/go-ethereum/common"
	ethtypes "github.com/ethereum/go-ethereum/core/types"
	"github.com/stretchr/testify/require"
)

func TestLogHeapStructOverheadMatchesStructSize(t *testing.T) {
	t.Parallel()
	require.Equal(t,
		int64(unsafe.Sizeof(ethtypes.Log{}))-int64(common.AddressLength)-logTopicsSliceHeader,
		logHeapStructOverhead,
		"ethtypes.Log layout changed: update logHeapStructOverhead, and if the new field "+
			"references heap data, count it in EstimateLogHeapBytes too",
	)
	require.Equal(t, int64(unsafe.Sizeof([]common.Hash{})), logTopicsSliceHeader)

}

func TestLogBudgetScanLimit(t *testing.T) {
	t.Parallel()
	budget := NewLogBudget(0, 0, 100)

	require.NoError(t, budget.ReserveScan(100))
	require.False(t, budget.Tripped())

	require.ErrorIs(t, budget.ReserveScan(1), ErrTooManyScannedBytes)
	require.True(t, budget.Tripped())
	// A tripped budget stays tripped, and refuses the dimensions that were still within budget.
	require.ErrorIs(t, budget.Reserve(&ethtypes.Log{}), ErrTooManyScannedBytes)
}

func TestLogBudgetScanLimitDisabled(t *testing.T) {
	t.Parallel()
	budget := NewLogBudget(0, 0, 0)

	require.NoError(t, budget.ReserveScan(1<<40))
	require.False(t, budget.Tripped())
}

func TestLogBudgetCountLimit(t *testing.T) {
	t.Parallel()
	budget := NewLogBudget(3, 0, 0)
	log := &ethtypes.Log{Address: common.HexToAddress("0x1")}

	require.NoError(t, budget.Reserve(log))
	require.NoError(t, budget.Reserve(log))
	require.NoError(t, budget.Reserve(log))
	require.ErrorIs(t, budget.Reserve(log), ErrTooManyLogs)
	require.True(t, budget.Tripped())
}

func TestLogBudgetByteLimitOffByOne(t *testing.T) {
	t.Parallel()
	singleLogBytes := EstimateLogHeapBytes(&ethtypes.Log{
		Address: common.HexToAddress("0x1"),
		Data:    []byte("x"),
	})
	budget := NewLogBudget(0, singleLogBytes, 0)

	log := &ethtypes.Log{
		Address: common.HexToAddress("0x1"),
		Data:    []byte("x"),
	}
	require.NoError(t, budget.Reserve(log))
	require.ErrorIs(t, budget.Reserve(log), ErrTooManyLogBytes)
}

func TestLogBudgetHugeDataUnderCountCap(t *testing.T) {
	t.Parallel()
	hugeData := make([]byte, 200<<10)
	log := &ethtypes.Log{
		Address: common.HexToAddress("0x1"),
		Data:    hugeData,
	}
	budget := NewLogBudget(100, EstimateLogHeapBytes(log)-1, 0)

	require.ErrorIs(t, budget.Reserve(log), ErrTooManyLogBytes)
	require.True(t, budget.Tripped())
}

func TestLogBudgetBytesOnly(t *testing.T) {
	t.Parallel()
	huge := make([]byte, 128<<10)
	log := &ethtypes.Log{
		Address: common.HexToAddress("0x1"),
		Data:    huge,
	}
	maxBytes := EstimateLogHeapBytes(log) - 1
	budget := NewLogBudgetBytesOnly(maxBytes)

	require.NoError(t, budget.Reserve(&ethtypes.Log{Address: common.HexToAddress("0x2")}))
	require.ErrorIs(t, budget.Reserve(log), ErrTooManyLogBytes)
}

func TestLogBudgetBytesOnlyNoCountCap(t *testing.T) {
	t.Parallel()
	budget := NewLogBudgetBytesOnly(1 << 30)
	log := &ethtypes.Log{Address: common.HexToAddress("0x1")}

	for i := 0; i < 100; i++ {
		require.NoError(t, budget.Reserve(log))
	}
	require.Equal(t, int64(100), budget.UsedCount())
}

func TestLogBudgetConcurrentSlack(t *testing.T) {
	t.Parallel()
	const (
		workers = 8
		maxLog  = int64(100)
	)
	budget := NewLogBudget(maxLog, 0, 0)
	log := &ethtypes.Log{Address: common.HexToAddress("0x1")}

	var wg sync.WaitGroup
	wg.Add(workers)
	for i := 0; i < workers; i++ {
		go func() {
			defer wg.Done()
			for j := 0; j < 50; j++ {
				_ = budget.Reserve(log)
			}
		}()
	}
	wg.Wait()

	require.True(t, budget.Tripped())
	// Reserve is mutex-protected, so count should not exceed maxLog by more than
	// the single in-flight reservation semantics allow (exactly maxLog reserved).
	require.LessOrEqual(t, budget.usedCount, maxLog)
}

func TestLogBudgetConcurrentAtomicSlackDocumented(t *testing.T) {
	t.Parallel()
	// Document that Tripped() may be observed slightly after concurrent workers
	// stop appending; usedCount remains bounded by Reserve's mutex.
	budget := NewLogBudget(1, 0, 0)
	log := &ethtypes.Log{Address: common.HexToAddress("0x1")}

	var started int32
	var wg sync.WaitGroup
	wg.Add(2)
	for i := 0; i < 2; i++ {
		go func() {
			defer wg.Done()
			atomic.AddInt32(&started, 1)
			for atomic.LoadInt32(&started) < 2 {
			}
			_ = budget.Reserve(log)
		}()
	}
	wg.Wait()
	require.True(t, budget.Tripped())
	require.Equal(t, int64(1), budget.usedCount)
}
