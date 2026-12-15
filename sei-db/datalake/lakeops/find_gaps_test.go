package lakeops

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/sei-protocol/sei-chain/sei-db/db_engine/cdkdatalake"
	"github.com/sei-protocol/sei-chain/sei-tendermint/libs/utils"
)

// findGaps runs FindStoreGaps on the store named "store", failing the test on an error.
func findGaps(
	t *testing.T,
	config cdkdatalake.DataLakeConfig,
	from uint64,
	to uint64,
	maxRuns uint64,
) GapReport {
	report, err := FindStoreGaps(context.Background(), config, "store", from, to, maxRuns, NoProgress{})
	require.NoError(t, err)
	return report
}

// newGappedTestStore returns a bucket holding the store "store" with keys 1 to 30, the objects of missing deleted.
func newGappedTestStore(t *testing.T, missing ...uint64) cdkdatalake.DataLakeConfig {
	config := newTestBucket(t)
	writeStore(t, config, "store", false, keysFrom(1, 30)...)
	for _, key := range missing {
		deleteObject(t, config, "store", key)
	}
	return config
}

func TestFindStoreGapsWithNoGaps(t *testing.T) {
	report := findGaps(t, newGappedTestStore(t), 0, ^uint64(0), 100)
	require.Equal(t, GapReport{Checked: someKeys(1, 30)}, report)
}

func TestFindStoreGapsReportsHolesAsRuns(t *testing.T) {
	report := findGaps(t, newGappedTestStore(t, 10, 11, 20), 0, ^uint64(0), 100)
	require.Equal(t, GapReport{
		Checked:      someKeys(1, 30),
		Runs:         []KeyRun{{First: 10, Last: 11}, {First: 20, Last: 20}},
		RunCount:     2,
		MissingCount: 3,
	}, report)
}

func TestFindStoreGapsReportsHolesAtTheEnds(t *testing.T) {
	report := findGaps(t, newGappedTestStore(t, 1, 2, 30), 0, ^uint64(0), 100)
	require.Equal(t, []KeyRun{{First: 1, Last: 2}, {First: 30, Last: 30}}, report.Runs)
	require.Equal(t, uint64(3), report.MissingCount)
}

func TestFindStoreGapsJoinsARunAcrossCheckBatches(t *testing.T) {
	config := newGappedTestStore(t, keysFrom(3, 10)...)
	// Keys are checked in batches of ReaderCount, so this run spans three batches.
	config.ReaderCount = 4

	report := findGaps(t, config, 0, ^uint64(0), 100)
	require.Equal(t, []KeyRun{{First: 3, Last: 10}}, report.Runs)
	require.Equal(t, uint64(1), report.RunCount)
	require.Equal(t, uint64(8), report.MissingCount)
}

func TestFindStoreGapsCapsTheListedRuns(t *testing.T) {
	config := newGappedTestStore(t, 5, 10, 15)

	report := findGaps(t, config, 0, ^uint64(0), 0)
	require.Empty(t, report.Runs)
	require.Equal(t, uint64(3), report.RunCount)
	require.Equal(t, uint64(3), report.MissingCount)
	require.Equal(t, uint64(5), report.FirstUnlistedRun)

	report = findGaps(t, config, 0, ^uint64(0), 1)
	require.Equal(t, []KeyRun{{First: 5, Last: 5}}, report.Runs)
	require.Equal(t, uint64(3), report.RunCount)
	require.Equal(t, uint64(10), report.FirstUnlistedRun)

	report = findGaps(t, config, 0, ^uint64(0), 3)
	require.Equal(t, []KeyRun{{First: 5, Last: 5}, {First: 10, Last: 10}, {First: 15, Last: 15}}, report.Runs)
	require.Equal(t, uint64(3), report.RunCount)
}

func TestFindStoreGapsChecksOnlyTheRange(t *testing.T) {
	config := newGappedTestStore(t, 10, 20)

	report := findGaps(t, config, 12, 25, 100)
	require.Equal(t, someKeys(12, 25), report.Checked)
	require.Equal(t, []KeyRun{{First: 20, Last: 20}}, report.Runs)

	report = findGaps(t, config, 0, 5, 100)
	require.Equal(t, GapReport{Checked: someKeys(1, 5)}, report)

	report = findGaps(t, config, 40, 50, 100)
	require.Equal(t, GapReport{Checked: utils.None[KeyRun]()}, report)
}

func TestFindStoreGapsIgnoresObjectsAboveTheDurableWatermark(t *testing.T) {
	config := newGappedTestStore(t)
	writeObject(t, config, "store", 32, testValue(32))

	report := findGaps(t, config, 0, ^uint64(0), 100)
	require.Equal(t, GapReport{Checked: someKeys(1, 30)}, report)
}

func TestFindStoreGapsSkipsAStoreThatAllowsGaps(t *testing.T) {
	config := newTestBucket(t)
	writeStore(t, config, "store", true, 4, 9, 30)

	report := findGaps(t, config, 0, ^uint64(0), 100)
	require.Equal(t, GapReport{GapsAllowed: true}, report)
}

func TestFindStoreGapsOfAMissingStore(t *testing.T) {
	_, err := FindStoreGaps(context.Background(), newTestBucket(t), "store", 0, ^uint64(0), 100, NoProgress{})
	require.Error(t, err)
}

func TestFindStoreGapsReportsProgressToTheEnd(t *testing.T) {
	progress := &recordingProgress{}
	_, err := FindStoreGaps(context.Background(), newGappedTestStore(t, 7), "store", 0, ^uint64(0), 100, progress)
	require.NoError(t, err)
	require.NotEmpty(t, progress.reports)
	require.Equal(t, [2]uint64{30, 30}, progress.reports[len(progress.reports)-1])
}
