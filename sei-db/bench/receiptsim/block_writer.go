package receiptsim

import (
	"context"
	"fmt"
	"sync/atomic"
	"time"

	"golang.org/x/sync/errgroup"
	"golang.org/x/time/rate"

	sdk "github.com/sei-protocol/sei-chain/sei-cosmos/types"
	crand "github.com/sei-protocol/sei-chain/sei-db/common/rand"
	"github.com/sei-protocol/sei-chain/sei-db/common/utils"
	receiptdb "github.com/sei-protocol/sei-chain/sei-db/receipt_db"
	tmproto "github.com/sei-protocol/sei-chain/sei-tendermint/proto/tendermint/types"
)

// setupProgressInterval is how often setup prints its progress.
const setupProgressInterval = 10 * time.Second

// blockWriter appends blocks of synthetic receipts to the store in order. Its goroutine owns every field but the
// counters, which any goroutine may read.
type blockWriter struct {
	// Ends the writer.
	ctx context.Context

	// The store blocks are written to.
	store receiptdb.GigaReceiptStore

	// The source of the receipts' contents, owned by the writer.
	rand *crand.CannedRandom

	// The number of receipts in each block.
	transactionsPerBlock int

	// The number of ERC20 contracts a transfer is drawn from.
	erc20Contracts int

	// Holds writing to the configured transaction rate, or nil when writing is unthrottled.
	rateLimiter *rate.Limiter

	// The first block this run wrote.
	firstBlock uint64

	// The next block to write.
	nextBlock uint64

	// The number of blocks written.
	blocksWritten atomic.Uint64

	// The number of receipts written.
	receiptsWritten atomic.Uint64

	// How long each SetReceipts() call blocked.
	writeCalls latencyHistogram

	// The benchmark's instruments.
	metrics *ReceiptsimMetrics
}

// newBlockWriter resumes after the newest block in store, writes blocks unthrottled until the store holds
// config.SetupBlocks, then starts writing at config.MaxTps on group until ctx ends. It returns once setup is done
// and every setup block is queryable.
func newBlockWriter(
	ctx context.Context,
	group *errgroup.Group,
	config *ReceiptsimConfig,
	store receiptdb.GigaReceiptStore,
	// The source of the receipts' contents, owned by the writer.
	rand *crand.CannedRandom,
	metrics *ReceiptsimMetrics,
) (*blockWriter, error) {
	nextBlock := uint64(store.LatestVersion()) + 1 //nolint:gosec // G115 - a version is non-negative
	w := &blockWriter{
		ctx:                  ctx,
		store:                store,
		rand:                 rand,
		transactionsPerBlock: config.TransactionsPerBlock,
		erc20Contracts:       config.NumberOfErc20Contracts,
		firstBlock:           nextBlock,
		nextBlock:            nextBlock,
		metrics:              metrics,
	}
	if err := w.writeSetupBlocks(config.SetupBlocks); err != nil {
		return nil, fmt.Errorf("write the setup blocks: %w", err)
	}
	if config.MaxTps > 0 {
		// The burst is one block, since the writer waits for a whole block's transactions at once.
		w.rateLimiter = rate.NewLimiter(rate.Limit(config.MaxTps), config.TransactionsPerBlock)
	}
	group.Go(w.run)
	return w, nil
}

// FirstBlock returns the first block this run wrote, setup included.
func (w *blockWriter) FirstBlock() uint64 {
	return w.firstBlock
}

// BlocksWritten returns the number of blocks written so far, setup included.
func (w *blockWriter) BlocksWritten() uint64 {
	return w.blocksWritten.Load()
}

// ReceiptsWritten returns the number of receipts written so far, setup included.
func (w *blockWriter) ReceiptsWritten() uint64 {
	return w.receiptsWritten.Load()
}

// WriteLatencies returns how long each SetReceipts() call blocked so far, setup included.
func (w *blockWriter) WriteLatencies() latencySnapshot {
	return w.writeCalls.Snapshot()
}

// writeSetupBlocks writes blocks as fast as the store accepts them until it holds setupBlocks, then waits for every
// one of them to be queryable.
func (w *blockWriter) writeSetupBlocks(setupBlocks uint64) error {
	if w.nextBlock > setupBlocks {
		return nil
	}
	fmt.Printf("Setup: writing blocks %d through %d.\n", w.nextBlock, setupBlocks)
	start := time.Now()
	lastProgress := start
	for w.nextBlock <= setupBlocks {
		if err := w.ctx.Err(); err != nil {
			return fmt.Errorf("setup interrupted at block %d: %w", w.nextBlock, err)
		}
		if err := w.writeBlock(); err != nil {
			return fmt.Errorf("write a setup block: %w", err)
		}
		if time.Since(lastProgress) >= setupProgressInterval {
			lastProgress = time.Now()
			fmt.Printf("Setup: wrote block %d of %d.\n", w.nextBlock-1, setupBlocks)
		}
	}
	if err := w.store.Flush(); err != nil {
		return fmt.Errorf("flush the setup blocks: %w", err)
	}
	fmt.Printf("Setup: done in %s.\n", utils.FormatDuration(time.Since(start), 1))
	return nil
}

// run writes blocks at the configured transaction rate until ctx ends or a write fails.
func (w *blockWriter) run() error {
	for {
		if w.rateLimiter != nil {
			if err := w.rateLimiter.WaitN(w.ctx, w.transactionsPerBlock); err != nil {
				if w.ctx.Err() != nil {
					return nil
				}
				return fmt.Errorf("wait for the transaction rate: %w", err)
			}
		}
		if w.ctx.Err() != nil {
			return nil
		}
		if err := w.writeBlock(); err != nil {
			return fmt.Errorf("write a block: %w", err)
		}
	}
}

// writeBlock builds the next block's receipts and hands them to the store in one SetReceipts() call, as a node does
// at commit.
func (w *blockWriter) writeBlock() error {
	records, err := buildBlockReceipts(w.rand, w.nextBlock, w.transactionsPerBlock, w.erc20Contracts)
	if err != nil {
		return fmt.Errorf("build block %d's receipts: %w", w.nextBlock, err)
	}
	//nolint:gosec // G115 - block heights fit within int64
	ctx := sdk.NewContext(nil, tmproto.Header{Height: int64(w.nextBlock)}, false)
	start := time.Now()
	if err := w.store.SetReceipts(ctx, records); err != nil {
		return fmt.Errorf("write the receipts of block %d: %w", w.nextBlock, err)
	}
	callTime := time.Since(start)
	w.writeCalls.Record(callTime)
	w.blocksWritten.Add(1)
	w.receiptsWritten.Add(uint64(len(records)))
	w.metrics.ReportBlockWritten(len(records), callTime, w.store.LatestVersion())
	w.nextBlock++
	return nil
}
