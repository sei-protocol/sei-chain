package receiptsim

import (
	"context"
	"fmt"
	"time"

	"github.com/ethereum/go-ethereum/eth/filters"
	"golang.org/x/sync/errgroup"

	sdk "github.com/sei-protocol/sei-chain/sei-cosmos/types"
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
	store receiptdb.ReceiptStore

	// The store's head.
	head tmutils.AtomicRecv[int64]

	// The number of receipts in every block, which each read's result must match.
	transactionsPerBlock int

	// The next block to read.
	next uint64

	// Where the client's measurements go.
	stats *queryStats
}

// newBlockChaser starts a client on group that issues kind's read against every block from the store's head
// onward, until ctx ends.
func newBlockChaser(
	ctx context.Context,
	group *errgroup.Group,
	kind queryKind,
	store receiptdb.ReceiptStore,
	// The number of receipts in every block.
	transactionsPerBlock int,
	stats *queryStats,
) *blockChaser {
	c := &blockChaser{
		ctx:                  ctx,
		kind:                 kind,
		store:                store,
		head:                 store.Head(),
		transactionsPerBlock: transactionsPerBlock,
		next:                 uint64(max(store.LatestVersion(), 1)), //nolint:gosec // G115 - positive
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
		c.stats.RecordLag(uint64(head) - c.next) //nolint:gosec // G115 - head reached c.next
		if err := c.readNextBlock(); err != nil {
			return err
		}
	}
	return nil
}

// reached reports whether head has reached the next block to read.
func (c *blockChaser) reached(head int64) bool {
	return head >= int64(c.next) //nolint:gosec // G115 - block heights fit within int64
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
		earliest := uint64(c.store.EarliestVersion()) //nolint:gosec // G115 - non-negative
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
		records, retained := found.Get()
		return len(records), retained, err
	case queryLogs:
		ctx := sdk.Context{}.WithContext(logfilter.WithStrictTopicCount(c.ctx))
		// Giga's eth_getLogs handler also caps a query at 10,000 logs (giga/evmonly/rpc/filter.go), fewer
		// than a large block holds. The client reads every log of a block, so it keeps only the byte budget.
		budget := logfilter.NewLogBudgetBytesOnly(logfilter.DefaultMaxLogBytes)
		logs, err := c.store.FilterLogs(ctx, c.next, c.next, filters.FilterCriteria{}, budget)
		// FilterLogs() clamps to the retention floor, so a pruned block reads as one without logs.
		retained := c.next >= uint64(c.store.EarliestVersion()) //nolint:gosec // G115 - non-negative
		return len(logs), retained, err
	case queryBlockTxHashes:
		found, err := c.store.GetBlockTxHashes(int64(c.next)) //nolint:gosec // G115 - fits within int64
		hashes, retained := found.Get()
		return len(hashes), retained, err
	}
	panic(fmt.Sprintf("query kind %s does not read a block", c.kind))
}
