package rpc

import (
	"context"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/sei-protocol/sei-chain/giga/apphash/receipthash"
	"github.com/sei-protocol/sei-chain/giga/apphash/receipthash/receipttest"
	"github.com/sei-protocol/sei-chain/giga/evmonly"
	sdk "github.com/sei-protocol/sei-chain/sei-cosmos/types"
	receiptdb "github.com/sei-protocol/sei-chain/sei-db/receipt_db"
	receipttypes "github.com/sei-protocol/sei-chain/sei-db/receipt_db/types"
	abevm "github.com/sei-protocol/sei-chain/sei-tendermint/autobahn/evm"
	"github.com/sei-protocol/sei-chain/sei-tendermint/libs/utils"
)

// gatedReceipts is a receipt store that holds every block receipts read open until release closes, counts the
// reads, and fails a block stats read whose context has ended.
type gatedReceipts struct {
	receiptdb.GigaReceiptStore
	release chan struct{}
	reads   atomic.Int64
}

func (s *gatedReceipts) GetBlockReceipts(blockNumber uint64) (utils.Option[[]receipthash.IndexedReceipt], error) {
	s.reads.Add(1)
	<-s.release
	return s.GigaReceiptStore.GetBlockReceipts(blockNumber)
}

func (s *gatedReceipts) GetBlockStats(ctx sdk.Context, blockNumber uint64) (receipttypes.BlockStats, error) {
	if err := ctx.Context().Err(); err != nil {
		return receipttypes.BlockStats{}, err
	}
	return s.GigaReceiptStore.GetBlockStats(ctx, blockNumber)
}

// newGatedTotalsBackend returns a backend whose block 9 has one stored receipt, read through a gated store, and that
// block.
func newGatedTotalsBackend(t *testing.T) (*testBackend, *gatedReceipts, *abevm.EvmBlock) {
	t.Helper()
	_, raw, receipt := builtTransaction(t, receipttest.NewDummyReceiptBuilder(0))
	store := evmonly.NewMemoryReceiptStore()
	storeReceipts(t, store, 9, receipt)
	gated := &gatedReceipts{GigaReceiptStore: store, release: make(chan struct{})}
	block := &abevm.EvmBlock{Height: 9, Time: time.Unix(1_700_000_000, 0), Txs: []abevm.RawTx{raw}}
	return withStore(&testBackend{}, gated), gated, block
}

func TestTotalsReadsShareOneReadInFlight(t *testing.T) {
	backend, gated, block := newGatedTotalsBackend(t)
	var reads totalsReads
	const callers = 8
	results := make([]receiptTotals, callers)
	errs := make([]error, callers)

	var finished, started sync.WaitGroup
	call := func(i int) {
		defer finished.Done()
		results[i], errs[i] = reads.read(t.Context(), backend, block)
	}
	// The first caller holds the read open, so the rest find it in flight.
	finished.Add(1)
	go call(0)
	require.Eventually(t, func() bool { return gated.reads.Load() == 1 }, 5*time.Second, time.Millisecond)
	started.Add(callers - 1)
	for i := 1; i < callers; i++ {
		finished.Add(1)
		go func() {
			started.Done()
			call(i)
		}()
	}
	started.Wait()
	// A caller still on its way when the read ends starts its own, which is why the count below allows more
	// than one.
	time.Sleep(20 * time.Millisecond)
	close(gated.release)
	finished.Wait()

	require.Less(t, gated.reads.Load(), int64(callers), "callers that each read the block's receipts")
	want, err := blockTotals(t.Context(), backend, block)
	require.NoError(t, err)
	require.NotEqual(t, receiptTotals{}, want)
	for i := range callers {
		require.NoError(t, errs[i])
		require.Equal(t, want, results[i])
	}
}

func TestTotalsReadsCallerLeavesWithoutEndingTheRead(t *testing.T) {
	backend, gated, block := newGatedTotalsBackend(t)
	var reads totalsReads

	ctx, cancel := context.WithCancel(t.Context())
	left := make(chan error, 1)
	go func() {
		_, err := reads.read(ctx, backend, block)
		left <- err
	}()
	require.Eventually(t, func() bool { return gated.reads.Load() == 1 }, 5*time.Second, time.Millisecond)
	joined := make(chan error, 1)
	var got receiptTotals
	go func() {
		var err error
		got, err = reads.read(t.Context(), backend, block)
		joined <- err
	}()

	// The caller that started the read leaves while it is still held open.
	cancel()
	require.ErrorIs(t, <-left, context.Canceled)

	close(gated.release)
	require.NoError(t, <-joined)
	want, err := blockTotals(t.Context(), backend, block)
	require.NoError(t, err)
	require.Equal(t, want, got)
}

func TestTotalsReadsJoinerOutlivesTheStartersDeadline(t *testing.T) {
	backend, gated, block := newGatedTotalsBackend(t)
	var reads totalsReads

	ctx, cancel := context.WithTimeout(t.Context(), 100*time.Millisecond)
	defer cancel()
	left := make(chan error, 1)
	go func() {
		_, err := reads.read(ctx, backend, block)
		left <- err
	}()
	require.Eventually(t, func() bool { return gated.reads.Load() == 1 }, 5*time.Second, time.Millisecond)
	joined := make(chan error, 1)
	var got receiptTotals
	go func() {
		var err error
		got, err = reads.read(t.Context(), backend, block)
		joined <- err
	}()

	// The caller that started the read runs out of time while the read is held open, so the read ends with its
	// deadline. The caller that joined has no deadline, and gets the totals all the same.
	require.ErrorIs(t, <-left, context.DeadlineExceeded)
	close(gated.release)
	require.NoError(t, <-joined)
	want, err := blockTotals(t.Context(), backend, block)
	require.NoError(t, err)
	require.Equal(t, want, got)
}
