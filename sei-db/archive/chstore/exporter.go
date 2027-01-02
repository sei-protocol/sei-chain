package chstore

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"time"

	"github.com/ClickHouse/ch-go"
	"github.com/ClickHouse/ch-go/proto"
	"github.com/sei-protocol/seilog"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/metric"

	"github.com/sei-protocol/sei-chain/sei-db/archive"
	"github.com/sei-protocol/sei-chain/sei-db/db_engine/clickhouse"
)

var logger = seilog.NewLogger("db", "archive")

const (
	// A batch is written once it holds maxBatchBlocks blocks, maxBatchTxs transactions,
	// maxBatchRows rows in one table or maxBatchBytes of variable-length data, and otherwise every
	// flushInterval.
	maxBatchBlocks = 250
	maxBatchTxs    = 500_000
	maxBatchRows   = 1_000_000
	maxBatchBytes  = 256 << 20
	flushInterval  = time.Second
)

const (
	// The waits between attempts to write a batch double from retryDelayMin to retryDelayMax.
	retryDelayMin = 100 * time.Millisecond
	retryDelayMax = 10 * time.Second
	// closingAttempts is how many times a batch is tried once the exporter is closing.
	closingAttempts = 3
)

// MaxLag is the most blocks the archive's committed head trails the blocks it has been given: a batch being
// written and a full one waiting. A node's rollback window must cover it, since recovery rolls the node back
// to that head.
const MaxLag = 2 * maxBatchBlocks

// Exporter writes every block the executor produces to the archive, in order and in batches. It
// copies each block into the current batch as it arrives and writes filled batches in the
// background.
type Exporter struct {
	writer  *writer
	metrics *exporterMetrics
	// Two batches take turns: one fills while the other is written. full hands the filled one to
	// writeBatches, and free returns it written and reset.
	full      chan *batch
	free      chan *batch
	stop      chan struct{}
	done      chan struct{}
	closeOnce sync.Once
	// interrupted is the batch the archive's previous writer left interrupted before its commit, if any.
	interrupted *interruptedBatch

	// writeErr is the first batch given up on. Once it is set, no batch is written.
	writeErr atomic.Pointer[error]

	// latest is the newest block the archive has committed, or the block before its first when it holds
	// none.
	latest atomic.Uint64
	// onCommit, when not nil, is called with each value latest takes.
	onCommit func(block uint64)

	// pending guards the undo columns while blocks are appended or batches recycled.
	// Readers never take mu, which can be held waiting for a ClickHouse write.
	pending pendingUndo

	// mu guards the fields below, which ArchiveBlock shares with the periodic flush.
	mu  sync.Mutex
	cur *batch
	// next is the block the archive expects next.
	next uint64
	// resendTo is the last block of a batch interrupted before its commit, which the exporter writes
	// again from next to resendTo as one batch, or 0 once it has.
	resendTo uint64
	closed   bool
}

var _ archive.ArchivalStore = (*Exporter)(nil)

// StartExporter creates the archive tables when they are missing, checks that every table it retries
// writes into drops a repeated insert, and starts writing after the last block already archived. A batch
// interrupted before its commit is expected again, and written with the same blocks. An empty archive
// records first as its start before StartExporter returns. onCommit, when not nil, is called with the
// archive's newest committed block before StartExporter returns, and again after every commit.
func StartExporter(ctx context.Context, cfg clickhouse.Config, chainID, first uint64,
	onCommit func(block uint64)) (*Exporter, error) {
	return startExporter(ctx, cfg, chainID, first, onCommit, otel.Meter(meterName))
}

// startExporter is StartExporter recording the exporter's metrics in meter.
func startExporter(ctx context.Context, cfg clickhouse.Config, chainID, first uint64, onCommit func(block uint64),
	meter metric.Meter) (*Exporter, error) {
	if chainID == 0 {
		return nil, errors.New("an archive needs an EVM chain ID")
	}
	if first == 0 {
		return nil, errors.New("an archive cannot start at block 0")
	}
	if err := migrate(ctx, cfg); err != nil {
		return nil, err
	}
	w, err := newWriter(cfg)
	if err != nil {
		return nil, err
	}
	if err := w.checkDeduplication(ctx); err != nil {
		w.close()
		return nil, err
	}
	if err := w.claimChain(ctx, chainID); err != nil {
		w.close()
		return nil, err
	}
	next, interrupted, err := w.nextBlock(ctx)
	if err == nil && next == 0 {
		// Recorded before any block, so a restart that loses the first batch rolls the node back to first
		// rather than starting the archive after it.
		err = w.recordStart(ctx, first)
		next = first
	}
	if err != nil {
		w.close()
		return nil, err
	}
	e := &Exporter{
		writer:      w,
		metrics:     newExporterMetrics(meter),
		full:        make(chan *batch),
		free:        make(chan *batch, 1),
		stop:        make(chan struct{}),
		done:        make(chan struct{}),
		interrupted: interrupted,
		onCommit:    onCommit,
		cur:         newBatch(),
		pending:     pendingUndo{added: make(chan struct{})},
		next:        next,
	}
	if interrupted != nil {
		e.resendTo = interrupted.last
	}
	e.setLatest(next - 1)
	e.free <- newBatch()
	go e.writeBatches()
	go e.flushPeriodically()
	logger.Info("archive exporter started", "addr", cfg.Addr, "database", cfg.Database, "next_block", next,
		"interrupted_batch_to", e.resendTo)
	return e, nil
}

// ArchiveBlock copies block into the current batch, keeping no reference to it. It returns an error,
// without adding block, for a block other than the one it expects next, for one it cannot encode, once
// a batch has been given up on, and once the exporter is closed. When the block fills the batch, it
// waits for the previous batch to be written, which takes as long as ClickHouse takes to accept it.
func (e *Exporter) ArchiveBlock(_ context.Context, block *archive.ExecutedBlock) error {
	e.mu.Lock()
	defer e.mu.Unlock()
	number := block.Number
	if e.closed {
		return fmt.Errorf("archive exporter is closed; block %d not archived", number)
	}
	if err := e.writeFailure(); err != nil {
		return err
	}
	// Any other block would leave a gap or archive a block twice.
	if number != e.next {
		return fmt.Errorf("archive expects block %d, got block %d", e.next, number)
	}
	if err := e.pending.add(e.cur, block); err != nil {
		return fmt.Errorf("archive block %d: %w", number, err)
	}
	e.next = number + 1
	switch b := e.cur; {
	case e.resendTo != 0:
		// Written again with exactly its blocks, its parts repeat the ones it stored, which ClickHouse drops.
		if number == e.resendTo {
			e.resendTo = 0
			e.flush()
		}
	case b.blocks >= maxBatchBlocks || b.txs >= maxBatchTxs || b.bytes >= maxBatchBytes || b.maxRows() >= maxBatchRows:
		e.flush()
	}
	return nil
}

// LatestBlock returns the newest block the archive has committed, or the block before its first when it
// holds none.
func (e *Exporter) LatestBlock() uint64 {
	return e.latest.Load()
}

// Close writes the blocks the exporter holds, giving up on a batch after closingAttempts, and stops it,
// returning the batch it gave up on. It keeps the blocks of an interrupted batch it has not been given
// all of again, which the next exporter expects. It must be called after the last ArchiveBlock has
// returned.
func (e *Exporter) Close() error {
	e.closeOnce.Do(func() {
		close(e.stop)
		e.mu.Lock()
		e.closed = true
		if e.resendTo == 0 {
			e.flush()
		}
		e.mu.Unlock()
		close(e.full)
		<-e.done
		e.writer.close()
		e.metrics.close()
	})
	return e.writeFailure()
}

// flush hands the current batch to the writer, waiting while it writes the previous one, and records
// the wait. The caller holds mu.
func (e *Exporter) flush() {
	if e.cur.blocks == 0 {
		return
	}
	e.metrics.startWait()
	// Not cancellable: the blocks in cur are already accepted, and the writer hands a batch back once it
	// is written or given up on.
	e.full <- e.cur
	e.cur = <-e.free
	e.metrics.endWait()
}

// flushPeriodically hands the current batch to the writer every flushInterval, until Close. A
// writer still busy with the previous batch leaves the current one filling.
func (e *Exporter) flushPeriodically() {
	ticker := time.NewTicker(flushInterval)
	defer ticker.Stop()
	for {
		select {
		case <-ticker.C:
			e.mu.Lock()
			if !e.closed && e.cur.blocks > 0 && e.resendTo == 0 {
				select {
				case e.full <- e.cur:
					e.cur = <-e.free
				default:
				}
			}
			e.mu.Unlock()
		case <-e.stop:
			return
		}
	}
}

// writeBatches writes the batches it receives on full and hands them back on free, until full is
// closed. After it gives up on a batch, it drops the rest.
func (e *Exporter) writeBatches() {
	defer close(e.done)
	for b := range e.full {
		if e.writeFailure() != nil {
			logger.Error("archive batch dropped after an earlier one was given up on", "from", b.first, "to", b.last)
		} else if err := e.writeBatch(b); err != nil {
			logger.Error("archive batch given up on", "from", b.first, "to", b.last, "err", err)
			e.writeErr.Store(&err)
		}
		e.pending.release(b)
		b.reset()
		e.free <- b
	}
}

// writeBatch writes b, retrying until it succeeds. Once the exporter is closing, it gives up after
// closingAttempts; it gives up at once on an unrecoverable error.
func (e *Exporter) writeBatch(b *batch) error {
	// Every attempt records the same time, so that its rows in archive_commits repeat the earlier ones,
	// and a batch an earlier writer left interrupted records the time it did.
	at := time.Now()
	if i := e.interrupted; i != nil && i.first == b.first {
		at = i.at
	}
	for attempt := 1; ; attempt++ {
		err := e.attemptBatch(b, at, attempt)
		if err == nil {
			e.setLatest(b.last)
			if attempt > 1 {
				logger.Info("archive batch committed after a retry", "from", b.first, "to", b.last, "attempts", attempt)
			} else {
				logger.Debug("archive batch committed", "from", b.first, "to", b.last, "txs", b.txs)
			}
			return nil
		}
		e.metrics.writeFailures.Add(context.Background(), 1)
		if unrecoverable(err) {
			// Writing it again would fail again.
			return err
		}
		logger.Error("archive batch write failed; retrying", "from", b.first, "to", b.last, "attempt", attempt, "err", err)
		select {
		case <-time.After(retryDelay(attempt)):
		case <-e.stop:
			if attempt >= closingAttempts {
				return fmt.Errorf("blocks %d-%d not archived after %d attempts: %w", b.first, b.last, attempt, err)
			}
		}
	}
}

// attemptBatch makes attempt number attempt, bounded by writeTimeout, to write b, and records how long a
// successful write took. A retry first replaces the writer's connections.
func (e *Exporter) attemptBatch(b *batch, at time.Time, attempt int) error {
	if attempt > 1 {
		// The failure may have broken the idle connections too, as a ClickHouse restart does.
		if err := e.writer.reconnect(); err != nil {
			return err
		}
	}
	ctx, cancel := context.WithTimeout(context.Background(), writeTimeout)
	defer cancel()
	start := time.Now()
	if err := e.writer.write(ctx, b, at); err != nil {
		return err
	}
	e.metrics.writeDuration.Record(context.Background(), time.Since(start).Seconds())
	return nil
}

// setLatest records block as the newest block the archive has committed.
func (e *Exporter) setLatest(block uint64) {
	// onCommit goes first, so whatever it updates holds the block by the time LatestBlock reports it.
	if e.onCommit != nil {
		e.onCommit(block)
	}
	e.latest.Store(block)
	e.metrics.committedBlock.Record(context.Background(), int64(block)) //nolint:gosec // block numbers are far below 2^63
}

// unrecoverable reports whether err is a ClickHouse error that persists until the archive's schema, the
// server's settings or the user's access change.
func unrecoverable(err error) bool {
	return ch.IsErr(err, proto.ErrNoSuchColumnInTable, proto.ErrTypeMismatch, proto.ErrUnknownTable,
		proto.ErrUnknownDatabase, proto.ErrUnknownSetting, proto.ErrAccessDenied, proto.ErrAuthenticationFailed)
}

// retryDelay returns the wait after failed attempt number attempt: retryDelayMin, doubled for each
// earlier failed attempt, up to retryDelayMax.
func retryDelay(attempt int) time.Duration {
	return min(retryDelayMin<<min(attempt-1, 16), retryDelayMax)
}

// writeFailure returns the first batch given up on, or nil when there is none.
func (e *Exporter) writeFailure() error {
	if err := e.writeErr.Load(); err != nil {
		return *err
	}
	return nil
}
