package lakeops

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"

	"github.com/sei-protocol/sei-chain/sei-db/common/threading"

	"github.com/sei-protocol/sei-chain/sei-db/db_engine/cdkdatalake"
	"github.com/sei-protocol/sei-chain/sei-tendermint/libs/utils"
)

// UploadPlan is what UploadStore writes to one store.
type UploadPlan struct {
	// The name of the store written.
	StoreName string

	// The directory holding the store's files.
	Dir string

	// Whether the store allows gaps between its keys.
	GapsAllowed bool

	// The keys to upload, ascending.
	Keys []uint64

	// The number of keys in the directory skipped because the store already holds them.
	Skipped uint64
}

// PlanStoreUpload returns what uploading the files in inDir/<storeName>, as DownloadStoreObjects writes them, with
// keys in [from, to] writes to the store named storeName. A store only grows upward: keys it already holds are
// skipped, and the plan is refused if it would add a key below the store's highest, or leave a gap in a store that
// does not allow them.
func PlanStoreUpload(
	ctx context.Context,
	config cdkdatalake.DataLakeConfig,
	storeName string,
	inDir string,
	from uint64,
	to uint64,
	// Whether the store allows gaps between its keys. An existing store's setting must match. None takes an
	// existing store's setting, and creates a new store without gaps.
	gapsAllowed utils.Option[bool],
) (plan UploadPlan, err error) {
	plan = UploadPlan{
		StoreName:   storeName,
		Dir:         filepath.Join(inDir, storeName),
		GapsAllowed: gapsAllowed.Or(false),
	}
	keys, err := uploadableKeys(plan.Dir, from, to)
	if err != nil {
		return UploadPlan{}, err
	}

	destination, found, err := cdkdatalake.OpenReadOnlyDataLake(
		ctx, storeName, config, utils.None[threading.Pool]())
	if err != nil {
		return UploadPlan{}, fmt.Errorf("open store %q: %w", storeName, err)
	}
	if !found {
		plan.Keys = keys
		return plan, requireNoGaps(plan, keys, false, 0)
	}
	defer func() { err = errors.Join(err, destination.Close()) }()
	if given, ok := gapsAllowed.Get(); ok && destination.GapsAllowed() != given {
		return UploadPlan{}, fmt.Errorf("store %q exists, and its setting for allowing gaps is %t, not %t",
			storeName, destination.GapsAllowed(), given)
	}
	plan.GapsAllowed = destination.GapsAllowed()
	first, nonEmpty := destination.GetFirstKey()
	highest, _ := destination.GetHighestKey()
	if !nonEmpty {
		plan.Keys = keys
		return plan, requireNoGaps(plan, keys, false, 0)
	}
	for _, key := range keys {
		switch {
		case key > highest:
			plan.Keys = append(plan.Keys, key)
		case !plan.GapsAllowed && key < first:
			return UploadPlan{}, fmt.Errorf(
				"key %d is below the first key %d of store %q, and a store only grows upward",
				key, first, storeName)
		case !plan.GapsAllowed:
			plan.Skipped++
		default:
			held, err := destination.Has(ctx, key)
			if err != nil {
				return UploadPlan{}, fmt.Errorf("check key %d of store %q: %w", key, storeName, err)
			}
			if !held {
				return UploadPlan{}, fmt.Errorf(
					"key %d is below the highest key %d of store %q, and a store only grows upward",
					key, highest, storeName)
			}
			plan.Skipped++
		}
	}
	return plan, requireNoGaps(plan, plan.Keys, true, highest)
}

// uploadableKeys returns the keys in [from, to] of the files in dir, ascending. Files ending in .tmp are left out, and
// any other file not named by a key is refused.
func uploadableKeys(dir string, from uint64, to uint64) ([]uint64, error) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil, fmt.Errorf("read %s: %w", dir, err)
	}
	var keys []uint64
	for _, entry := range entries {
		if strings.HasSuffix(entry.Name(), ".tmp") {
			continue
		}
		key, ok := parseKeyFileName(entry.Name())
		if !ok || !entry.Type().IsRegular() {
			return nil, fmt.Errorf("%s is not a file named by a key", filepath.Join(dir, entry.Name()))
		}
		if key >= from && key <= to {
			keys = append(keys, key)
		}
	}
	slices.Sort(keys)
	return keys, nil
}

// requireNoGaps returns an error if plan is for a store without gaps and keys would leave one: if they are not
// consecutive, or, when the store holds keys, if the first does not follow the store's highest.
func requireNoGaps(
	plan UploadPlan,
	keys []uint64,
	// True if the store holds keys.
	nonEmpty bool,
	// The store's highest key. Meaningless unless nonEmpty is true.
	highest uint64,
) error {
	if plan.GapsAllowed || len(keys) == 0 {
		return nil
	}
	if nonEmpty && keys[0] != highest+1 {
		return fmt.Errorf("store %q ends at key %d, so uploading key %d next would leave a gap",
			plan.StoreName, highest, keys[0])
	}
	for i := 1; i < len(keys); i++ {
		if keys[i] != keys[i-1]+1 {
			return fmt.Errorf(
				"%s holds keys %d and %d but nothing between them, which would leave a gap in store %q",
				plan.Dir, keys[i-1], keys[i], plan.StoreName)
		}
	}
	return nil
}

// UploadStore finishes any interrupted rollback or prune of plan's store, then writes the keys of plan to it, through
// the store's own writer, which keeps the store's metadata. Nothing else may write the store meanwhile.
func UploadStore(
	ctx context.Context,
	config cdkdatalake.DataLakeConfig,
	plan UploadPlan,
	progress ProgressReporter,
) (err error) {
	lake, err := cdkdatalake.NewCDKDataLake(
		ctx, plan.StoreName, plan.GapsAllowed, config, utils.None[threading.Pool]())
	if err != nil {
		return fmt.Errorf("open store %q for writing: %w", plan.StoreName, err)
	}
	defer func() {
		if closeErr := lake.Close(); closeErr != nil {
			err = errors.Join(err, fmt.Errorf("close store %q: %w", plan.StoreName, closeErr))
		}
	}()
	for i, key := range plan.Keys {
		path := filepath.Join(plan.Dir, strconv.FormatUint(key, 10))
		value, err := os.ReadFile(path) //nolint:gosec // the caller named the directory.
		if err != nil {
			return fmt.Errorf("read the file of key %d: %w", key, err)
		}
		if err := lake.Put(ctx, key, value); err != nil {
			return fmt.Errorf("upload key %d to store %q: %w", key, plan.StoreName, err)
		}
		progress.ReportProgress(uint64(i+1), uint64(len(plan.Keys)))
	}
	return nil
}
