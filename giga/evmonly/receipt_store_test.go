package evmonly

import (
	"context"
	"math/big"
	"testing"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/eth/filters"
	"github.com/stretchr/testify/require"

	"github.com/sei-protocol/sei-chain/giga/apphash/receipthash"
	"github.com/sei-protocol/sei-chain/giga/apphash/receipthash/receipttest"
	receiptdb "github.com/sei-protocol/sei-chain/sei-db/receipt_db"
)

// memoryTestReceipt returns the receipt of a NewDummyReceiptBuilder() transaction with nonce that used gasUsed.
func memoryTestReceipt(t *testing.T, nonce uint64, gasUsed uint64) receipthash.HashableReceipt {
	t.Helper()
	builder := receipttest.NewDummyReceiptBuilder(nonce)
	builder.GasLimit = max(builder.GasLimit, gasUsed)
	builder.GasUsed = gasUsed
	_, receipt := builder.Build(t)
	return receipt
}

// setMemoryBlock writes receipts to store as block, failing the test on an error.
func setMemoryBlock(t *testing.T, store *MemoryReceiptStore, block uint64, receipts ...receipthash.HashableReceipt) {
	t.Helper()
	//nolint:gosec // G115: small test heights.
	require.NoError(t, store.SetReceipts(newReceiptContext(t.Context(), int64(block)), block, nil, receipts))
}

func TestMemoryReceiptStoreRefusesASecondWriteOfABlock(t *testing.T) {
	store := NewMemoryReceiptStore()
	first, second := memoryTestReceipt(t, 1, 21_000), memoryTestReceipt(t, 2, 30_000)
	ctx := newReceiptContext(t.Context(), 7)
	setMemoryBlock(t, store, 7, first)
	stats, err := store.GetBlockStats(ctx, 7)
	require.NoError(t, err)

	err = store.SetReceipts(ctx, 7, nil, []receipthash.HashableReceipt{second})
	require.ErrorContains(t, err, "receipt block 7 was already written")
	err = store.SetReceipts(ctx, 7, nil, nil)
	require.ErrorContains(t, err, "receipt block 7 was already written")

	hashes, err := store.GetBlockTxHashes(7)
	require.NoError(t, err)
	require.Equal(t, []common.Hash{first.TxHash()}, hashes.OrPanic("stored block"))
	refused, err := store.GetReceipt(ctx, second.TxHash())
	require.NoError(t, err)
	require.False(t, refused.IsPresent())
	statsAfter, err := store.GetBlockStats(ctx, 7)
	require.NoError(t, err)
	require.Equal(t, stats, statsAfter)
}

func TestMemoryReceiptStoreRefusesBlockZero(t *testing.T) {
	store := NewMemoryReceiptStore()
	receipt := memoryTestReceipt(t, 1, 21_000)
	ctx := newReceiptContext(t.Context(), 0)

	err := store.SetReceipts(ctx, 0, nil, []receipthash.HashableReceipt{receipt})
	require.ErrorContains(t, err, "must be at least 1")
	require.Equal(t, uint64(0), store.LatestVersion())
	refused, err := store.GetReceipt(ctx, receipt.TxHash())
	require.NoError(t, err)
	require.False(t, refused.IsPresent())
}

// A transaction the store already holds is refused, in a later block or twice in one block, and the store is left as
// it was.
func TestMemoryReceiptStoreRefusesATransactionItAlreadyHolds(t *testing.T) {
	store := NewMemoryReceiptStore()
	receipt := memoryTestReceipt(t, 0, 21_000)
	setMemoryBlock(t, store, 7, receipt)

	err := store.SetReceipts(newReceiptContext(t.Context(), 8), 8, nil, []receipthash.HashableReceipt{receipt})
	require.ErrorContains(t, err, "which the store already holds")
	other := memoryTestReceipt(t, 1, 21_000)
	err = store.SetReceipts(newReceiptContext(t.Context(), 8), 8, nil, []receipthash.HashableReceipt{other, other})
	require.ErrorContains(t, err, "twice")

	stored, err := store.GetReceipt(newReceiptContext(t.Context(), 8), receipt.TxHash())
	require.NoError(t, err)
	require.Equal(t, uint64(7), stored.OrPanic("stored receipt").BlockNumber)
	block8, err := store.GetBlockTxHashes(8)
	require.NoError(t, err)
	require.False(t, block8.IsPresent())
	require.Equal(t, uint64(7), store.LatestVersion())
}

// A block that produced no receipts is still a real, committed block.
func TestMemoryReceiptStoreRecordsEmptyBlocks(t *testing.T) {
	store := NewMemoryReceiptStore()
	setMemoryBlock(t, store, 9)
	require.Equal(t, uint64(9), store.LatestVersion())

	block9, err := store.GetBlockTxHashes(9)
	require.NoError(t, err)
	require.Empty(t, block9.OrPanic("stored empty block"))
	stats9, err := store.GetBlockStats(newReceiptContext(t.Context(), 9), 9)
	require.NoError(t, err)
	require.Zero(t, stats9.TxCount)
}

func TestMemoryReceiptStorePrunesHistory(t *testing.T) {
	store := NewMemoryReceiptStore()
	oldReceipt, newReceipt := memoryTestReceipt(t, 1, 21_000), memoryTestReceipt(t, 2, 21_000)
	setMemoryBlock(t, store, 3, oldReceipt)
	setMemoryBlock(t, store, 4, newReceipt)

	require.NoError(t, store.SetPruningHeight(4))
	pruned, err := store.GetReceipt(newReceiptContext(t.Context(), 4), oldReceipt.TxHash())
	require.NoError(t, err)
	require.False(t, pruned.IsPresent())
	kept, err := store.GetReceipt(newReceiptContext(t.Context(), 4), newReceipt.TxHash())
	require.NoError(t, err)
	require.True(t, kept.IsPresent())
	require.Equal(t, uint64(4), store.EarliestVersion())
	require.Equal(t, uint64(2), store.GetRollbackFloor(2))
}

func TestMemoryReceiptStoreComputesBlockStats(t *testing.T) {
	store := NewMemoryReceiptStore()
	cheap := receipttest.NewDummyReceiptBuilder(1)
	cheap.EffectiveGasPrice = big.NewInt(107)
	dear := receipttest.NewDummyReceiptBuilder(2)
	dear.GasLimit, dear.GasUsed = 42_000, 42_000
	dear.EffectiveGasPrice = big.NewInt(307)
	_, cheapReceipt := cheap.Build(t)
	_, dearReceipt := dear.Build(t)
	receiptCtx := newReceiptContext(t.Context(), 5)
	receipts := []receipthash.HashableReceipt{cheapReceipt, dearReceipt}
	require.NoError(t, store.SetReceipts(receiptCtx, 5, big.NewInt(7), receipts))

	stats, err := store.GetBlockStats(receiptCtx, 5)
	require.NoError(t, err)
	require.Equal(t, uint64(63_000), stats.TotalGasUsed)
	require.Equal(t, uint32(2), stats.TxCount)
	lowest, ok := stats.RewardAt(0)
	require.True(t, ok)
	require.Equal(t, uint64(100), lowest)

	_, err = store.GetBlockStats(receiptCtx, 6)
	require.ErrorIs(t, err, receiptdb.ErrBlockStatsNotSupported)
}

func TestMemoryReceiptStoreSetPruningHeightRemovesBlockStats(t *testing.T) {
	store := NewMemoryReceiptStore()
	setMemoryBlock(t, store, 3, memoryTestReceipt(t, 1, 21_000))
	setMemoryBlock(t, store, 4, memoryTestReceipt(t, 2, 42_000))
	require.NoError(t, store.SetPruningHeight(4))

	receiptCtx := newReceiptContext(t.Context(), 4)
	_, err := store.GetBlockStats(receiptCtx, 3)
	require.ErrorIs(t, err, receiptdb.ErrNotFound)
	stats, err := store.GetBlockStats(receiptCtx, 4)
	require.NoError(t, err)
	require.Equal(t, uint64(42_000), stats.TotalGasUsed)
}

func TestMemoryReceiptStoreSetPruningHeightRemovesEmptyBlocks(t *testing.T) {
	store := NewMemoryReceiptStore()
	setMemoryBlock(t, store, 3)
	setMemoryBlock(t, store, 4, memoryTestReceipt(t, 0, 21_000))
	block3, err := store.GetBlockTxHashes(3)
	require.NoError(t, err)
	require.Empty(t, block3.OrPanic("stored empty block"))
	_, err = store.GetBlockStats(newReceiptContext(t.Context(), 3), 3)
	require.NoError(t, err)

	require.NoError(t, store.SetPruningHeight(4))

	block3, err = store.GetBlockTxHashes(3)
	require.NoError(t, err)
	require.False(t, block3.IsPresent())
	_, err = store.GetBlockStats(newReceiptContext(t.Context(), 3), 3)
	require.ErrorIs(t, err, receiptdb.ErrNotFound)
}

func TestMemoryReceiptStoreHonorsCanceledContext(t *testing.T) {
	store := NewMemoryReceiptStore()
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	receiptCtx := newReceiptContext(ctx, 1)

	require.ErrorIs(t, store.SetReceipts(receiptCtx, 1, nil, nil), context.Canceled)
	_, err := store.GetReceipt(receiptCtx, common.Hash{})
	require.ErrorIs(t, err, context.Canceled)
	_, err = store.FilterLogs(receiptCtx, 1, 1, filters.FilterCriteria{}, nil)
	require.ErrorIs(t, err, context.Canceled)
}

// A block's stats carry the base fee its write was given, a copy of the caller's value.
func TestMemoryReceiptStoreRecordsTheBlockBaseFee(t *testing.T) {
	store := NewMemoryReceiptStore()
	baseFee := big.NewInt(1_000_000_000)

	require.NoError(t, store.SetReceipts(newReceiptContext(t.Context(), 3), 3,
		baseFee,
		[]receipthash.HashableReceipt{memoryTestReceipt(t, 0, 21_000)}))
	require.NoError(t, store.SetReceipts(newReceiptContext(t.Context(), 4), 4,
		baseFee,
		nil))
	baseFee.SetInt64(1)

	for _, height := range []uint64{3, 4} {
		//nolint:gosec // G115: test heights are small.
		stats, err := store.GetBlockStats(newReceiptContext(t.Context(), int64(height)), height)
		require.NoError(t, err)
		require.Equal(t, "1000000000", stats.BaseFee.String(), "block %d", height)
	}
}
