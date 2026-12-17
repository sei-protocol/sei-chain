package chstore

import (
	"context"
	"fmt"
	"time"

	"github.com/ClickHouse/ch-go"
	"github.com/ClickHouse/ch-go/proto"
	"golang.org/x/sync/errgroup"

	"github.com/sei-protocol/sei-chain/sei-db/db_engine/clickhouse"
	abevm "github.com/sei-protocol/sei-chain/sei-tendermint/autobahn/evm"
)

const (
	// writeTimeout bounds one attempt to write a batch.
	writeTimeout = time.Minute
	// writerConns is the number of data tables, which a write inserts at once.
	writerConns = 10
	// deduplicationWindow is the least non_replicated_deduplication_window a table the writer retries
	// into must keep, as migration 0001 sets it.
	deduplicationWindow = 1000
)

// writer writes batches to the archive. It is not safe for concurrent use.
type writer struct {
	cfg    clickhouse.Config
	client *clickhouse.Client
}

// newWriter returns a writer of the archive in cfg.
func newWriter(cfg clickhouse.Config) (*writer, error) {
	client, err := openClient(cfg)
	if err != nil {
		return nil, err
	}
	return &writer{cfg: cfg, client: client}, nil
}

// openClient returns a client of the archive in cfg, which connects when a statement needs it.
func openClient(cfg clickhouse.Config) (*clickhouse.Client, error) {
	return clickhouse.Open(cfg, clickhouse.Options{
		Name:     "sei-archive",
		MaxConns: writerConns,
		// ClickHouse answers an INSERT only once its parts are written, which can take longer than
		// ch-go's default 3s; each write attempt is bounded by its context instead.
		ReadTimeout: writeTimeout,
	})
}

// reconnect replaces the writer's connections with new ones. It must not run while a statement does.
func (w *writer) reconnect() error {
	client, err := openClient(w.cfg)
	if err != nil {
		return err
	}
	w.client.Close()
	w.client = client
	return nil
}

// close closes the writer's connections.
func (w *writer) close() {
	w.client.Close()
}

// interruptedBatch is a batch whose pending row has no committed row.
type interruptedBatch struct {
	first, last abevm.EvmHeight
	// at is the time its pending row records.
	at time.Time
}

// nextBlock returns the block the archive expects next, or 0 when archive_commits is empty. When the
// newest batch was interrupted before its commit, it returns that batch's first block and the batch.
func (w *writer) nextBlock(ctx context.Context) (abevm.EvmHeight, *interruptedBatch, error) {
	var (
		starts, ends proto.ColUInt64
		committed    proto.ColBool
		written      = new(proto.ColDateTime64).WithPrecision(proto.PrecisionMilli)
		found        bool
		newest       interruptedBatch
		isCommitted  bool
	)
	err := w.client.Do(ctx, ch.Query{
		// The newest batch's committed row sorts before its pending row, which has the same end_block.
		Body: "SELECT start_block, end_block, committed, written_at FROM " + tableCommits +
			" ORDER BY end_block DESC, committed DESC LIMIT 1",
		Result: proto.Results{
			{Name: "start_block", Data: &starts},
			{Name: "end_block", Data: &ends},
			{Name: "committed", Data: &committed},
			{Name: "written_at", Data: written},
		},
		OnResult: func(context.Context, proto.Block) error {
			if !found && ends.Rows() > 0 {
				found, isCommitted = true, committed[0]
				newest = interruptedBatch{first: abevm.EvmHeight(starts[0]), last: abevm.EvmHeight(ends[0]), at: written.Row(0)}
			}
			return nil
		},
	})
	if err != nil {
		return 0, nil, fmt.Errorf("read %s: %w", tableCommits, err)
	}
	if !found {
		return 0, nil, nil
	}
	if !isCommitted {
		return newest.first, &newest, nil
	}
	return newest.last + 1, nil, nil
}

// write inserts a pending row for b, then b's rows into every data table, then the committed row that
// marks its blocks complete; at is the time both rows record. A write that fails leaves b pending.
// Writing b again with the same at stores only the parts the failed write did not.
func (w *writer) write(ctx context.Context, b *batch, at time.Time) error {
	if err := w.insertCommit(ctx, b.first, b.last, false, at); err != nil {
		return fmt.Errorf("mark blocks %d-%d pending: %w", b.first, b.last, err)
	}
	// One table's failure does not cancel the others: ch-go does not interrupt a read blocked on
	// the server when its context is cancelled, and the tables' inserts are independent.
	var g errgroup.Group
	for _, t := range b.tables() {
		if t.input[0].Data.Rows() == 0 {
			continue
		}
		g.Go(func() error {
			if err := w.client.Insert(ctx, t.name, t.input); err != nil {
				return fmt.Errorf("insert %s blocks %d-%d: %w", t.name, b.first, b.last, err)
			}
			return nil
		})
	}
	if err := g.Wait(); err != nil {
		return err
	}
	if err := w.insertCommit(ctx, b.first, b.last, true, at); err != nil {
		return fmt.Errorf("commit blocks %d-%d: %w", b.first, b.last, err)
	}
	return nil
}

// checkDeduplication fails unless every table the writer retries into keeps a deduplication window of
// at least deduplicationWindow.
func (w *writer) checkDeduplication(ctx context.Context) error {
	var (
		names   proto.ColStr
		windows proto.ColUInt64
		kept    = map[string]uint64{}
	)
	err := w.client.Do(ctx, ch.Query{
		Body: `SELECT name, toUInt64OrZero(extract(engine_full, 'non_replicated_deduplication_window = (\\d+)'))
			AS dedup_window FROM system.tables WHERE database = currentDatabase()`,
		Result: proto.Results{{Name: "name", Data: &names}, {Name: "dedup_window", Data: &windows}},
		OnResult: func(context.Context, proto.Block) error {
			for i := range names.Rows() {
				kept[names.Row(i)] = windows[i]
			}
			return nil
		},
	})
	if err != nil {
		return fmt.Errorf("read the archive's deduplication windows: %w", err)
	}
	for _, table := range retriedTables() {
		if window := kept[table]; window < deduplicationWindow {
			return fmt.Errorf("table %s keeps a deduplication window of %d parts, so a retried write would store "+
				"rows twice; it needs ALTER TABLE %s MODIFY SETTING non_replicated_deduplication_window = %d",
				table, window, table, deduplicationWindow)
		}
	}
	return nil
}

// retriedTables returns the tables the writer retries inserts into.
func retriedTables() []string {
	tables := newBatch().tables()
	names := make([]string, 0, len(tables)+1)
	names = append(names, tableCommits)
	for _, t := range tables {
		names = append(names, t.name)
	}
	return names
}

// claimChain records chainID in the metadata of an empty archive, and refuses an archive whose metadata records
// another chain or none.
func (w *writer) claimChain(ctx context.Context, chainID abevm.ChainID) error {
	rows, recorded, commits, err := w.readMeta(ctx)
	if err == nil && rows == 0 && commits == 0 {
		// Read back, so that nodes recording at once both see both rows.
		if err = w.insertMeta(ctx, chainID); err == nil {
			rows, recorded, _, err = w.readMeta(ctx)
		}
	}
	switch {
	case err != nil:
		return err
	case rows == 0:
		return fmt.Errorf("the archive is not empty but records no chain in %s; once its chain is known, restore "+
			"it with INSERT INTO %s VALUES (<evm chain id>)", tableMeta, tableMeta)
	case rows != 1:
		return fmt.Errorf("%s holds %d rows, recorded by nodes that opened the empty archive at once; it must "+
			"hold one", tableMeta, rows)
	case recorded != chainID:
		return fmt.Errorf("the archive holds EVM chain %d, not %d; every chain needs its own database",
			recorded, chainID)
	}
	return nil
}

// readMeta returns how many rows archive_meta holds, the chain one of them records, and how many rows
// archive_commits holds.
func (w *writer) readMeta(ctx context.Context) (rows uint64, chainID abevm.ChainID, commits uint64, err error) {
	var n, id, c proto.ColUInt64
	err = w.client.Do(ctx, ch.Query{
		Body: "SELECT count() AS n, any(chain_id) AS id, assumeNotNull((SELECT count() FROM " + tableCommits +
			")) AS c FROM " + tableMeta,
		Result: proto.Results{{Name: "n", Data: &n}, {Name: "id", Data: &id}, {Name: "c", Data: &c}},
		OnResult: func(context.Context, proto.Block) error {
			if n.Rows() > 0 {
				rows, chainID, commits = n[0], abevm.ChainID(id[0]), c[0]
			}
			return nil
		},
	})
	if err != nil {
		return 0, 0, 0, fmt.Errorf("read %s: %w", tableMeta, err)
	}
	return rows, chainID, commits, nil
}

// insertMeta records the archive's metadata row, holding chainID.
func (w *writer) insertMeta(ctx context.Context, chainID abevm.ChainID) error {
	ctx, cancel := context.WithTimeout(ctx, writeTimeout)
	defer cancel()
	var id proto.ColUInt64
	id.Append(uint64(chainID))
	if err := w.client.Insert(ctx, tableMeta, proto.Input{{Name: "chain_id", Data: &id}}); err != nil {
		return fmt.Errorf("record the archive's chain %d: %w", chainID, err)
	}
	return nil
}

// recordStart records first as the start of an empty archive: a committed row that ends at the block before
// it.
func (w *writer) recordStart(ctx context.Context, first abevm.EvmHeight) error {
	ctx, cancel := context.WithTimeout(ctx, writeTimeout)
	defer cancel()
	if err := w.insertCommit(ctx, first, first-1, true, time.Now()); err != nil {
		return fmt.Errorf("record the archive's start at block %d: %w", first, err)
	}
	return nil
}

// insertCommit records blocks first through last in archive_commits, as committed or as pending, at at.
func (w *writer) insertCommit(ctx context.Context, first, last abevm.EvmHeight, committed bool, at time.Time) error {
	var start, end proto.ColUInt64
	var flag proto.ColBool
	written := new(proto.ColDateTime64).WithPrecision(proto.PrecisionMilli)
	start.Append(uint64(first))
	end.Append(uint64(last))
	flag.Append(committed)
	written.Append(at)
	row := proto.Input{
		{Name: "start_block", Data: &start},
		{Name: "end_block", Data: &end},
		{Name: "committed", Data: &flag},
		{Name: "written_at", Data: written},
	}
	return w.client.Insert(ctx, tableCommits, row)
}
