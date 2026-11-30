package view

import (
	"testing"

	"github.com/stretchr/testify/require"
)

// The tracer classifies each listed read by the layer that answered it, counts every read while
// armed, and records nothing for keys it does not list.
func TestReadTraceClassifiesLayers(t *testing.T) {
	manager, _ := newTestManager(t, map[string][]byte{"flushed": []byte("v"), "other": []byte("o")}, 2, 1<<20)
	require.NoError(t, manager.Set([]byte("staged"), []byte("s")))

	tr, err := ArmReadTrace([][]byte{[]byte("flushed"), []byte("staged"), []byte("absent")}, ReadTraceConfig{Level: 1, MaxEvents: 16})
	require.NoError(t, err)
	_, err = ArmReadTrace(nil, ReadTraceConfig{})
	require.ErrorIs(t, err, ErrReadTraceArmed, "a second tracer must be refused while one is armed")

	get := func(key string) (bool, int) {
		v, found, err := manager.Get([]byte(key), true)
		require.NoError(t, err)
		return found, len(v)
	}
	get("other")   // unlisted: counted, not recorded
	get("flushed") // cache miss -> engine read scheduled
	get("flushed") // cache hit
	get("staged")  // unflushed versioned data
	get("absent")  // engine read, not found
	get("absent")  // negative cache hit

	res := tr.Disarm()
	require.EqualValues(t, 6, res.TotalReads)
	require.EqualValues(t, 5, res.Matched)
	require.EqualValues(t, 0, res.Dropped)
	require.Len(t, res.Events, 5)
	want := []struct {
		key     string
		outcome ReadOutcome
		found   bool
	}{
		{"flushed", ReadMissScheduled, true},
		{"flushed", ReadCacheHit, true},
		{"staged", ReadVersionedHit, true},
		{"absent", ReadMissScheduled, false},
		{"absent", ReadCacheNegativeHit, false},
	}
	for i, w := range want {
		ev := res.Events[i]
		require.Equal(t, w.key, ev.Key, "event %d", i)
		require.Equal(t, w.outcome, ev.Outcome, "event %d (%s): %s", i, ev.Key, ev.Outcome)
		require.Equal(t, w.found, ev.Found, "event %d", i)
		require.Equal(t, uint64(i+1), ev.Seq)
		require.Nil(t, ev.DB, "level 1 carries no engine statistics")
		if ev.Outcome == ReadMissScheduled {
			require.Positive(t, ev.Wait, "a scheduled miss records its wait")
		}
	}

	// Disarmed: reads are not counted or recorded.
	get("flushed")
	require.EqualValues(t, 6, tr.Disarm().TotalReads)
	require.Nil(t, activeReadTracer.Load())
}

func TestReadTraceBoundsEvents(t *testing.T) {
	manager, _ := newTestManager(t, map[string][]byte{"k": []byte("v")}, 1, 1<<20)
	tr, err := ArmReadTrace([][]byte{[]byte("k")}, ReadTraceConfig{Level: 1, MaxEvents: 2})
	require.NoError(t, err)
	for i := 0; i < 5; i++ {
		_, _, err := manager.Get([]byte("k"), true)
		require.NoError(t, err)
	}
	res := tr.Disarm()
	require.Len(t, res.Events, 2)
	require.EqualValues(t, 3, res.Dropped)
	require.EqualValues(t, 5, res.Matched)
}
