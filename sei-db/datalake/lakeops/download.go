package lakeops

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"

	"github.com/sei-protocol/sei-chain/sei-db/db_engine/cdkdatalake"
)

// DownloadResult counts what DownloadStoreObjects did in one store.
type DownloadResult struct {
	// The name of the store downloaded from.
	StoreName string

	// The number of objects written to files.
	Downloaded uint64

	// The number of objects skipped because their file already existed.
	Skipped uint64
}

// DownloadStoreObjects writes the object of each key of the store named storeName in [from, to], byte for byte, to
// outDir/<storeName>/<key>, with the key in plain decimal. A file that already exists is skipped, so calling it again
// after an interruption resumes it. A file appears under its final name only once it is complete.
func DownloadStoreObjects(
	ctx context.Context,
	config cdkdatalake.DataLakeConfig,
	storeName string,
	outDir string,
	from uint64,
	to uint64,
	progress ProgressReporter,
) (result DownloadResult, err error) {
	result.StoreName = storeName
	lake, err := openExistingStore(ctx, config, storeName)
	if err != nil {
		return DownloadResult{}, err
	}
	defer func() { err = errors.Join(err, lake.Close()) }()
	first, nonEmpty := lake.GetFirstKey()
	highest, _ := lake.GetHighestKey()
	low := max(from, first)
	high := min(to, highest)
	if !nonEmpty || low > high {
		return result, nil
	}

	dir := filepath.Join(outDir, storeName)
	if err := os.MkdirAll(dir, 0o750); err != nil {
		return DownloadResult{}, fmt.Errorf("create %s: %w", dir, err)
	}
	existing, err := keyFiles(dir)
	if err != nil {
		return DownloadResult{}, err
	}
	start := low
	if !lake.GapsAllowed() {
		// Every key in the range is a key of the store. A run that stopped leaves a downloaded prefix of the
		// range, so start after it rather than fetching it again.
		for start < high && existing[start] {
			start++
		}
		result.Skipped = start - low
	}

	iterator, err := lake.Iterator(ctx, start, true, false)
	if err != nil {
		return DownloadResult{}, fmt.Errorf("iterate store %q: %w", storeName, err)
	}
	defer func() { err = errors.Join(err, iterator.Close()) }()
	total := high - low + 1
	for {
		ok, err := iterator.Next(ctx)
		if err != nil {
			return DownloadResult{}, fmt.Errorf("iterate store %q: %w", storeName, err)
		}
		if !ok || iterator.Key() > high {
			return result, nil
		}
		key := iterator.Key()
		if existing[key] {
			result.Skipped++
			continue
		}
		value, err := iterator.Value(ctx)
		if err != nil {
			return DownloadResult{}, fmt.Errorf("read key %d of store %q: %w", key, storeName, err)
		}
		name := filepath.Join(dir, strconv.FormatUint(key, 10))
		if err := os.WriteFile(name+".tmp", value, 0o600); err != nil {
			return DownloadResult{}, fmt.Errorf("write %s: %w", name, err)
		}
		if err := os.Rename(name+".tmp", name); err != nil {
			return DownloadResult{}, fmt.Errorf("write %s: %w", name, err)
		}
		result.Downloaded++
		progress.ReportProgress(result.Downloaded+result.Skipped, total)
	}
}

// keyFiles returns the keys of the files in dir named by a key, as DownloadStoreObjects names them.
func keyFiles(dir string) (map[uint64]bool, error) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil, fmt.Errorf("read %s: %w", dir, err)
	}
	keys := make(map[uint64]bool, len(entries))
	for _, entry := range entries {
		if key, ok := parseKeyFileName(entry.Name()); ok && entry.Type().IsRegular() {
			keys[key] = true
		}
	}
	return keys, nil
}

// parseKeyFileName returns the key a file named name holds, as DownloadStoreObjects names them: the key in plain
// decimal.
func parseKeyFileName(name string) (
	key uint64,
	// False if name is not a key in plain decimal.
	ok bool,
) {
	key, err := strconv.ParseUint(name, 10, 64)
	if err != nil || strconv.FormatUint(key, 10) != name {
		return 0, false
	}
	return key, true
}
