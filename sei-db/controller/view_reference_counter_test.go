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

	_, reserved := counter.Reserve("view", testStart)
	require.Equal(t, uint64(0), reserved)
}

func TestViewReferenceCounterAssignsUniqueSerials(t *testing.T) {
	counter := NewViewReferenceCounter(testStaleThreshold, 5)

	seen := map[uint64]bool{}
	for i := 0; i < 100; i++ {
		serial, reserved := counter.Reserve("view", testStart)
		require.Equal(t, uint64(5), reserved)
		require.False(t, seen[serial], "serial %d assigned twice", serial)
		seen[serial] = true
	}
}

func TestViewReferenceCounterLowerPruneRequestDoesNotLowerWhereReservationsStart(t *testing.T) {
	counter := NewViewReferenceCounter(testStaleThreshold, 0)
	counter.RequestPrune(10)
	counter.RequestPrune(5)

	_, reserved := counter.Reserve("view", testStart)
	require.Equal(t, uint64(10), reserved)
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
	counter := NewViewReferenceCounter(testStaleThreshold, 5)
	serial, reserved := counter.Reserve("view", testStart)
	require.Equal(t, uint64(5), reserved)

	require.Equal(t, uint64(5), counter.RequestPrune(10))
	require.Equal(t, uint64(5), counter.RequestPrune(10))

	counter.Release(serial)
	require.Equal(t, uint64(10), counter.RequestPrune(10))
}

func TestViewReferenceCounterOpenViewAtOrAboveRequestedHeightDoesNotLimitTheGrant(t *testing.T) {
	counter := NewViewReferenceCounter(testStaleThreshold, 0)
	counter.RequestPrune(10)
	_, reserved := counter.Reserve("at", testStart)
	require.Equal(t, uint64(10), reserved)
	counter.RequestPrune(20)
	_, reserved = counter.Reserve("above", testStart)
	require.Equal(t, uint64(20), reserved)

	require.Equal(t, uint64(10), counter.RequestPrune(10))
}

func TestViewReferenceCounterTwoViewsOnOneBlockNeedTwoReleases(t *testing.T) {
	counter := NewViewReferenceCounter(testStaleThreshold, 5)
	first, reserved := counter.Reserve("first", testStart)
	require.Equal(t, uint64(5), reserved)
	second, reserved := counter.Reserve("second", testStart)
	require.Equal(t, uint64(5), reserved)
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
		counter.RequestPrune(height)
		serial, reserved := counter.Reserve("view", testStart)
		require.Equal(t, height, reserved)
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
	counter.RequestPrune(500_000_000_000)
	serial, reserved := counter.Reserve("view", testStart)
	require.Equal(t, uint64(500_000_000_000), reserved)
	counter.RequestPrune(2_000_000_000_000)
	_, reserved = counter.Reserve("above", testStart)
	require.Equal(t, uint64(2_000_000_000_000), reserved)

	require.Equal(t, uint64(500_000_000_000), counter.RequestPrune(1_000_000_000_000))

	counter.Release(serial)
	require.Equal(t, uint64(1_000_000_000_000), counter.RequestPrune(1_000_000_000_000))
}

func TestViewReferenceCounterStartingHeightIsAlreadyPrunable(t *testing.T) {
	counter := NewViewReferenceCounter(testStaleThreshold, 200_000_000)

	_, reserved := counter.Reserve("view", testStart)
	require.Equal(t, uint64(200_000_000), reserved)

	require.Equal(t, uint64(200_000_000), counter.RequestPrune(200_000_000))
	require.Equal(t, uint64(200_000_000), counter.RequestPrune(200_000_001))
}

func TestViewReferenceCounterReleaseOfUnknownSerialPanics(t *testing.T) {
	counter := NewViewReferenceCounter(testStaleThreshold, 0)

	require.Panics(t, func() { counter.Release(42) })
}

func TestViewReferenceCounterDoubleReleasePanics(t *testing.T) {
	counter := NewViewReferenceCounter(testStaleThreshold, 5)
	serial, reserved := counter.Reserve("view", testStart)
	require.Equal(t, uint64(5), reserved)
	counter.Release(serial)

	require.Panics(t, func() { counter.Release(serial) })
}

func TestViewReferenceCounterReleasingAnyViewKeepsOpeningOrder(t *testing.T) {
	counter := NewViewReferenceCounter(testStaleThreshold, 5)
	serials := make([]uint64, 5)
	for i := range serials {
		serial, reserved := counter.Reserve("view", testStart.Add(time.Duration(i)*time.Second))
		require.Equal(t, uint64(5), reserved)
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
	counter := NewViewReferenceCounter(testStaleThreshold, 5)
	serial, reserved := counter.Reserve("view", testStart)
	require.Equal(t, uint64(5), reserved)
	counter.Release(serial)

	require.Empty(t, counter.GetStaleViews(testStart.Add(time.Hour)))
}

func TestViewReferenceCounterReportsStaleViewUntilReleased(t *testing.T) {
	counter := NewViewReferenceCounter(testStaleThreshold, 5)
	serial, reserved := counter.Reserve("eth_getBlockByNumber", testStart)
	require.Equal(t, uint64(5), reserved)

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
	counter := NewViewReferenceCounter(testStaleThreshold, 5)
	old, reserved := counter.Reserve("old", testStart)
	require.Equal(t, uint64(5), reserved)
	young, reserved := counter.Reserve("young", testStart.Add(testStaleThreshold))
	require.Equal(t, uint64(5), reserved)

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
	counter := NewViewReferenceCounter(testStaleThreshold, 5)
	_, reserved := counter.Reserve("leaked", testStart)
	require.Equal(t, uint64(5), reserved)
	require.Equal(t, uint64(5), counter.RequestPrune(10))

	counter.GetStaleViews(testStart.Add(2 * testStaleThreshold))
	require.Equal(t, uint64(5), counter.RequestPrune(10))

	counter.GetStaleViews(testStart.Add(3 * testStaleThreshold))
	require.Equal(t, uint64(5), counter.RequestPrune(10))
}

func TestViewReferenceCounterReleasedStaleViewStopsBlockingPruning(t *testing.T) {
	counter := NewViewReferenceCounter(testStaleThreshold, 5)
	serial, reserved := counter.Reserve("view", testStart)
	require.Equal(t, uint64(5), reserved)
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
		go runViewReferenceCounterWorker(counter, &wg)
	}
	wg.Wait()

	counter.GetStaleViews(time.Now())
	require.Empty(t, counter.GetStaleViews(time.Now()))
	require.Equal(t, uint64(1_000), counter.RequestPrune(1_000))
}

// runViewReferenceCounterWorker reserves and releases views on counter while requesting pruning and checking
// for stale views, then marks wg done.
func runViewReferenceCounterWorker(counter *ViewReferenceCounter, wg *sync.WaitGroup) {
	defer wg.Done()
	for i := uint64(0); i < 500; i++ {
		serial, _ := counter.Reserve("worker", time.Now())
		counter.GetStaleViews(time.Now())
		counter.Release(serial)
		counter.RequestPrune(i)
	}
}
