package lakeops

import (
	"context"
	"errors"
	"fmt"
	"os"
	"time"

	"github.com/sei-protocol/sei-chain/sei-db/common/threading"

	dbutils "github.com/sei-protocol/sei-chain/sei-db/common/utils"
	"github.com/sei-protocol/sei-chain/sei-db/datalake"
	"github.com/sei-protocol/sei-chain/sei-db/datalake/blocklake"
	"github.com/sei-protocol/sei-chain/sei-db/db_engine/cdkdatalake"
	"github.com/sei-protocol/sei-chain/sei-tendermint/autobahn/blockstore"
	"github.com/sei-protocol/sei-chain/sei-tendermint/libs/utils"
)

// localUploadPollInterval is how often UploadLocalStorage checks how far the upload has got.
const localUploadPollInterval = time.Second

// LocalUploadPlan is what UploadLocalStorage writes.
type LocalUploadPlan struct {
	// The path of the block DB read.
	BlockDBPath string

	// What is written to each store. Empty if the block DB holds nothing.
	Stores []LocalStoreUpload
}

// LocalStoreUpload is what UploadLocalStorage writes to one store.
type LocalStoreUpload struct {
	// The name of the store written.
	StoreName string

	// The highest key the data lake's store holds, or None while it holds none.
	DataLakeHighest utils.Option[uint64]

	// The lowest key the node holds.
	NodeFirst uint64

	// One above the highest key the node holds.
	NodeNext uint64

	// The first key uploaded. Nothing is uploaded unless it is below NodeNext.
	UploadFrom uint64
}

// UploadsAnything reports whether any key is uploaded to the store.
func (u LocalStoreUpload) UploadsAnything() bool {
	return u.UploadFrom < u.NodeNext
}

// UploadsAnything reports whether any key is uploaded.
func (p LocalUploadPlan) UploadsAnything() bool {
	for _, store := range p.Stores {
		if store.UploadsAnything() {
			return true
		}
	}
	return false
}

// PlanLocalStorageUpload returns what uploading what the node's databases under stateDir, its Autobahn persistent
// state dir, hold above the data lake's highest key writes. It is refused when the data lake ends below the first
// block the node holds, leaving a gap the node cannot fill. The node must be stopped.
func PlanLocalStorageUpload(
	ctx context.Context,
	config cdkdatalake.DataLakeConfig,
	stateDir string,
) (plan LocalUploadPlan, err error) {
	plan.BlockDBPath = dbutils.GetAutobahnBlockDBPath(stateDir)
	store, err := openLocalBlockDB(plan.BlockDBPath)
	if err != nil {
		return LocalUploadPlan{}, err
	}
	defer func() { err = errors.Join(err, store.Close()) }()
	status, ok := store.Status().Get()
	if !ok {
		return plan, nil
	}
	blocks, err := planLocalStoreUpload(ctx, config, blocklake.BlocksStoreName, uint64(store.FirstBlock()), uint64(status.NextBlock))
	if err != nil {
		return LocalUploadPlan{}, err
	}
	appQCs, err := planLocalStoreUpload(ctx, config, blocklake.AppQCsStoreName, uint64(store.First()), uint64(status.NextAppQC))
	if err != nil {
		return LocalUploadPlan{}, err
	}
	plan.Stores = []LocalStoreUpload{blocks, appQCs}
	return plan, nil
}

// planLocalStoreUpload returns what uploading the node's keys in [first, next) writes to the store named storeName.
func planLocalStoreUpload(
	ctx context.Context,
	config cdkdatalake.DataLakeConfig,
	storeName string,
	first uint64,
	next uint64,
) (LocalStoreUpload, error) {
	storeRange, err := ReadStoreRange(ctx, config, storeName)
	if err != nil {
		return LocalStoreUpload{}, err
	}
	upload := LocalStoreUpload{StoreName: storeName, NodeFirst: first, NodeNext: next, UploadFrom: first}
	keys, ok := storeRange.Keys.Get()
	if !ok {
		return upload, nil
	}
	if keys.Last+1 < first {
		return LocalStoreUpload{}, fmt.Errorf("the data lake's store %q ends at %d, but the node holds "+
			"nothing below %d, so %s would be missing from the data lake",
			storeName, keys.Last, first, keySpan(keys.Last+1, first-1))
	}
	upload.DataLakeHighest = utils.Some(keys.Last)
	upload.UploadFrom = keys.Last + 1
	return upload, nil
}

// UploadLocalStorage carries out plan: it finishes any interrupted rollback or prune of the data lake's stores, then
// uploads what the node's databases hold above the data lake's highest key, as the node does when it starts. The node
// must be stopped, and nothing else may write the stores meanwhile.
func UploadLocalStorage(
	ctx context.Context,
	config cdkdatalake.DataLakeConfig,
	plan LocalUploadPlan,
	progress ProgressReporter,
) (err error) {
	store, err := openLocalBlockDB(plan.BlockDBPath)
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, store.Close()) }()

	done := make(chan error, 1)
	go uploadMissing(ctx, config, store, done)
	ticker := time.NewTicker(localUploadPollInterval)
	defer ticker.Stop()
	for {
		select {
		case err := <-done:
			return err
		case <-ticker.C:
			reportLocalUploadProgress(ctx, config, plan, progress)
		}
	}
}

// reportLocalUploadProgress reports how many of the blocks plan uploads the data lake holds so far.
func reportLocalUploadProgress(
	ctx context.Context,
	config cdkdatalake.DataLakeConfig,
	plan LocalUploadPlan,
	progress ProgressReporter,
) {
	for _, upload := range plan.Stores {
		if upload.StoreName != blocklake.BlocksStoreName || !upload.UploadsAnything() {
			continue
		}
		storeRange, err := ReadStoreRange(ctx, config, upload.StoreName)
		if err != nil {
			// Progress is best effort; the upload itself reports failures.
			return
		}
		keys, ok := storeRange.Keys.Get()
		if !ok || keys.Last < upload.UploadFrom {
			return
		}
		progress.ReportProgress(keys.Last-upload.UploadFrom+1, upload.NodeNext-upload.UploadFrom)
	}
}

// uploadMissing uploads every block and AppQC store holds that the data lake lacks, and sends the outcome to done.
func uploadMissing(
	ctx context.Context,
	config cdkdatalake.DataLakeConfig,
	store *blockstore.Store,
	done chan<- error,
) {
	lake, err := blocklake.NewBlockDataLake(ctx, config, config, utils.None[threading.Pool]())
	if err != nil {
		done <- fmt.Errorf("open the block data lake: %w", err)
		return
	}
	if err := datalake.WriteMissingBlockRecords(ctx, lake, store); err != nil {
		done <- fmt.Errorf("upload: %w", errors.Join(err, lake.Close()))
		return
	}
	if err := lake.Close(); err != nil {
		done <- fmt.Errorf("close the data lake: %w", err)
		return
	}
	done <- nil
}

// openLocalBlockDB opens the node's block DB at path, which must exist. The caller closes it.
func openLocalBlockDB(path string) (*blockstore.Store, error) {
	if _, err := os.Stat(path); err != nil {
		return nil, fmt.Errorf("find the block DB at %s: %w", path, err)
	}
	blockConfig, err := blockstore.DefaultConfig(path)
	if err != nil {
		return nil, fmt.Errorf("build the block DB config: %w", err)
	}
	store, err := blockstore.New(blockConfig)
	if err != nil {
		return nil, fmt.Errorf("open the block DB at %s (is a node running on it?): %w", path, err)
	}
	return store, nil
}
