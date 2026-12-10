package receiptsim

import (
	"fmt"
	"time"

	tmutils "github.com/sei-protocol/sei-chain/sei-tendermint/libs/utils"

	"github.com/sei-protocol/sei-chain/sei-db/common/utils"
	receiptdb "github.com/sei-protocol/sei-chain/sei-db/receipt_db"
)

// consoleReporter prints the benchmark's figures: a report per console interval and a summary at the end. Only the
// run goroutine calls it.
type consoleReporter struct {
	// The benchmark's configuration.
	config *ReceiptsimConfig

	// The store, for its head.
	store receiptdb.GigaReceiptStore

	// The writer, for its counters.
	writer *blockWriter

	// Each query kind's measurements, by kind.
	stats [queryKindCount]*queryStats

	// The figures when reporting began, which the summary is measured from.
	start reportSample

	// The figures at the last report, which the next report is measured from.
	last reportSample

	// Each kind's furthest client lag since reporting began, in blocks.
	maxLag [queryKindCount]uint64
}

// reportSample is the benchmark's running totals at one moment.
type reportSample struct {
	// When the sample was taken.
	time time.Time

	// Blocks written.
	blocks uint64

	// Receipts written.
	receipts uint64

	// How long each SetReceipts() call blocked.
	writeLatencies latencySnapshot

	// Each kind's query latencies, by kind.
	queryLatencies [queryKindCount]latencySnapshot

	// Each kind's errors, by kind.
	queryErrors [queryKindCount]uint64

	// Each kind's skipped blocks, by kind.
	blocksSkipped [queryKindCount]uint64
}

// RunSummary is what a run measured after setup.
type RunSummary struct {
	// The first block the run wrote, setup included.
	FirstBlock uint64

	// The store's head when the run stopped.
	Head uint64

	// The number of blocks written after setup.
	BlocksWritten uint64

	// Each query kind with clients, by the name of the store read it issues.
	Queries map[string]QuerySummary
}

// QuerySummary is what one query kind measured after setup.
type QuerySummary struct {
	// The number of clients issuing the read.
	Clients int

	// The number of reads issued.
	Queries uint64

	// The number of reads whose result did not match what was written.
	Errors uint64
}

// newConsoleReporter returns a reporter measuring from now.
func newConsoleReporter(
	config *ReceiptsimConfig,
	store receiptdb.GigaReceiptStore,
	writer *blockWriter,
	stats [queryKindCount]*queryStats,
) *consoleReporter {
	r := &consoleReporter{
		config: config,
		store:  store,
		writer: writer,
		stats:  stats,
	}
	r.start = r.sample()
	r.last = r.start
	return r
}

// ReportInterval prints the figures since the last report.
func (r *consoleReporter) ReportInterval() {
	now := r.sample()
	lags := r.takeMaxLags()
	title := fmt.Sprintf("[%6.0fs]", now.time.Sub(r.start.time).Seconds())
	r.print(title, r.last, now, lags)
	r.last = now
}

// ReportSummary prints the figures since reporting began, with the first mismatched result of each kind, and
// returns them.
func (r *consoleReporter) ReportSummary() RunSummary {
	now := r.sample()
	r.takeMaxLags()
	elapsed := now.time.Sub(r.start.time)
	fmt.Printf("\nSummary of %s after setup:\n", utils.FormatDuration(elapsed, 1))
	r.print("[ summary]", r.start, now, r.maxLag)

	summary := RunSummary{
		FirstBlock:    r.writer.FirstBlock(),
		Head:          uint64(r.store.LatestVersion()), //nolint:gosec // G115 - non-negative
		BlocksWritten: now.blocks - r.start.blocks,
		Queries:       make(map[string]QuerySummary),
	}
	for kind := queryKind(0); kind < queryKindCount; kind++ {
		clients := r.config.clientCount(kind)
		if clients == 0 {
			continue
		}
		summary.Queries[kind.String()] = QuerySummary{
			Clients: clients,
			Queries: now.queryLatencies[kind].Since(r.start.queryLatencies[kind]).Count(),
			Errors:  now.queryErrors[kind] - r.start.queryErrors[kind],
		}
		if _, firstError := r.stats[kind].Errors(); firstError != nil {
			fmt.Printf("  first %s error: %v\n", kind, firstError)
		}
	}
	return summary
}

// sample returns the running totals now.
func (r *consoleReporter) sample() reportSample {
	sample := reportSample{
		time:           time.Now(),
		blocks:         r.writer.BlocksWritten(),
		receipts:       r.writer.ReceiptsWritten(),
		writeLatencies: r.writer.WriteLatencies(),
	}
	for kind, stats := range r.stats {
		sample.queryLatencies[kind] = stats.Latencies()
		sample.queryErrors[kind], _ = stats.Errors()
		sample.blocksSkipped[kind] = stats.Skipped()
	}
	return sample
}

// takeMaxLags returns each kind's furthest client lag since the last call, and folds it into the run's.
func (r *consoleReporter) takeMaxLags() [queryKindCount]uint64 {
	var lags [queryKindCount]uint64
	for kind, stats := range r.stats {
		lags[kind] = stats.TakeMaxLag()
		r.maxLag[kind] = max(r.maxLag[kind], lags[kind])
	}
	return lags
}

// print prints the writer's figures and those of each kind with clients, between from and to.
func (r *consoleReporter) print(
	title string,
	from reportSample,
	to reportSample,
	// Each kind's furthest client lag between from and to.
	lags [queryKindCount]uint64,
) {
	seconds := to.time.Sub(from.time).Seconds()
	fmt.Printf("%s head %s | %s blocks/s | %s receipts/s | SetReceipts() %s\n",
		title,
		utils.Int64Commas(tmutils.Clamp[int64](r.store.LatestVersion())),
		perSecond(to.blocks-from.blocks, seconds),
		perSecond(to.receipts-from.receipts, seconds),
		formatLatencies(to.writeLatencies.Since(from.writeLatencies)))
	for kind := queryKind(0); kind < queryKindCount; kind++ {
		clients := r.config.clientCount(kind)
		if clients == 0 {
			continue
		}
		latencies := to.queryLatencies[kind].Since(from.queryLatencies[kind])
		skipped := ""
		if kind != queryTransactionReceipt {
			skipped = fmt.Sprintf(" | skipped %s",
				skippedShare(to.blocksSkipped[kind]-from.blocksSkipped[kind], latencies.Count()))
		}
		fmt.Printf("  %-16s x%d | %s queries/s | %s | lag max %d%s | errors %d\n",
			kind,
			clients,
			perSecond(latencies.Count(), seconds),
			formatLatencies(latencies),
			lags[kind],
			skipped,
			to.queryErrors[kind]-from.queryErrors[kind])
	}
}

// perSecond formats count over seconds as a rate.
func perSecond(count uint64, seconds float64) string {
	if seconds <= 0 {
		return "0"
	}
	return utils.FormatNumberFloat64(float64(count)/seconds, 1)
}

// skippedShare formats the share of blocks skipped rather than read, as a percentage.
func skippedShare(skipped uint64, reads uint64) string {
	if skipped+reads == 0 {
		return "0.0%"
	}
	return fmt.Sprintf("%.1f%%", 100*float64(skipped)/float64(skipped+reads))
}

// formatLatencies formats the percentiles of latencies.
func formatLatencies(latencies latencySnapshot) string {
	if latencies.Count() == 0 {
		return "no samples"
	}
	return fmt.Sprintf("p50 %s p90 %s p99 %s p99.9 %s max %s",
		utils.FormatDuration(latencies.Percentile(0.5), 1),
		utils.FormatDuration(latencies.Percentile(0.9), 1),
		utils.FormatDuration(latencies.Percentile(0.99), 1),
		utils.FormatDuration(latencies.Percentile(0.999), 1),
		utils.FormatDuration(latencies.Percentile(1), 1))
}
