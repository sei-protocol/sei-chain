package receiptsim

import (
	"context"
	"errors"
	"fmt"
	"time"

	"golang.org/x/sync/errgroup"

	sdk "github.com/sei-protocol/sei-chain/sei-cosmos/types"
	crand "github.com/sei-protocol/sei-chain/sei-db/common/rand"
	receiptdb "github.com/sei-protocol/sei-chain/sei-db/receipt_db"
)

// transactionReceiptClient reads the receipts of randomly chosen recent transactions with GetReceipt(), one after
// another. Its goroutine owns every field.
type transactionReceiptClient struct {
	// Ends the client.
	ctx context.Context

	// The context each GetReceipt() call is made under.
	queryCtx sdk.Context

	// The store read from.
	store receiptdb.GigaReceiptStore

	// Chooses the transactions, owned by the client.
	rand *crand.CannedRandom

	// The number of receipts in every block.
	transactionsPerBlock int

	// How many of the most recent blocks a transaction is chosen from.
	lookbackBlocks uint64

	// Where the client's measurements go.
	stats *queryStats
}

// newTransactionReceiptClient starts a client on group that reads randomly chosen receipts until ctx ends.
func newTransactionReceiptClient(
	ctx context.Context,
	group *errgroup.Group,
	config *ReceiptsimConfig,
	store receiptdb.GigaReceiptStore,
	// Chooses the transactions, owned by the client.
	rand *crand.CannedRandom,
	stats *queryStats,
) *transactionReceiptClient {
	c := &transactionReceiptClient{
		ctx:                  ctx,
		queryCtx:             sdk.Context{}.WithContext(ctx),
		store:                store,
		rand:                 rand,
		transactionsPerBlock: config.TransactionsPerBlock,
		lookbackBlocks:       config.TransactionReceiptLookbackBlocks,
		stats:                stats,
	}
	group.Go(c.run)
	return c
}

// run reads receipts until ctx ends or the store fails.
func (c *transactionReceiptClient) run() error {
	for c.ctx.Err() == nil {
		if err := c.readRandomReceipt(); err != nil {
			return fmt.Errorf("GetReceipt client: %w", err)
		}
	}
	return nil
}

// readRandomReceipt reads the receipt of a transaction chosen uniformly from the most recent lookbackBlocks blocks,
// records the read, and counts an error if the receipt is missing or belongs to another transaction.
func (c *transactionReceiptClient) readRandomReceipt() error {
	block, index := c.chooseTransaction()
	hash := syntheticTxHash(c.rand, block, index)
	start := time.Now()
	receipt, err := c.store.GetReceipt(c.queryCtx, hash)
	latency := time.Since(start)
	if err != nil && !errors.Is(err, receiptdb.ErrNotFound) {
		return fmt.Errorf("GetReceipt of transaction %d of block %d: %w", index, block, err)
	}
	c.stats.RecordQuery(latency)

	if err != nil {
		c.stats.RecordError(fmt.Errorf("GetReceipt: transaction %d of block %d not found", index, block))
	} else if receipt.BlockNumber != block || int(receipt.TransactionIndex) != index {
		c.stats.RecordError(fmt.Errorf(
			"GetReceipt: transaction %d of block %d returned transaction %d of block %d",
			index, block, receipt.TransactionIndex, receipt.BlockNumber))
	}
	return nil
}

// chooseTransaction returns a block chosen uniformly from the most recent lookbackBlocks retained blocks, and a
// transaction index chosen uniformly within it.
func (c *transactionReceiptClient) chooseTransaction() (uint64, int) {
	head := uint64(c.store.LatestVersion())             //nolint:gosec // G115 - non-negative
	lowest := max(uint64(c.store.EarliestVersion()), 1) //nolint:gosec // G115 - non-negative
	if head >= c.lookbackBlocks {
		lowest = max(lowest, head-c.lookbackBlocks+1)
	}
	block := lowest + uint64(c.rand.Int64Range(0, int64(head-lowest+1))) //nolint:gosec // G115 - bounded range
	index := int(c.rand.Int64Range(0, int64(c.transactionsPerBlock)))
	return block, index
}
