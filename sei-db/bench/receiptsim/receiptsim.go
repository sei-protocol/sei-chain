package receiptsim

import (
	"context"
	"errors"
	"fmt"
	"time"

	"golang.org/x/sync/errgroup"

	crand "github.com/sei-protocol/sei-chain/sei-db/common/rand"
	receiptdb "github.com/sei-protocol/sei-chain/sei-db/receipt_db"
	"github.com/sei-protocol/sei-chain/sei-db/receipt_db/littidx"
)

// Receiptsim is a benchmark of giga's receipt store: one writer appends blocks of synthetic receipts while clients
// read them back, each client issuing one kind of receipt store read.
type Receiptsim struct {
	// The benchmark's configuration.
	config *ReceiptsimConfig

	// The store under test.
	store receiptdb.GigaReceiptStore

	// Runs the writer and the clients, and ends them all when one fails.
	group *errgroup.Group

	// Stops the writer and the clients.
	cancel context.CancelFunc

	// Prints the figures.
	reporter *consoleReporter

	// Closed once the writer and clients have stopped and the store is closed.
	done chan struct{}

	// What the run measured. Set before done is closed, and read only after.
	summary RunSummary

	// The errors that stopped the run, or nil. Set before done is closed, and read only after.
	failure error
}

// NewReceiptsim opens the receipt store in config.DataDir, writes the setup blocks, and starts the writer and the
// clients. It replaces config.DataDir with its absolute path. The benchmark runs until ctx ends, the store fails, or
// config.MaxRuntimeSeconds pass.
func NewReceiptsim(ctx context.Context, config *ReceiptsimConfig, metrics *ReceiptsimMetrics) (*Receiptsim, error) {
	if err := config.Validate(); err != nil {
		return nil, fmt.Errorf("invalid config: %w", err)
	}
	if err := prepareDataDir(config); err != nil {
		return nil, fmt.Errorf("prepare the data directory: %w", err)
	}
	fmt.Printf("Opening the receipt store in %s.\n", config.DataDir)
	// Giga opens the store with no legacy receipt store to fall back to, and so does the benchmark.
	store, err := littidx.NewReceiptStore(config.ReceiptStoreConfig())
	if err != nil {
		return nil, fmt.Errorf("open the receipt store: %w", err)
	}
	fmt.Printf("The store's head is block %d.\n", store.LatestVersion())

	ctx, cancel := context.WithCancel(ctx)
	group, groupCtx := errgroup.WithContext(ctx)
	rand := crand.NewCannedRandom(config.CannedRandomSize, config.Seed)
	writer, err := newBlockWriter(groupCtx, group, config, store, rand.Clone(true), metrics)
	if err != nil {
		cancel()
		return nil, errors.Join(err, closeStore(store))
	}

	var stats [queryKindCount]*queryStats
	for kind := range stats {
		stats[kind] = newQueryStats(queryKind(kind), metrics)
	}
	// Built before the clients start, so the summary counts every query they issue.
	reporter := newConsoleReporter(config, store, writer, stats)
	startClients(groupCtx, group, config, store, rand, stats)

	s := &Receiptsim{
		config:   config,
		store:    store,
		group:    group,
		cancel:   cancel,
		reporter: reporter,
		done:     make(chan struct{}),
	}
	go s.run(groupCtx)
	return s, nil
}

// Wait waits for the benchmark to stop and the store to close, and returns what it measured and the errors that
// stopped it, or nil.
func (s *Receiptsim) Wait() (RunSummary, error) {
	<-s.done
	return s.summary, s.failure
}

// startClients starts every client config asks for, each kind with its own stats.
func startClients(
	ctx context.Context,
	group *errgroup.Group,
	config *ReceiptsimConfig,
	store receiptdb.GigaReceiptStore,
	// The source each GetReceipt() client clones its own from.
	rand *crand.CannedRandom,
	stats [queryKindCount]*queryStats,
) {
	for _, kind := range []queryKind{queryBlockReceipts, queryLogs, queryBlockTxHashes} {
		for range config.clientCount(kind) {
			newBlockChaser(
				ctx, group, kind, store, config.TransactionsPerBlock, config.SkipToHead, stats[kind])
		}
	}
	for range config.TransactionReceiptClients {
		newTransactionReceiptClient(ctx, group, config, store, rand.Clone(true), stats[queryTransactionReceipt])
	}
	fmt.Printf("Started %d GetBlockReceipts(), %d FilterLogs(), %d GetReceipt() and %d GetBlockHeaderWithTxHashes() "+
		"clients.\n", config.BlockReceiptsClients, config.LogsClients, config.TransactionReceiptClients,
		config.BlockTxHashesClients)
}

// run prints reports until the benchmark stops, then stops the writer and clients, prints the summary, closes the
// store and applies CleanDataOnExit.
func (s *Receiptsim) run(ctx context.Context) {
	defer close(s.done)
	s.waitForStop(ctx)
	s.cancel()
	s.failure = s.group.Wait()
	// The summary reports the store's head, which trails the writer until the store applies its queued writes.
	if err := s.store.Flush(); err != nil {
		s.failure = errors.Join(s.failure, fmt.Errorf("flush the receipt store: %w", err))
	}
	s.summary = s.reporter.ReportSummary()
	s.failure = errors.Join(s.failure, closeStore(s.store))
	if s.config.CleanDataOnExit {
		fmt.Printf("CleanDataOnExit is enabled.\n")
		if err := cleanDataDir(s.config.DataDir); err != nil {
			s.failure = errors.Join(s.failure, fmt.Errorf("clean on exit: %w", err))
		}
	}
}

// waitForStop prints a report every console interval until ctx ends or config.MaxRuntimeSeconds pass.
func (s *Receiptsim) waitForStop(ctx context.Context) {
	var reports <-chan time.Time
	if s.config.ConsoleUpdateIntervalSeconds > 0 {
		ticker := time.NewTicker(time.Duration(s.config.ConsoleUpdateIntervalSeconds) * time.Second)
		defer ticker.Stop()
		reports = ticker.C
	}
	var deadline <-chan time.Time
	if s.config.MaxRuntimeSeconds > 0 {
		deadline = time.After(time.Duration(s.config.MaxRuntimeSeconds) * time.Second)
	}
	for {
		select {
		case <-reports:
			s.reporter.ReportInterval()
		case <-deadline:
			fmt.Printf("Ran for %d seconds.\n", s.config.MaxRuntimeSeconds)
			return
		case <-ctx.Done():
			return
		}
	}
}

// closeStore closes store, which applies every write it queued.
func closeStore(store receiptdb.GigaReceiptStore) error {
	if err := store.Close(); err != nil {
		return fmt.Errorf("close the receipt store: %w", err)
	}
	return nil
}
