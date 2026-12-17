package receiptsim

import (
	"errors"
	"fmt"
	"math"

	"github.com/sei-protocol/sei-chain/sei-db/common/utils"
	dbconfig "github.com/sei-protocol/sei-chain/sei-db/config"
)

var _ utils.Config = (*ReceiptsimConfig)(nil)

// ReceiptsimConfig configures a receiptsim run. Fields in the JSON config file mirror these names exactly, and
// anything left out keeps its default.
type ReceiptsimConfig struct {
	// Free text describing the configuration. Ignored by the benchmark.
	Comment string

	// The number of receipts in each block. Every receipt carries one ERC20 Transfer log. Changing it over a data
	// directory written with another value makes every query of the older blocks count as an error.
	TransactionsPerBlock int

	// The maximum number of transactions written per second, a whole block's worth at a time. 0 writes blocks as
	// fast as the store accepts them.
	MaxTps float64

	// The number of ERC20 contracts the Transfer logs are emitted by.
	NumberOfErc20Contracts int

	// The number of blocks the store must hold before any client starts. The blocks needed to reach it are
	// written as fast as the store accepts them.
	SetupBlocks uint64

	// The number of most recent blocks the store keeps. 0 keeps every block.
	RetentionBlocks uint64

	// How often the store prunes the blocks that fall out of RetentionBlocks, in seconds.
	PruneIntervalSeconds int

	// The number of clients reading each new block's receipts with GetBlockReceipts().
	BlockReceiptsClients int

	// The number of clients reading each new block's logs with FilterLogs().
	LogsClients int

	// The number of clients reading randomly chosen receipts with GetReceipt().
	TransactionReceiptClients int

	// The number of clients reading each new block's header and transaction hashes with GetBlockHeaderWithTxHashes().
	BlockTxHashesClients int

	// How many of the most recent blocks a GetReceipt() client chooses its transactions from.
	TransactionReceiptLookbackBlocks uint64

	// If true, a GetBlockReceipts(), FilterLogs() or GetBlockHeaderWithTxHashes() client reads the newest block next,
	// skipping the blocks written during its previous read. If false, it reads every block in order, falling behind
	// the head when its reads are slower than the writer.
	SkipToHead bool

	// The number of blocks the store queues before a write blocks. 0 writes synchronously.
	AsyncWriteBuffer int

	// The number of blocks one FilterLogs() call scans concurrently.
	LogFilterParallelism int

	// If true, the store records its litt_* instruments on the metrics endpoint.
	LittMetricsEnabled bool

	// The size in bytes of LittDB's write cache for receipts, which holds recently written values. 0 disables it.
	LittWriteCacheSize uint64

	// The size in bytes of LittDB's read cache for receipts, which holds recently read values. 0 disables it.
	LittReadCacheSize uint64

	// The directory holding the receipt store. A run over a directory that already holds one resumes after its
	// newest block.
	DataDir string

	// If true, delete the contents of DataDir before opening the store. A DataDir that holds files the benchmark
	// did not create is refused.
	CleanDataOnStart bool

	// If true, delete the contents of DataDir once the store closes at the end of the run. A DataDir that holds
	// files the benchmark did not create is refused.
	CleanDataOnExit bool

	// The seed for the random number generator. Changing it over an existing data directory makes every
	// GetReceipt() of the older blocks count as an error.
	Seed int64

	// The size in bytes of the pre-generated random buffer that all simulated data is sliced from.
	CannedRandomSize int

	// How long the clients run, in seconds, measured from the end of setup. 0 runs until interrupted.
	MaxRuntimeSeconds int

	// How often a report is printed, in seconds. 0 prints only the summary at exit.
	ConsoleUpdateIntervalSeconds int

	// Address for the Prometheus metrics HTTP server (e.g. ":9699"). Empty disables metrics serving.
	MetricsAddr string

	// Address for the pprof HTTP server (e.g. ":6060"). Empty disables profiling.
	PprofAddr string

	// The mutex profile's sampling rate: 1 records every contention event, N one in N on average, and 0 leaves the
	// profile off. Requires PprofAddr.
	MutexProfileFraction int

	// The block profile's sampling rate, in nanoseconds of blocked time per sample. 0 leaves the profile off.
	// Requires PprofAddr.
	BlockProfileRate int

	// How often to scrape background metrics such as the data directory's size, in seconds. 0 disables them.
	BackgroundMetricsScrapeInterval int
}

// DefaultReceiptsimConfig returns the configuration a run takes when its file sets nothing: blocks of 2,000
// receipts written as fast as the store accepts them, and no clients.
func DefaultReceiptsimConfig() *ReceiptsimConfig {
	storeDefaults := dbconfig.DefaultReceiptStoreConfig()
	return &ReceiptsimConfig{
		TransactionsPerBlock:             2_000,
		MaxTps:                           0,
		NumberOfErc20Contracts:           1_000,
		SetupBlocks:                      1_000,
		RetentionBlocks:                  100_000,
		PruneIntervalSeconds:             300,
		BlockReceiptsClients:             0,
		LogsClients:                      0,
		TransactionReceiptClients:        0,
		BlockTxHashesClients:             0,
		TransactionReceiptLookbackBlocks: 100,
		SkipToHead:                       true,
		AsyncWriteBuffer:                 storeDefaults.AsyncWriteBuffer,
		LogFilterParallelism:             storeDefaults.LogFilterParallelism,
		LittMetricsEnabled:               true,
		LittWriteCacheSize:               0,
		LittReadCacheSize:                0,
		DataDir:                          "data",
		CleanDataOnStart:                 false,
		CleanDataOnExit:                  false,
		Seed:                             1337,
		CannedRandomSize:                 64 * 1024 * 1024,
		MaxRuntimeSeconds:                0,
		ConsoleUpdateIntervalSeconds:     5,
		MetricsAddr:                      ":9699",
		PprofAddr:                        "",
		MutexProfileFraction:             0,
		BlockProfileRate:                 0,
		BackgroundMetricsScrapeInterval:  10,
	}
}

// Validate returns an error if the configuration is unusable.
func (c *ReceiptsimConfig) Validate() error {
	if c.TransactionsPerBlock < 1 || c.TransactionsPerBlock > txIDBlockStride {
		return fmt.Errorf("TransactionsPerBlock must be in [1, %d] (got %d)",
			txIDBlockStride, c.TransactionsPerBlock)
	}
	if c.MaxTps < 0 {
		return fmt.Errorf("MaxTps must not be negative (got %v)", c.MaxTps)
	}
	if c.NumberOfErc20Contracts < 1 {
		return fmt.Errorf("NumberOfErc20Contracts must be at least 1 (got %d)", c.NumberOfErc20Contracts)
	}
	if c.SetupBlocks < 1 {
		return fmt.Errorf("SetupBlocks must be at least 1, so clients start with a block to read (got %d)",
			c.SetupBlocks)
	}
	if c.RetentionBlocks > math.MaxInt64 {
		return fmt.Errorf("RetentionBlocks must not exceed %d (got %d)",
			int64(math.MaxInt64), c.RetentionBlocks)
	}
	if c.RetentionBlocks > 0 && c.PruneIntervalSeconds < 1 {
		return fmt.Errorf("PruneIntervalSeconds must be positive when RetentionBlocks is set (got %d)",
			c.PruneIntervalSeconds)
	}
	if c.BlockReceiptsClients < 0 || c.LogsClients < 0 || c.TransactionReceiptClients < 0 ||
		c.BlockTxHashesClients < 0 {
		return errors.New("client counts must not be negative")
	}
	if c.TransactionReceiptClients > 0 && c.TransactionReceiptLookbackBlocks < 1 {
		return fmt.Errorf("TransactionReceiptLookbackBlocks must be at least 1 when "+
			"TransactionReceiptClients is set (got %d)", c.TransactionReceiptLookbackBlocks)
	}
	if c.RetentionBlocks > 0 && c.TransactionReceiptLookbackBlocks > c.RetentionBlocks {
		return fmt.Errorf("TransactionReceiptLookbackBlocks must not exceed RetentionBlocks (got %d > %d)",
			c.TransactionReceiptLookbackBlocks, c.RetentionBlocks)
	}
	if c.AsyncWriteBuffer < 0 {
		return fmt.Errorf("AsyncWriteBuffer must not be negative (got %d)", c.AsyncWriteBuffer)
	}
	if c.LogFilterParallelism < 1 {
		return fmt.Errorf("LogFilterParallelism must be at least 1 (got %d)", c.LogFilterParallelism)
	}
	if c.DataDir == "" {
		return errors.New("DataDir is required")
	}
	if c.CannedRandomSize <= hashLen {
		return fmt.Errorf("CannedRandomSize must exceed %d (got %d)", hashLen, c.CannedRandomSize)
	}
	if c.MaxRuntimeSeconds < 0 {
		return fmt.Errorf("MaxRuntimeSeconds must not be negative (got %d)", c.MaxRuntimeSeconds)
	}
	if c.ConsoleUpdateIntervalSeconds < 0 {
		return fmt.Errorf("ConsoleUpdateIntervalSeconds must not be negative (got %d)",
			c.ConsoleUpdateIntervalSeconds)
	}
	if c.PprofAddr == "" && (c.MutexProfileFraction != 0 || c.BlockProfileRate != 0) {
		return errors.New("mutex and block profiling require a pprof address")
	}
	return nil
}

// ReceiptStoreConfig returns the configuration the receipt store is opened with.
func (c *ReceiptsimConfig) ReceiptStoreConfig() dbconfig.ReceiptStoreConfig {
	config := dbconfig.DefaultReceiptStoreConfig()
	config.DBDirectory = c.DataDir
	config.AsyncWriteBuffer = c.AsyncWriteBuffer
	config.KeepRecent = int(c.RetentionBlocks) //nolint:gosec // G115 - bounded by Validate()
	config.PruneIntervalSeconds = c.PruneIntervalSeconds
	config.LogFilterParallelism = c.LogFilterParallelism
	config.LittMetricsEnabled = c.LittMetricsEnabled
	config.LittWriteCacheSize = c.LittWriteCacheSize
	config.LittReadCacheSize = c.LittReadCacheSize
	return config
}

// clientCount returns the number of clients configured for kind.
func (c *ReceiptsimConfig) clientCount(kind queryKind) int {
	switch kind {
	case queryBlockReceipts:
		return c.BlockReceiptsClients
	case queryLogs:
		return c.LogsClients
	case queryTransactionReceipt:
		return c.TransactionReceiptClients
	case queryBlockTxHashes:
		return c.BlockTxHashesClients
	}
	panic(fmt.Sprintf("unknown query kind %d", kind))
}
