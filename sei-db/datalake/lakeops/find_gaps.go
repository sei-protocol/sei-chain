package lakeops

import (
	"context"
	"errors"
	"fmt"

	"github.com/sei-protocol/sei-chain/sei-db/db_engine/seqlake"
	"github.com/sei-protocol/sei-chain/sei-tendermint/libs/utils"
)

// GapReport is what FindStoreGaps found in one store.
type GapReport struct {
	// The keys checked, or None if no key of the store lay in the range asked for.
	Checked utils.Option[KeyRun]

	// The first runs of keys whose objects are missing, at most the number requested.
	Runs []KeyRun

	// The number of runs of keys whose objects are missing.
	RunCount uint64

	// The number of keys whose objects are missing.
	MissingCount uint64

	// The first key of the first run not in Runs. Meaningless unless RunCount exceeds len(Runs).
	FirstUnlistedRun uint64
}

// Checks, without downloading them, that the objects holding the keys of the store named storeName in the provided
// inclusive range exist in the bucket, one check per object. A missing object is data loss.
func FindStoreGaps(
	ctx context.Context,
	config seqlake.DataLakeConfig,
	storeName string,
	from uint64,
	to uint64,
	// The most runs of missing keys the report lists.
	maxRuns uint64,
	progress ProgressReporter,
) (report GapReport, err error) {
	lake, err := openExistingStore(ctx, config, storeName)
	if err != nil {
		return GapReport{}, err
	}
	defer func() { err = errors.Join(err, lake.Close()) }()
	history, _, err := seqlake.ReadBatchHistory(ctx, storeName, config)
	if err != nil {
		return GapReport{}, fmt.Errorf("read the batch history of store %q: %w", storeName, err)
	}
	first, nonEmpty := lake.GetFirstKey()
	highest, _ := lake.GetHighestKey()
	low := max(from, first)
	high := min(to, highest)
	if !nonEmpty || low > high {
		return report, nil
	}
	report.Checked = utils.Some(KeyRun{First: low, Last: high})

	total := high - low + 1
	var openRun KeyRun
	runIsOpen := false
	for next := low; next <= high; {
		batch, ok := history.BatchOf(next)
		if !ok {
			return GapReport{}, fmt.Errorf("no batch of store %q holds key %d", storeName, next)
		}
		// The part of the batch that lies in the range.
		span := KeyRun{First: next, Last: min(batch.Last, high)}
		exists, err := lake.Has(ctx, span.First)
		if err != nil {
			return GapReport{}, fmt.Errorf(
				"check keys %s of store %q: %w", keySpan(span.First, span.Last), storeName, err)
		}
		switch {
		case !exists && runIsOpen:
			openRun.Last = span.Last
		case !exists:
			openRun = span
			runIsOpen = true
		case runIsOpen:
			report.addRun(openRun, maxRuns)
			runIsOpen = false
		}
		next = span.Last + 1
		progress.ReportProgress(next-low, total)
	}
	if runIsOpen {
		report.addRun(openRun, maxRuns)
	}
	return report, nil
}

// addRun records a run of missing keys, listing it if fewer than maxRuns are listed.
func (r *GapReport) addRun(run KeyRun, maxRuns uint64) {
	r.RunCount++
	r.MissingCount += run.Last - run.First + 1
	if uint64(len(r.Runs)) < maxRuns {
		r.Runs = append(r.Runs, run)
	} else if r.RunCount == maxRuns+1 {
		r.FirstUnlistedRun = run.First
	}
}
