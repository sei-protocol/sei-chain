package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/signal"
	"sync/atomic"
	"syscall"
	"time"

	abevm "github.com/sei-protocol/sei-chain/sei-tendermint/autobahn/evm"

	ethtypes "github.com/ethereum/go-ethereum/core/types"
	"github.com/sei-protocol/sei-chain/giga/evmonly"
	"github.com/sei-protocol/sei-chain/giga/evmonly/cmd/evmonly-loadtest/scenarios"
	"github.com/sei-protocol/sei-chain/sei-db/bootstrap"
	seidbmetrics "github.com/sei-protocol/sei-chain/sei-db/common/metrics"
	seidbconfig "github.com/sei-protocol/sei-chain/sei-db/config"
	"golang.org/x/sync/errgroup"
)

func run(cfg config) (err error) {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	state := newGeneratedState()
	workload, err := newWorkload(cfg, state)
	if err != nil {
		return err
	}
	// The storage stack this load test drives records its phase timers on the global OTel meter, so
	// the registry serving /metrics has to be the one an OTel exporter writes into. A bare registry
	// collects this command's own counters and silently drops everything giga, FlatKV and the view
	// cache publish, which is where a slow block is diagnosed.
	registry, shutdownMetrics, err := seidbmetrics.SetupOtelPrometheus()
	if err != nil {
		return fmt.Errorf("set up metrics: %w", err)
	}
	defer func() {
		shutdownCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		defer cancel()
		if shutdownErr := shutdownMetrics(shutdownCtx); shutdownErr != nil && err == nil {
			err = fmt.Errorf("flush metrics: %w", shutdownErr)
		}
	}()
	metrics := newLoadMetrics(registry)
	sinks, err := newResultSinks(cfg, metrics)
	if err != nil {
		return err
	}
	defer func() {
		closeStartedAt := time.Now()
		if closeErr := sinks.Close(); closeErr != nil {
			if err != nil {
				fmt.Fprintf(os.Stderr, "evmonly-loadtest: result sink close: %v\n", closeErr)
				return
			}
			err = closeErr
		}
		if cfg.resultSink == resultSinkFile {
			printResultSinkReport(time.Since(closeStartedAt), metrics.snapshot())
		}
	}()
	stopSinkSignalCleanup := cleanupSinksOnContextCancel(ctx, sinks)
	defer stopSinkSignalCleanup()

	var server *metricsServer
	if cfg.metricsAddr != "" {
		var err error
		server, err = startMetricsServer(cfg.metricsAddr, registry)
		if err != nil {
			return err
		}
		defer func() {
			if err := server.stop(3 * time.Second); err != nil {
				fmt.Fprintf(os.Stderr, "evmonly-loadtest: metrics server shutdown: %v\n", err)
			}
		}()
		fmt.Printf("metrics listening on http://%s/metrics\n", cfg.metricsAddr)
	}

	return runPrebuilt(ctx, cfg, state, workload, sinks, metrics)
}

func cleanupSinksOnContextCancel(ctx context.Context, sinks *resultSinks) func() {
	cleanupCtx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		select {
		case <-ctx.Done():
			if err := sinks.Cleanup(); err != nil {
				fmt.Fprintf(os.Stderr, "evmonly-loadtest: result sink cleanup: %v\n", err)
			}
		case <-cleanupCtx.Done():
		}
	}()
	return func() {
		select {
		case <-ctx.Done():
		default:
			cancel()
		}
		<-done
	}
}

type blockWorkload = scenarios.Workload

func newWorkload(cfg config, state *generatedState) (blockWorkload, error) {
	return scenarios.NewWorkload(cfg.workload, scenarioConfig(cfg), state)
}

func runPrebuilt(ctx context.Context, cfg config, state *generatedState, workload blockWorkload, sinks *resultSinks, metrics *loadMetrics) (err error) {
	// Every sender has to be in state before genesis is committed below: the pool's up front, and a
	// prebuilt run's as its blocks are built.
	prebuildStartedAt := time.Now()
	if cfg.accounts > 0 {
		if err := seedAccountPool(ctx, cfg, workload); err != nil {
			return err
		}
	}
	var prebuilt []blockEnvelope
	if cfg.blocks > 0 {
		prebuilt, err = prebuildBlockRequests(ctx, cfg, workload)
		if err != nil {
			return err
		}
	}
	state.Freeze()
	prebuildElapsed := time.Since(prebuildStartedAt)
	if cfg.blocks > 0 {
		printPrebuildReport(prebuildElapsed, prebuilt, cfg.txsPerBlock)
	} else {
		fmt.Printf("account pool seeded elapsed=%s accounts=%d (building blocks as the run goes)\n",
			prebuildElapsed.Round(time.Millisecond), cfg.accounts)
	}

	storageDirectory, cleanupStorage, err := openStorageDirectory(cfg.storageDir)
	if err != nil {
		return err
	}
	defer func() {
		err = errors.Join(err, cleanupStorage())
	}()
	fmt.Printf("storage directory: %s\n", storageDirectory)
	storageConfig, err := seidbconfig.AutobahnStorageConfig(storageDirectory)
	if err != nil {
		return fmt.Errorf("configure storage manager: %w", err)
	}
	storageConfig.AppHashBuilderConfig.ChainID = abevm.ChainID(cfg.chainID.Uint64())
	storage, err := bootstrap.NewGigaStorageManager(ctx, storageConfig)
	if err != nil {
		return fmt.Errorf("open storage manager: %w", err)
	}
	defer func() {
		err = errors.Join(err, storage.Close())
	}()
	genesisChanges := state.changeSet()
	genesisHash := scenarios.BlockContext(scenarioConfig(cfg), 1).BlockHash
	if err := storage.AppHashBuilder().ReportBlockHash(ctx, 1, genesisHash); err != nil {
		return fmt.Errorf("report the block hash of block 1: %w", err)
	}
	if err := storage.StateDB().CommitStateChanges(1, &genesisChanges); err != nil {
		return fmt.Errorf("commit generated genesis state: %w", err)
	}
	// Genesis is committed without executing a block, so it has no transactions and its receipts are an empty
	// list.
	if err := storage.ReceiptHasher().Submit(ctx, 1, nil); err != nil {
		return fmt.Errorf("submit generated genesis receipts: %w", err)
	}

	profiles, err := startProfiles(cfg)
	if err != nil {
		return err
	}

	blocks := make(chan blockEnvelope, cfg.queueSize)
	preparedBlocks := make(chan preparedBlockEnvelope, cfg.queueSize)
	reportCtx, stopReporter := context.WithCancel(ctx)
	reportDone := make(chan struct{})
	go func() {
		defer close(reportDone)
		reportLoop(reportCtx, cfg.reportInterval, metrics, preparedBlocks)
	}()

	startedAt := time.Now()
	group, groupCtx := errgroup.WithContext(ctx)
	executor := evmonly.NewExecutor(
		executorConfig(cfg),
		evmonly.WithStorageManager(storage),
		evmonly.WithResultSink(sinks),
	)
	defer executor.Close()
	metrics.recordResultPoolStats(executor.ResultPoolStats())
	group.Go(func() error {
		defer close(blocks)
		if cfg.blocks == 0 {
			return streamBlocks(groupCtx, cfg, workload, blocks, metrics)
		}
		return feedPrebuiltBlocks(groupCtx, prebuilt, blocks, metrics)
	})
	group.Go(func() error {
		defer close(preparedBlocks)
		return prepareBlocks(groupCtx, cfg, executor, blocks, preparedBlocks, metrics)
	})
	for workerID := 0; workerID < cfg.workers; workerID++ {
		workerID := workerID
		group.Go(func() error {
			return executeBlocks(groupCtx, workerID, storage, executor, preparedBlocks, metrics)
		})
	}

	err = group.Wait()
	metrics.recordResultPoolStats(executor.ResultPoolStats())
	stopReporter()
	<-reportDone

	if errors.Is(err, context.Canceled) {
		err = nil
	}
	// The last block's commit is still running when its execution returns, so without this a run
	// whose final commit failed would print its report and exit 0.
	if commitErr := executor.AwaitCommits(); commitErr != nil && err == nil {
		err = commitErr
	}
	printFinalReport(startedAt, metrics.snapshot())
	// Drop raw block retention before heap profiling forces a GC.
	prebuilt = nil
	finishProfiles(profiles, &err)
	return err
}

// openStorageDirectory returns the GigaStorageManager home. An empty path uses a
// temporary directory that cleanup removes.
func openStorageDirectory(path string) (dir string, cleanup func() error, err error) {
	if path != "" {
		if err := os.MkdirAll(path, 0o750); err != nil {
			return "", nil, fmt.Errorf("create storage directory: %w", err)
		}
		return path, func() error { return nil }, nil
	}
	dir, err = os.MkdirTemp("", "evmonly-loadtest-storage-")
	if err != nil {
		return "", nil, fmt.Errorf("create storage directory: %w", err)
	}
	return dir, func() error { return os.RemoveAll(dir) }, nil
}

func prebuildBlockRequests(ctx context.Context, cfg config, workload blockWorkload) ([]blockEnvelope, error) {
	blockCount, err := checkedIntFromUint64("blocks", cfg.blocks)
	if err != nil {
		return nil, err
	}
	prebuilt := make([]blockEnvelope, blockCount)
	var nextBlock atomic.Uint64
	group, groupCtx := errgroup.WithContext(ctx)
	for builderID := 0; builderID < cfg.builders; builderID++ {
		group.Go(func() error {
			for groupCtx.Err() == nil {
				number := nextBlock.Add(1)
				if number > cfg.blocks {
					return nil
				}
				request, err := workload.BuildBlock(groupCtx, abevm.EvmHeight(number+1))
				if err != nil {
					if groupCtx.Err() != nil {
						return nil
					}
					return err
				}
				prebuilt[number-1] = blockEnvelope{
					number:  number,
					request: request,
				}
			}
			return nil
		})
	}
	if err := group.Wait(); err != nil {
		return nil, err
	}
	return prebuilt, nil
}

// seedAccountPool puts the --accounts sender pool into state, for the workload to draw both senders
// and recipients from.
func seedAccountPool(ctx context.Context, cfg config, workload blockWorkload) error {
	seeder, ok := workload.(scenarios.PoolSeeder)
	if !ok {
		return fmt.Errorf("workload %q does not support --accounts: it mints a sender per transaction", cfg.workload)
	}
	return seeder.SeedAccountPool(ctx)
}

// streamBlocks builds blocks for as long as ctx runs, rather than materializing the whole run up
// front. Memory is then the queue rather than the run, so a run's length stops being bounded by it.
//
// Builders work in parallel and finish out of order, so a reorder buffer releases a height only
// once every lower one has gone: the executor commits in block order. At most 2*builders heights
// are claimed but not yet sent, which bounds the buffer behind a slow builder.
//
// The cost is that signing lands in the measured window, which prebuilding exists to avoid.
func streamBlocks(
	ctx context.Context,
	cfg config,
	workload blockWorkload,
	out chan<- blockEnvelope,
	metrics *loadMetrics,
) error {
	built := make(chan blockEnvelope, cfg.builders)
	// A builder takes a slot before claiming a height and the slot frees once that height is sent,
	// so the missing height always holds a slot and the buffer cannot deadlock.
	slots := make(chan struct{}, 2*cfg.builders)
	group, groupCtx := errgroup.WithContext(ctx)

	phases := newPipelinePhases()
	var nextToBuild atomic.Uint64
	for builderID := 0; builderID < cfg.builders; builderID++ {
		group.Go(func() error {
			timer := phases.Build()
			defer timer.Reset()
			for groupCtx.Err() == nil {
				timer.SetPhase(phaseWaitingForWork)
				select {
				case slots <- struct{}{}:
				case <-groupCtx.Done():
					return nil
				}
				number := nextToBuild.Add(1)
				timer.SetPhase(phaseBuildBlock)
				request, err := workload.BuildBlock(groupCtx, abevm.EvmHeight(number+1))
				if err != nil {
					if groupCtx.Err() != nil {
						return nil
					}
					return err
				}
				timer.SetPhase(phaseWaitingForWork)
				select {
				case built <- blockEnvelope{number: number, request: request}:
				case <-groupCtx.Done():
					return nil
				}
			}
			return nil
		})
	}

	group.Go(func() error {
		next := uint64(1)
		pending := make(map[uint64]blockEnvelope, cfg.builders)
		for {
			for block, ok := pending[next]; ok; block, ok = pending[next] {
				if err := sendBlock(groupCtx, out, block, metrics); err != nil {
					return err
				}
				<-slots
				delete(pending, next)
				next++
			}
			metrics.recordReorderPending(len(pending))
			select {
			case <-groupCtx.Done():
				return nil
			case block := <-built:
				if block.number == next {
					if err := sendBlock(groupCtx, out, block, metrics); err != nil {
						return err
					}
					<-slots
					next++
					continue
				}
				pending[block.number] = block
			}
		}
	})

	err := group.Wait()
	if errors.Is(err, context.Canceled) {
		return nil
	}
	return err
}

func sendBlock(ctx context.Context, out chan<- blockEnvelope, block blockEnvelope, metrics *loadMetrics) error {
	select {
	case out <- block:
		metrics.recordInput()
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func feedPrebuiltBlocks(ctx context.Context, prebuilt []blockEnvelope, out chan<- blockEnvelope, metrics *loadMetrics) error {
	for _, block := range prebuilt {
		select {
		case out <- block:
			metrics.recordInput()
		case <-ctx.Done():
			return nil
		}
	}
	return nil
}

func prepareBlocks(
	ctx context.Context,
	cfg config,
	executor evmonly.PreparedBlockExecutor,
	blocks <-chan blockEnvelope,
	out chan<- preparedBlockEnvelope,
	metrics *loadMetrics,
) error {
	unordered := make(chan preparedBlockEnvelope, cfg.queueSize)
	workerCtx, cancelWorkers := context.WithCancel(ctx)
	defer cancelWorkers()
	group, groupCtx := errgroup.WithContext(workerCtx)
	phases := newPipelinePhases()
	for workerID := 0; workerID < cfg.prepareWorkers; workerID++ {
		workerID := workerID
		group.Go(func() error {
			timer := phases.Build()
			defer timer.Reset()
			for groupCtx.Err() == nil {
				timer.SetPhase(phaseWaitingForWork)
				select {
				case <-groupCtx.Done():
					return nil
				case block, ok := <-blocks:
					if !ok {
						return nil
					}
					timer.SetPhase(phaseRecoverSenders)
					prepared, err := executor.PrepareBlock(block.request)
					if err != nil {
						if groupCtx.Err() != nil {
							return nil
						}
						metrics.recordPrepareError()
						return fmt.Errorf("prepare worker %d prepare block %d: %w", workerID, block.number, err)
					}
					timer.SetPhase(phaseWaitingForWork)
					select {
					case unordered <- preparedBlockEnvelope{number: block.number, block: prepared}:
						metrics.recordPrepared(len(prepared.Txs))
					case <-groupCtx.Done():
						return nil
					}
				}
			}
			return nil
		})
	}
	done := make(chan error, 1)
	go func() {
		err := group.Wait()
		close(unordered)
		done <- err
	}()
	orderErr := forwardPreparedBlocksInOrder(ctx, unordered, out)
	if orderErr != nil {
		cancelWorkers()
	}
	workerErr := <-done
	if workerErr != nil {
		return errors.Join(workerErr, orderErr)
	}
	if orderErr != nil {
		return orderErr
	}
	return nil
}

func forwardPreparedBlocksInOrder(ctx context.Context, in <-chan preparedBlockEnvelope, out chan<- preparedBlockEnvelope) error {
	next := uint64(1)
	pending := make(map[uint64]preparedBlockEnvelope)
	for ctx.Err() == nil {
		for block, ok := pending[next]; ok; block, ok = pending[next] {
			if err := sendPreparedBlock(ctx, out, block); err != nil {
				return err
			}
			delete(pending, next)
			next++
		}

		select {
		case <-ctx.Done():
			return nil
		case block, ok := <-in:
			if !ok {
				for len(pending) > 0 {
					block, ok := pending[next]
					if !ok {
						if ctx.Err() != nil {
							return nil
						}
						return fmt.Errorf("prepared block stream closed before block %d", next)
					}
					if err := sendPreparedBlock(ctx, out, block); err != nil {
						return err
					}
					delete(pending, next)
					next++
				}
				return nil
			}
			if block.number < next {
				return fmt.Errorf("prepared block %d arrived after block %d", block.number, next-1)
			}
			if block.number == next {
				if err := sendPreparedBlock(ctx, out, block); err != nil {
					return err
				}
				next++
				continue
			}
			if _, exists := pending[block.number]; exists {
				return fmt.Errorf("duplicate prepared block %d", block.number)
			}
			pending[block.number] = block
		}
	}
	return nil
}

func sendPreparedBlock(ctx context.Context, out chan<- preparedBlockEnvelope, block preparedBlockEnvelope) error {
	select {
	case out <- block:
		return nil
	case <-ctx.Done():
		return nil
	}
}

func checkedIntFromUint64(name string, value uint64) (int, error) {
	if value > maxIntAsUint64() {
		return 0, fmt.Errorf("%s cannot allocate %d blocks on this platform", name, value)
	}
	return int(value), nil //nolint:gosec // checked against max int above.
}

func maxIntAsUint64() uint64 {
	return uint64(^uint(0) >> 1)
}

func uint64FromNonNegativeInt(value int) uint64 {
	if value < 0 {
		panic("negative integer cannot be converted to uint64")
	}
	return uint64(value) //nolint:gosec // negative values are rejected above.
}

func uint64FromNonNegativeInt64(value int64) uint64 {
	if value < 0 {
		return 0
	}
	return uint64(value) //nolint:gosec // negative values are rejected above.
}

func durationFromUint64Nanos(nanos uint64) time.Duration {
	const maxDurationNanos = uint64(1<<63 - 1)
	if nanos > maxDurationNanos {
		return time.Duration(maxDurationNanos) //nolint:gosec // capped to max int64 duration by construction.
	}
	return time.Duration(nanos) //nolint:gosec // capped to max int64 duration above.
}

func executeBlocks(
	ctx context.Context,
	workerID int,
	storage *bootstrap.GigaStorageManager,
	executor *evmonly.Executor,
	blocks <-chan preparedBlockEnvelope,
	metrics *loadMetrics,
) error {
	for ctx.Err() == nil {
		executor.MarkWaitingForBlock()
		select {
		case <-ctx.Done():
			return nil
		case block, ok := <-blocks:
			if !ok {
				return nil
			}
			blockHash := block.block.Context.BlockHash
			if err := storage.AppHashBuilder().ReportBlockHash(ctx, block.block.Context.Number, blockHash); err != nil {
				return fmt.Errorf("report the block hash of block %d: %w", block.block.Context.Number, err)
			}
			result, err := executor.ExecutePreparedBlock(ctx, block.block)
			if err != nil {
				if ctx.Err() != nil {
					return nil
				}
				metrics.recordExecutionError()
				return fmt.Errorf("worker %d execute block %d: %w", workerID, block.number, err)
			}
			if err := validateWorkloadResult(result.Txs); err != nil {
				result.Release()
				metrics.recordExecutionError()
				return fmt.Errorf("worker %d execute block %d: %w", workerID, block.number, err)
			}
			counts := countTxStatuses(result.Txs)
			metrics.recordFinished(counts, result.GasUsed, result.OCCStats)
			result.Release()
			metrics.recordResultPoolStats(executor.ResultPoolStats())
		}
	}
	return nil
}

// validateWorkloadResult reports a workload transaction that was skipped before execution.
func validateWorkloadResult(txs []evmonly.TxResult) error {
	for _, tx := range txs {
		if tx.Rejected {
			return fmt.Errorf("transaction %s rejected: %w", tx.Hash, tx.Err)
		}
	}
	return nil
}

type txStatusCounts struct {
	total      int
	successful int
	failed     int
}

func countTxStatuses(txs []evmonly.TxResult) txStatusCounts {
	counts := txStatusCounts{total: len(txs)}
	for _, tx := range txs {
		if tx.Status == ethtypes.ReceiptStatusSuccessful {
			counts.successful++
		} else {
			counts.failed++
		}
	}
	return counts
}
