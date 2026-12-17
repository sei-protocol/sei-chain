package receiptsim

import (
	"context"
	"fmt"
	"time"

	abevm "github.com/sei-protocol/sei-chain/sei-tendermint/autobahn/evm"

	"github.com/ethereum/go-ethereum/eth/filters"
	"golang.org/x/sync/errgroup"

	receiptdb "github.com/sei-protocol/sei-chain/sei-db/receipt_db"
	"github.com/sei-protocol/sei-chain/sei-db/receipt_db/logfilter"
	tmutils "github.com/sei-protocol/sei-chain/sei-tendermint/libs/utils"
)

// blockChaser follows the store's head, issuing one kind of block read against every block in order from the head
// it started at. Its goroutine owns every field.
type blockChaser struct {
	// Ends the client.
	ctx context.Context

	// The read the client issues: queryBlockReceipts, queryLogs or queryBlockTxHashes.
	kind queryKind

	// The store read from.
	store receiptdb.GigaReceiptStore

	// The store's head.
	head tmutils.AtomicRecv[abevm.EvmHeight]

	// The number of receipts in every block, which each read's result must match.
	transactionsPerBlock int

	// If true, the client reads the newest block next rather than the one after its last read.
	skipToHead bool

	// The next block to read.
	next abevm.EvmHeight

	// Where the client's measurements go.
	stats *queryStats
}

// newBlockChaser starts a client on group that issues kind's read against every block from the store's head
// onward, until ctx ends.
func newBlockChaser(
	ctx context.Context,
	group *errgroup.Group,
	kind queryKind,
	store receiptdb.GigaReceiptStore,
	// The number of receipts in every block.
	transactionsPerBlock int,
	// If true, the client skips to the newest block after each read instead of reading every block.
	skipToHead bool,
	stats *queryStats,
) *blockChaser {
	c := &blockChaser{
		ctx:                  ctx,
		kind:                 kind,
		store:                store,
		head:                 store.Head(),
		transactionsPerBlock: transactionsPerBlock,
		skipToHead:           skipToHead,
		next:                 max(store.LatestVersion(), 1),
		stats:                stats,
	}
	group.Go(c.run)
	return c
}

// run reads each block as soon as it is queryable, until ctx ends or the store fails.
func (c *blockChaser) run() error {
	// Checked on every pass because Wait() returns at once, without consulting ctx, for a client trailing the head.
	for c.ctx.Err() == nil {
		head, err := c.head.Wait(c.ctx, c.reached)
		if err != nil {
			return nil
		}
		behind := uint64(head - c.next)
		c.stats.RecordLag(behind)
		if c.skipToHead {
			// Tip following: the blocks written during the previous read are never read.
			c.stats.RecordSkipped(behind)
			c.next = head
		} else {
			c.stats.RecordSkipped(0)
		}
		if err := c.readNextBlock(); err != nil {
			return fmt.Errorf("%s client: %w", c.kind, err)
		}
	}
	return nil
}

// reached reports whether head has reached the next block to read.
func (c *blockChaser) reached(head abevm.EvmHeight) bool {
	return head >= c.next
}

// readNextBlock reads c.next, records the read, and counts an error if its result does not hold the block's
// receipts. A block pruned before the client reached it moves the client up to the oldest retained block.
func (c *blockChaser) readNextBlock() error {
	start := time.Now()
	results, retained, err := c.read()
	latency := time.Since(start)
	if err != nil {
		if c.ctx.Err() != nil {
			// FilterLogs() ends early when the run stops, which is a shutdown, not a store failure.
			return nil
		}
		return fmt.Errorf("%s of block %d: %w", c.kind, c.next, err)
	}
	c.stats.RecordQuery(latency)

	if !retained {
		c.stats.RecordError(fmt.Errorf("%s: block %d is not retained", c.kind, c.next))
		earliest := c.store.EarliestVersion()
		if c.next < earliest {
			// The client fell behind the retention floor, so the blocks below it are gone.
			c.next = earliest
			return nil
		}
	} else if results != c.transactionsPerBlock {
		c.stats.RecordError(fmt.Errorf("%s: block %d returned %d results, want %d",
			c.kind, c.next, results, c.transactionsPerBlock))
	}
	c.next++
	return nil
}

// read issues the client's read of block c.next, and returns how many results it returned and whether the store
// still retains the block.
func (c *blockChaser) read() (int, bool, error) {
	switch c.kind {
	case queryBlockReceipts:
		found, err := c.store.GetBlockReceipts(c.next)
		if err != nil {
			return 0, false, fmt.Errorf("get block receipts: %w", err)
		}
		records, retained := found.Get()
		return len(records), retained, nil
	case queryLogs:
		ctx := logfilter.WithStrictTopicCount(c.ctx)
		// Giga's eth_getLogs handler also caps a query at 10,000 logs (giga/evmonly/rpc/filter.go), fewer
		// than a large block holds. The client reads every log of a block, so it keeps only the byte budget.
		budget := logfilter.NewLogBudgetBytesOnly(logfilter.DefaultMaxLogBytes)
		logs, err := c.store.FilterLogs(ctx, c.next, c.next, filters.FilterCriteria{}, budget)
		if err != nil {
			return 0, false, fmt.Errorf("filter logs: %w", err)
		}
		// FilterLogs() clamps to the retention floor, so a pruned block reads as one without logs.
		retained := c.next >= c.store.EarliestVersion()
		return len(logs), retained, nil
	case queryBlockTxHashes:
		found, err := c.store.GetBlockHeaderWithTxHashes(c.ctx, c.next)
		if err != nil {
			return 0, false, fmt.Errorf("get block header with tx hashes: %w", err)
		}
		block, retained := found.Get()
		return len(block.TxHashes), retained, nil
	}
	panic(fmt.Sprintf("query kind %s does not read a block", c.kind))
}
