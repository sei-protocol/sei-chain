package controller

import (
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

const testStaleThreshold = time.Minute

var testStart = time.Unix(1_000_000, 0)

func TestViewReferenceCounterReservesHeightZeroOnAFreshCounter(t *testing.T) {
	counter := NewViewReferenceCounter(testStaleThreshold, 0)

	_, ok := counter.Reserve("view", 0, testStart)
	require.True(t, ok)
}

func TestViewReferenceCounterAssignsUniqueSerials(t *testing.T) {
	counter := NewViewReferenceCounter(testStaleThreshold, 0)

	seen := map[uint64]bool{}
	for i := 0; i < 100; i++ {
		serial, ok := counter.Reserve("view", 5, testStart)
		require.True(t, ok)
		require.False(t, seen[serial], "serial %d assigned twice", serial)
		seen[serial] = true
	}
}

func TestViewReferenceCounterRefusesReservationsBelowARequestedHeight(t *testing.T) {
	counter := NewViewReferenceCounter(testStaleThreshold, 0)
	require.Equal(t, uint64(10), counter.RequestPrune(10))

	_, ok := counter.Reserve("view", 9, testStart)
	require.False(t, ok)

	_, ok = counter.Reserve("view", 10, testStart)
	require.True(t, ok)
}

func TestViewReferenceCounterLowerRequestDoesNotLowerTheRefusalHeight(t *testing.T) {
	counter := NewViewReferenceCounter(testStaleThreshold, 0)
	counter.RequestPrune(10)
	counter.RequestPrune(5)

	_, ok := counter.Reserve("view", 7, testStart)
	require.False(t, ok)
}

func TestViewReferenceCounterGrantsRequestInFullWhenNoViewIsOpen(t *testing.T) {
	counter := NewViewReferenceCounter(testStaleThreshold, 0)

	require.Equal(t, uint64(0), counter.RequestPrune(0))
	require.Equal(t, uint64(1_000), counter.RequestPrune(1_000))
}

func TestViewReferenceCounterNeverGrantsAboveTheRequestedHeight(t *testing.T) {
	counter := NewViewReferenceCounter(testStaleThreshold, 0)
	require.Equal(t, uint64(10), counter.RequestPrune(10))

	require.Equal(t, uint64(3), counter.RequestPrune(3))
}

func TestViewReferenceCounterOpenViewBelowRequestedHeightLimitsTheGrant(t *testing.T) {
	counter := NewViewReferenceCounter(testStaleThreshold, 0)
	serial, ok := counter.Reserve("view", 5, testStart)
	require.True(t, ok)

	require.Equal(t, uint64(5), counter.RequestPrune(10))
	require.Equal(t, uint64(5), counter.RequestPrune(10))

	counter.Release(serial)
	require.Equal(t, uint64(10), counter.RequestPrune(10))
}

func TestViewReferenceCounterOpenViewAtOrAboveRequestedHeightDoesNotLimitTheGrant(t *testing.T) {
	counter := NewViewReferenceCounter(testStaleThreshold, 0)
	_, ok := counter.Reserve("at", 10, testStart)
	require.True(t, ok)
	_, ok = counter.Reserve("above", 20, testStart)
	require.True(t, ok)

	require.Equal(t, uint64(10), counter.RequestPrune(10))
}

func TestViewReferenceCounterTwoViewsOnOneBlockNeedTwoReleases(t *testing.T) {
	counter := NewViewReferenceCounter(testStaleThreshold, 0)
	first, ok := counter.Reserve("first", 5, testStart)
	require.True(t, ok)
	second, ok := counter.Reserve("second", 5, testStart)
	require.True(t, ok)
	require.Equal(t, uint64(5), counter.RequestPrune(10))

	counter.Release(first)
	require.Equal(t, uint64(5), counter.RequestPrune(10))

	counter.Release(second)
	require.Equal(t, uint64(10), counter.RequestPrune(10))
}

func TestViewReferenceCounterSmallAdvancePastManyOpenHeightsStopsAtLowest(t *testing.T) {
	counter := NewViewReferenceCounter(testStaleThreshold, 0)
	serials := map[uint64]uint64{}
	for height := uint64(10); height < 20; height++ {
		serial, ok := counter.Reserve("view", height, testStart)
		require.True(t, ok)
		serials[height] = serial
	}
	require.Equal(t, uint64(10), counter.RequestPrune(10))

	counter.Release(serials[10])
	require.Equal(t, uint64(11), counter.RequestPrune(12))

	counter.Release(serials[11])
	require.Equal(t, uint64(12), counter.RequestPrune(12))
}

func TestViewReferenceCounterLargeJumpStopsAtLowestOpenHeight(t *testing.T) {
	counter := NewViewReferenceCounter(testStaleThreshold, 0)
	serial, ok := counter.Reserve("view", 500_000_000_000, testStart)
	require.True(t, ok)
	_, ok = counter.Reserve("above", 2_000_000_000_000, testStart)
	require.True(t, ok)

	require.Equal(t, uint64(500_000_000_000), counter.RequestPrune(1_000_000_000_000))

	counter.Release(serial)
	require.Equal(t, uint64(1_000_000_000_000), counter.RequestPrune(1_000_000_000_000))
}

func TestViewReferenceCounterStartingHeightIsAlreadyPrunable(t *testing.T) {
	counter := NewViewReferenceCounter(testStaleThreshold, 200_000_000)

	_, ok := counter.Reserve("below", 199_999_999, testStart)
	require.False(t, ok)
	_, ok = counter.Reserve("at", 200_000_000, testStart)
	require.True(t, ok)

	require.Equal(t, uint64(200_000_000), counter.RequestPrune(200_000_000))
	require.Equal(t, uint64(200_000_000), counter.RequestPrune(200_000_001))
}

func TestViewReferenceCounterReleaseOfUnknownSerialPanics(t *testing.T) {
	counter := NewViewReferenceCounter(testStaleThreshold, 0)

	require.Panics(t, func() { counter.Release(42) })
}

func TestViewReferenceCounterDoubleReleasePanics(t *testing.T) {
	counter := NewViewReferenceCounter(testStaleThreshold, 0)
	serial, ok := counter.Reserve("view", 5, testStart)
	require.True(t, ok)
	counter.Release(serial)

	require.Panics(t, func() { counter.Release(serial) })
}

func TestViewReferenceCounterReleasingAnyViewKeepsOpeningOrder(t *testing.T) {
	counter := NewViewReferenceCounter(testStaleThreshold, 0)
	serials := make([]uint64, 5)
	for i := range serials {
		serial, ok := counter.Reserve("view", 5, testStart.Add(time.Duration(i)*time.Second))
		require.True(t, ok)
		serials[i] = serial
	}

	// Front, middle and back.
	counter.Release(serials[0])
	counter.Release(serials[2])
	counter.Release(serials[4])

	found := counter.GetStaleViews(testStart.Add(time.Hour))
	require.Equal(t, []StaleView{
		{Name: "view", Serial: serials[1], Age: time.Hour - time.Second},
		{Name: "view", Serial: serials[3], Age: time.Hour - 3*time.Second},
	}, found)
}

func TestViewReferenceCounterViewReleasedBeforeThresholdIsNeverReported(t *testing.T) {
	counter := NewViewReferenceCounter(testStaleThreshold, 0)
	serial, ok := counter.Reserve("view", 5, testStart)
	require.True(t, ok)
	counter.Release(serial)

	require.Empty(t, counter.GetStaleViews(testStart.Add(time.Hour)))
}

func TestViewReferenceCounterReportsStaleViewUntilReleased(t *testing.T) {
	counter := NewViewReferenceCounter(testStaleThreshold, 0)
	serial, ok := counter.Reserve("eth_getBlockByNumber", 5, testStart)
	require.True(t, ok)

	require.Empty(t, counter.GetStaleViews(testStart.Add(testStaleThreshold-time.Second)))

	firstReport := testStart.Add(testStaleThreshold + time.Second)
	require.Equal(t, []StaleView{{
		Name:   "eth_getBlockByNumber",
		Serial: serial,
		Age:    testStaleThreshold + time.Second,
	}}, counter.GetStaleViews(firstReport))

	secondReport := firstReport.Add(time.Minute)
	require.Equal(t, []StaleView{{
		Name:   "eth_getBlockByNumber",
		Serial: serial,
		Age:    testStaleThreshold + time.Second + time.Minute,
	}}, counter.GetStaleViews(secondReport))

	counter.Release(serial)
	require.Empty(t, counter.GetStaleViews(secondReport.Add(time.Minute)))
}

func TestViewReferenceCounterGetStaleViewsStopsAtFirstViewUnderThreshold(t *testing.T) {
	counter := NewViewReferenceCounter(testStaleThreshold, 0)
	old, ok := counter.Reserve("old", 5, testStart)
	require.True(t, ok)
	young, ok := counter.Reserve("young", 5, testStart.Add(testStaleThreshold))
	require.True(t, ok)

	now := testStart.Add(testStaleThreshold + time.Second)
	require.Equal(t, []StaleView{{
		Name:   "old",
		Serial: old,
		Age:    testStaleThreshold + time.Second,
	}}, counter.GetStaleViews(now))

	later := testStart.Add(2*testStaleThreshold + time.Second)
	found := counter.GetStaleViews(later)
	require.Equal(t, []StaleView{
		{Name: "old", Serial: old, Age: 2*testStaleThreshold + time.Second},
		{Name: "young", Serial: young, Age: testStaleThreshold + time.Second},
	}, found)
}

func TestViewReferenceCounterLeakedViewKeepsBlockingPruning(t *testing.T) {
	counter := NewViewReferenceCounter(testStaleThreshold, 0)
	_, ok := counter.Reserve("leaked", 5, testStart)
	require.True(t, ok)
	require.Equal(t, uint64(5), counter.RequestPrune(10))

	counter.GetStaleViews(testStart.Add(2 * testStaleThreshold))
	require.Equal(t, uint64(5), counter.RequestPrune(10))

	counter.GetStaleViews(testStart.Add(3 * testStaleThreshold))
	require.Equal(t, uint64(5), counter.RequestPrune(10))
}

func TestViewReferenceCounterReleasedStaleViewStopsBlockingPruning(t *testing.T) {
	counter := NewViewReferenceCounter(testStaleThreshold, 0)
	serial, ok := counter.Reserve("view", 5, testStart)
	require.True(t, ok)
	require.Equal(t, uint64(5), counter.RequestPrune(10))
	counter.GetStaleViews(testStart.Add(2 * testStaleThreshold))

	counter.Release(serial)
	require.Equal(t, uint64(10), counter.RequestPrune(10))
}

func TestViewReferenceCounterConcurrentUse(t *testing.T) {
	counter := NewViewReferenceCounter(time.Nanosecond, 0)
	var wg sync.WaitGroup
	for worker := 0; worker < 8; worker++ {
		wg.Add(1)
		go runViewReferenceCounterWorker(counter, uint64(worker), &wg)
	}
	wg.Wait()

	counter.GetStaleViews(time.Now())
	require.Empty(t, counter.GetStaleViews(time.Now()))
	require.Equal(t, uint64(1_000), counter.RequestPrune(1_000))
}

// runViewReferenceCounterWorker reserves and releases views on counter while requesting pruning and checking
// for stale views, then marks wg done.
func runViewReferenceCounterWorker(counter *ViewReferenceCounter, worker uint64, wg *sync.WaitGroup) {
	defer wg.Done()
	for i := uint64(0); i < 500; i++ {
		height := worker*1_000 + i
		serial, ok := counter.Reserve("worker", height, time.Now())
		if ok {
			counter.GetStaleViews(time.Now())
			counter.Release(serial)
		}
		counter.RequestPrune(i)
	}
}
