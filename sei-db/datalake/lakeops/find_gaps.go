package lakeops

import (
	"context"
	"errors"
	"fmt"
	"sync"

	"github.com/sei-protocol/sei-chain/sei-db/db_engine/cdkdatalake"
)

// KeyRun is a run of consecutive keys.
type KeyRun struct {
	// The run's lowest key.
	First uint64

	// The run's highest key.
	Last uint64
}

// GapReport is what FindStoreGaps found in one store.
type GapReport struct {
	// The name of the store checked.
	StoreName string

	// True if the store allows gaps between its keys, so gaps do not apply to it and it was not checked.
	GapsAllowed bool

	// False if no key of the store lay in the range checked.
	CheckedAny bool

	// The lowest key checked.
	CheckedFirst uint64

	// The highest key checked.
	CheckedLast uint64

	// The first runs of keys whose objects are missing, at most the number requested.
	Runs []KeyRun

	// The number of runs of keys whose objects are missing.
	RunCount uint64

	// The number of keys whose objects are missing.
	MissingCount uint64

	// The first key of the first run not in Runs. Meaningless unless RunCount exceeds len(Runs).
	FirstUnlistedRun uint64
}

// keyCheck is the outcome of checking that one key's object exists.
type keyCheck struct {
	// The key checked.
	key uint64

	// True if the key's object exists.
	exists bool

	// The check's failure, if any.
	err error
}

// FindStoreGaps checks, without downloading them, that the object of every key of the store named storeName in
// [from, to] exists in the bucket. A missing object is data loss.
func FindStoreGaps(
	ctx context.Context,
	config cdkdatalake.DataLakeConfig,
	storeName string,
	from uint64,
	to uint64,
	// The most runs of missing keys the report lists.
	maxRuns uint64,
	progress ProgressReporter,
) (report GapReport, err error) {
	report.StoreName = storeName
	lake, err := openExistingStore(ctx, config, storeName)
	if err != nil {
		return GapReport{}, err
	}
	defer func() { err = errors.Join(err, lake.Close()) }()
	if lake.GapsAllowed() {
		report.GapsAllowed = true
		return report, nil
	}
	first, nonEmpty := lake.GetFirstKey()
	highest, _ := lake.GetHighestKey()
	report.CheckedFirst = max(from, first)
	report.CheckedLast = min(to, highest)
	if !nonEmpty || report.CheckedFirst > report.CheckedLast {
		return report, nil
	}
	report.CheckedAny = true

	iterator, err := lake.Iterator(ctx, report.CheckedFirst, false, false)
	if err != nil {
		return GapReport{}, fmt.Errorf("iterate store %q: %w", storeName, err)
	}
	defer func() { err = errors.Join(err, iterator.Close()) }()
	total := report.CheckedLast - report.CheckedFirst + 1
	var checkedCount uint64
	var openRun KeyRun
	runIsOpen := false
	batch := make([]uint64, 0, config.ReaderCount)
	for done := false; !done; {
		batch = batch[:0]
		for len(batch) < config.ReaderCount {
			ok, err := iterator.Next(ctx)
			if err != nil {
				return GapReport{}, fmt.Errorf("iterate store %q: %w", storeName, err)
			}
			if !ok || iterator.Key() > report.CheckedLast {
				done = true
				break
			}
			batch = append(batch, iterator.Key())
		}
		for _, check := range checkKeys(ctx, lake, batch) {
			if check.err != nil {
				return GapReport{}, fmt.Errorf(
					"check key %d of store %q: %w", check.key, storeName, check.err)
			}
			switch {
			case !check.exists && runIsOpen:
				openRun.Last = check.key
			case !check.exists:
				openRun = KeyRun{First: check.key, Last: check.key}
				runIsOpen = true
			case runIsOpen:
				report.addRun(openRun, maxRuns)
				runIsOpen = false
			}
		}
		checkedCount += uint64(len(batch))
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

// checkKeys checks, concurrently, that each of keys has an object, and returns the outcomes in the order of keys.
func checkKeys(ctx context.Context, lake *cdkdatalake.ReadOnlyDataLake, keys []uint64) []keyCheck {
	checks := make([]keyCheck, len(keys))
	var group sync.WaitGroup
	for i, key := range keys {
		checks[i].key = key
		group.Add(1)
		go checkKey(ctx, lake, &checks[i], &group)
	}
	group.Wait()
	return checks
}

// checkKey checks that check.key has an object, records the outcome in check, and marks it done in group.
func checkKey(ctx context.Context, lake *cdkdatalake.ReadOnlyDataLake, check *keyCheck, group *sync.WaitGroup) {
	defer group.Done()
	check.exists, check.err = lake.Has(ctx, check.key)
}
