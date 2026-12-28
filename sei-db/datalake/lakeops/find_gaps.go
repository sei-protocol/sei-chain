package lakeops

import (
	"context"
	"errors"
	"fmt"
	"sync"

	datalaketypes "github.com/sei-protocol/sei-chain/sei-db/datalake/types"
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

// keyCheck is the outcome of checking that the object holding a run of keys exists.
type keyCheck struct {
	// The keys checked, all held by one object.
	keys KeyRun

	// True if the object exists.
	exists bool

	// The check's failure, if any.
	err error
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
	var checkedCount uint64
	var openRun KeyRun
	runIsOpen := false
	spans := make([]KeyRun, 0, config.ReaderCount)
	for next := low; next <= high; {
		// The next runs of keys, each the part of one batch that lies in the range.
		spans = spans[:0]
		for len(spans) < config.ReaderCount && next <= high {
			batch, ok := history.BatchOf(next)
			if !ok {
				return GapReport{}, fmt.Errorf("no batch of store %q holds key %d", storeName, next)
			}
			span := KeyRun{First: next, Last: min(batch.Last, high)}
			spans = append(spans, span)
			next = span.Last + 1
		}
		for _, check := range checkKeys(ctx, lake, spans) {
			if check.err != nil {
				span := keySpan(check.keys.First, check.keys.Last)
				return GapReport{}, fmt.Errorf(
					"check keys %s of store %q: %w", span, storeName, check.err)
			}
			switch {
			case !check.exists && runIsOpen:
				openRun.Last = check.keys.Last
			case !check.exists:
				openRun = check.keys
				runIsOpen = true
			case runIsOpen:
				report.addRun(openRun, maxRuns)
				runIsOpen = false
			}
			checkedCount += check.keys.Last - check.keys.First + 1
		}
		progress.ReportProgress(checkedCount, total)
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

// checkKeys checks, concurrently, that the object holding each of spans exists, and returns the outcomes in the order
// of spans.
func checkKeys(ctx context.Context, lake datalaketypes.DataLakeReader, spans []KeyRun) []keyCheck {
	checks := make([]keyCheck, len(spans))
	var group sync.WaitGroup
	for i, span := range spans {
		checks[i].keys = span
		group.Add(1)
		go checkKey(ctx, lake, &checks[i], &group)
	}
	group.Wait()
	return checks
}

// checkKey checks that the object holding check.keys exists, records the outcome in check, and marks it done in group.
func checkKey(ctx context.Context, lake datalaketypes.DataLakeReader, check *keyCheck, group *sync.WaitGroup) {
	defer group.Done()
	check.exists, check.err = lake.Has(ctx, check.keys.First)
}
