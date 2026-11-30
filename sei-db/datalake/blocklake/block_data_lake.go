// Package blocklake writes the records of the Autobahn block store to a data lake.
package blocklake

import (
	"context"
	"errors"
	"fmt"
	"sync"

	"github.com/sei-protocol/seilog"

	datalaketypes "github.com/sei-protocol/sei-chain/sei-db/datalake/types"
	"github.com/sei-protocol/sei-chain/sei-db/db_engine/cdkdatalake"
	"github.com/sei-protocol/sei-chain/sei-tendermint/autobahn/blockstore"
	"github.com/sei-protocol/sei-chain/sei-tendermint/autobahn/types"
)

var logger = seilog.NewLogger("db", "datalake", "blocklake")

// The names of the data lake stores, in the bucket, of the blocks and of the AppQCs.
const (
	blocksStoreName = "blocks"
	appQCsStoreName = "app_qcs"
)

var _ blockstore.RecordSink = (*BlockDataLake)(nil)

// BlockDataLake writes each block and AppQC record to a data lake as the block store writes it, in a store each keyed
// by road height, as the same bytes. Records the block store wrote while it was not running are read back from the
// block store. Writing runs in the background, and the block store's writes wait while it falls behind.
type BlockDataLake struct {
	// blocks writes the block records.
	blocks *stream

	// appQCs writes the AppQC records.
	appQCs *stream

	// cancel stops the writing.
	cancel context.CancelFunc

	// running tracks the stream goroutines.
	running sync.WaitGroup
}

// New opens the stores of the blocks and of the AppQCs in the bucket config names, and starts writing to them the
// records store writes. Each store resumes at the road after its highest key; an empty one starts at the lowest road
// the block store retains.
func New(ctx context.Context, config cdkdatalake.DataLakeConfig, store *blockstore.Store) (*BlockDataLake, error) {
	blocks, err := cdkdatalake.NewCDKDataLake(ctx, blocksStoreName, false, config)
	if err != nil {
		return nil, fmt.Errorf("open store %q: %w", blocksStoreName, err)
	}
	appQCs, err := cdkdatalake.NewCDKDataLake(ctx, appQCsStoreName, false, config)
	if err != nil {
		err = fmt.Errorf("open store %q: %w", appQCsStoreName, err)
		return nil, errors.Join(err, closeStore(blocksStoreName, blocks))
	}
	runCtx, cancel := context.WithCancel(context.Background())
	lake := &BlockDataLake{
		blocks: newStream("block", blocks, store, store.ReadBlockRecord),
		appQCs: newStream("AppQC", appQCs, store, store.ReadAppQCRecord),
		cancel: cancel,
	}
	for _, s := range []*stream{lake.blocks, lake.appQCs} {
		lake.running.Go(func() { s.run(runCtx) })
	}
	store.SetRecordSink(lake)
	return lake, nil
}

// WriteBlock queues record, the bytes of the block of road, to be written to the blocks store, waiting while the queue
// is full.
func (l *BlockDataLake) WriteBlock(road types.RoadHeight, record []byte) {
	l.blocks.receive(road, record)
}

// WriteAppQC queues record, the bytes of the AppQC of road, to be written to the AppQCs store, waiting while the queue
// is full.
func (l *BlockDataLake) WriteAppQC(road types.RoadHeight, record []byte) {
	l.appQCs.receive(road, record)
}

// Close stops writing, then makes every accepted write crash durable and closes the stores.
func (l *BlockDataLake) Close() error {
	l.cancel()
	l.running.Wait()
	return errors.Join(
		closeStore(blocksStoreName, l.blocks.lake),
		closeStore(appQCsStoreName, l.appQCs.lake),
	)
}

// closeStore closes the data lake store named name.
func closeStore(name string, lake datalaketypes.DataLake) error {
	if err := lake.Close(); err != nil {
		return fmt.Errorf("close store %q: %w", name, err)
	}
	return nil
}
