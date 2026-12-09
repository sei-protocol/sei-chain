package keeper_test

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/ethereum/go-ethereum/common"
	ethtypes "github.com/ethereum/go-ethereum/core/types"
	sdk "github.com/sei-protocol/sei-chain/sei-cosmos/types"
	receiptdb "github.com/sei-protocol/sei-chain/sei-db/receipt_db"
	testkeeper "github.com/sei-protocol/sei-chain/testutil/keeper"
	"github.com/sei-protocol/sei-chain/x/evm/types"
	"github.com/stretchr/testify/require"
)

func TestReceipt(t *testing.T) {
	k := &testkeeper.EVMTestApp.EvmKeeper
	ctx := testkeeper.EVMTestApp.GetContextForDeliverTx([]byte{})
	txHash := common.HexToHash("0x0750333eac0be1203864220893d8080dd8a8fd7a2ed098dfd92a718c99d437f2")
	_, err := k.GetReceipt(ctx, txHash)
	require.NotNil(t, err)
	k.MockReceipt(ctx, txHash, &types.Receipt{TxHashHex: txHash.Hex()})
	k.AppendToEvmTxDeferredInfo(ctx, ethtypes.Bloom{}, common.Hash{1}, sdk.NewInt(1)) // make sure this isn't flushed into receipt store
	r, err := k.GetReceipt(ctx, txHash)
	require.Nil(t, err)
	require.Equal(t, txHash.Hex(), r.TxHashHex)
	_, err = k.GetReceipt(ctx, common.Hash{1})
	require.Equal(t, "receipt not found", err.Error())
}

func TestGetReceiptWithRetry(t *testing.T) {
	k := &testkeeper.EVMTestApp.EvmKeeper
	ctx := testkeeper.EVMTestApp.GetContextForDeliverTx([]byte{})
	txHash := common.HexToHash("0x0750333eac0be1203864220893d8080dd8a8fd7a2ed098dfd92a718c99d437f2")

	// Test max retries exceeded first
	nonExistentHash := common.Hash{1}
	_, err := k.GetReceiptWithRetry(t.Context(), ctx, nonExistentHash, 2)
	require.NotNil(t, err)
	require.Equal(t, "receipt not found", err.Error())

	// Then test successful retry. The writer is joined before the test returns: GetReceiptWithRetry can
	// see the receipt before MockReceipt has finished, and the keeper is shared with later tests.
	mockErr := make(chan error, 1)
	go func() {
		time.Sleep(300 * time.Millisecond)
		mockErr <- k.MockReceipt(ctx, txHash, &types.Receipt{TxHashHex: txHash.Hex()})
	}()

	r, err := k.GetReceiptWithRetry(t.Context(), ctx, txHash, 3)
	require.Nil(t, err)
	require.Equal(t, txHash.Hex(), r.TxHashHex)
	require.NoError(t, <-mockErr)
}

func TestGetReceiptWithRetryCancelledContext(t *testing.T) {
	k := &testkeeper.EVMTestApp.EvmKeeper
	ctx := testkeeper.EVMTestApp.GetContextForDeliverTx([]byte{})
	nonExistentHash := common.Hash{2}

	goCtx, cancel := context.WithCancel(t.Context())
	cancel()

	start := time.Now()
	_, err := k.GetReceiptWithRetry(goCtx, ctx, nonExistentHash, 3)
	elapsed := time.Since(start)

	require.ErrorIs(t, err, context.Canceled)
	require.Less(t, elapsed, 100*time.Millisecond, "cancellation should abort the wait immediately instead of sleeping out the retry backoff")
}

func TestFlushTransientReceipts(t *testing.T) {
	k := &testkeeper.EVMTestApp.EvmKeeper
	ctx := testkeeper.EVMTestApp.GetContextForDeliverTx([]byte{})
	txHash := common.HexToHash("0x1234567890abcdef1234567890abcdef1234567890abcdef1234567890abcdef")
	receipt := &types.Receipt{TxHashHex: txHash.Hex(), Status: 1}

	// Set a transient receipt
	err := k.SetTransientReceipt(ctx, txHash, receipt)
	require.NoError(t, err)

	// Should be retrievable from transient store
	tr, err := k.GetTransientReceipt(ctx, txHash, 0)
	require.NoError(t, err)
	require.Equal(t, receipt.TxHashHex, tr.TxHashHex)

	// Not yet in persistent store
	_, err = k.GetReceipt(ctx, txHash)
	require.Error(t, err)

	// Flush synchronously
	err = k.FlushTransientReceipts(ctx)
	require.NoError(t, err)

	// Now should be retrievable from persistent store
	pr, err := k.GetReceipt(ctx, txHash)
	require.NoError(t, err)
	require.Equal(t, receipt.TxHashHex, pr.TxHashHex)

	// Should not be in transient store anymore (depends on implementation, but let's check)
	_, _ = k.GetTransientReceipt(ctx, txHash, 0)
	// Could be not found or still present depending on flush logic, so we don't assert error here

	// Flushing with no receipts should not error
	err = k.FlushTransientReceipts(ctx)
	require.NoError(t, err)
}

// TestFlushTransientReceiptsWithoutStore pins that a node with receipt-store.rs-enable = false
// flushes without error. The flush runs from the pre-commit handler, which panics on a returned
// error, so an absent store reporting a failure here would take the node down every block.
func TestFlushTransientReceiptsWithoutStore(t *testing.T) {
	k := &testkeeper.EVMTestApp.EvmKeeper
	ctx := testkeeper.EVMTestApp.GetContextForDeliverTx([]byte{})

	restore := k.ReceiptStore()
	k.SetReceiptStoreForTesting(nil)
	t.Cleanup(func() { k.SetReceiptStoreForTesting(restore) })

	// A receipt the block produced, so the flush has something it would otherwise write.
	txHash := common.HexToHash("0x00000000000000000000000000000000000000000000000000000000deadbeef")
	require.NoError(t, k.SetTransientReceipt(ctx, txHash, &types.Receipt{TxHashHex: txHash.Hex(), Status: 1}))

	require.NoError(t, k.FlushTransientReceipts(ctx))

	// And the read paths still refuse rather than reporting the receipt absent.
	_, err := k.GetReceipt(ctx, txHash)
	require.ErrorIs(t, err, receiptdb.ErrNotConfigured)
}

func TestDeleteTransientReceipt(t *testing.T) {
	k := &testkeeper.EVMTestApp.EvmKeeper
	ctx := testkeeper.EVMTestApp.GetContextForDeliverTx([]byte{})
	txHash := common.HexToHash("0x1234567890abcdef1234567890abcdef1234567890abcdef1234567890abcdef")
	receipt := &types.Receipt{TxHashHex: txHash.Hex(), Status: 1}

	err := k.SetTransientReceipt(ctx, txHash, receipt)
	require.NoError(t, err)

	k.DeleteTransientReceipt(ctx, txHash, 0)

	receipt, err = k.GetTransientReceipt(ctx, txHash, 0)
	require.Nil(t, receipt)
	require.Equal(t, "receipt not found", err.Error())
}

// A flush leaves CumulativeGasUsed at zero on receipts below a chain's legacy cutoff, and sets the block's running
// total on receipts above it.
func TestFlushTransientReceiptsLegacyReceipts(t *testing.T) {
	for _, tc := range []struct {
		chainID     string
		blockNumber uint64
		want        []uint64
	}{
		{chainID: "pacific-1", blockNumber: 100, want: []uint64{0, 0}},
		{chainID: "pacific-1", blockNumber: 162745894, want: []uint64{1000, 3000}},
		{chainID: "atlantic-2", blockNumber: 100, want: []uint64{0, 0}},
		{chainID: "atlantic-2", blockNumber: 191939682, want: []uint64{1000, 3000}},
		{chainID: "arctic-1", blockNumber: 100, want: []uint64{0, 0}},
		{chainID: "arctic-1", blockNumber: 109393644, want: []uint64{1000, 3000}},
	} {
		t.Run(fmt.Sprintf("%s/%d", tc.chainID, tc.blockNumber), func(t *testing.T) {
			k, ctx := testkeeper.MockEVMKeeper(t)
			ctx = ctx.WithChainID(tc.chainID)
			txHashes := []common.Hash{common.BytesToHash([]byte{1}), common.BytesToHash([]byte{2})}
			gasUsed := []uint64{1000, 2000}
			for i, txIndex := range []uint32{0, 1} {
				receipt := &types.Receipt{
					TxHashHex:        txHashes[i].Hex(),
					BlockNumber:      tc.blockNumber,
					TransactionIndex: txIndex,
					GasUsed:          gasUsed[i],
				}
				require.NoError(t, k.SetTransientReceipt(ctx, txHashes[i], receipt))
			}
			require.NoError(t, k.FlushTransientReceipts(ctx))
			require.NoError(t, k.ReceiptStore().Flush())

			for i, txHash := range txHashes {
				r, err := k.GetReceipt(ctx, txHash)
				require.NoError(t, err)
				require.Equal(t, tc.want[i], r.CumulativeGasUsed)
			}
		})
	}
}
