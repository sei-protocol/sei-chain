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

func TestMemoryReceiptStoreKeepsItsOwnCopyOfAWrittenReceipt(t *testing.T) {
	store := NewMemoryReceiptStore()
	builder := receipttest.NewDummyReceiptBuilder(0)
	builder.Logs = []receipttest.DummyLog{{Address: common.Address{3}, Topics: []common.Hash{{4}}, Data: []byte{5}}}
	_, receipt := builder.Build(t)
	records := receipttest.NewReceiptRecords(t, 5, []receipthash.HashableReceipt{receipt})
	want, err := receipthash.NewIndexedReceipts(5, []receipthash.HashableReceipt{receipt})
	require.NoError(t, err)

	receiptCtx := newReceiptContext(t.Context(), 5)
	require.NoError(t, store.SetReceipts(receiptCtx, records))
	written := records[0].Receipt
	written.LogsBloom[0] = 12
	written.Logs[0].Address = common.Address{13}.Hex()
	written.Logs[0].Topics[0] = common.Hash{14}.Hex()
	written.Logs[0].Data[0] = 15

	stored, err := store.GetReceipt(receiptCtx, receipt.TxHash())
	require.NoError(t, err)
	require.Equal(t, want[0], stored.OrPanic("stored receipt"))
	require.Equal(t, int64(5), store.LatestVersion())
}

func TestMemoryReceiptStoreRefusesAReceiptThatDoesNotConvert(t *testing.T) {
	store := NewMemoryReceiptStore()
	records := receipttest.NewReceiptRecords(t, 5, []receipthash.HashableReceipt{memoryTestReceipt(t, 0, 21_000)})
	records[0].Receipt.From = ""

	err := store.SetReceipts(newReceiptContext(t.Context(), 5), records)
	require.ErrorContains(t, err, "parsing the sender")
	hashes, err := store.GetBlockTxHashes(5)
	require.NoError(t, err)
	require.False(t, hashes.IsPresent())
}

func TestMemoryReceiptStoreRefusesTheReceiptOfAnotherTransaction(t *testing.T) {
	store := NewMemoryReceiptStore()
	records := receipttest.NewReceiptRecords(t, 5, []receipthash.HashableReceipt{memoryTestReceipt(t, 0, 21_000)})
	records[0].TxHash = common.Hash{9}

	err := store.SetReceipts(newReceiptContext(t.Context(), 5), records)
	require.ErrorContains(t, err, "holds the receipt of tx")
}

func TestMemoryReceiptStoreRefusesASecondWriteOfABlock(t *testing.T) {
	store := NewMemoryReceiptStore()
	first := receipttest.NewReceiptRecords(t, 7, []receipthash.HashableReceipt{memoryTestReceipt(t, 1, 21_000)})
	second := receipttest.NewReceiptRecords(t, 7, []receipthash.HashableReceipt{memoryTestReceipt(t, 2, 30_000)})
	ctx := newReceiptContext(t.Context(), 7)
	require.NoError(t, store.SetReceipts(ctx, first))
	stats, err := store.GetBlockStats(ctx, 7)
	require.NoError(t, err)

	err = store.SetReceipts(ctx, second)
	require.ErrorContains(t, err, "receipt block 7 was already written")
	err = store.SetReceipts(ctx, nil)
	require.ErrorContains(t, err, "receipt block 7 was already written")

	hashes, err := store.GetBlockTxHashes(7)
	require.NoError(t, err)
	require.Equal(t, []common.Hash{first[0].TxHash}, hashes.OrPanic("stored block"))
	refused, err := store.GetReceipt(ctx, second[0].TxHash)
	require.NoError(t, err)
	require.False(t, refused.IsPresent())
	statsAfter, err := store.GetBlockStats(ctx, 7)
	require.NoError(t, err)
	require.Equal(t, stats, statsAfter)
}

func TestMemoryReceiptStoreMovesReceiptsAndRecordsEmptyBlocks(t *testing.T) {
	store := NewMemoryReceiptStore()
	receipt := memoryTestReceipt(t, 0, 21_000)
	txHash := receipt.TxHash()

	require.NoError(t, store.SetReceipts(newReceiptContext(t.Context(), 7),
		receipttest.NewReceiptRecords(t, 7, []receipthash.HashableReceipt{receipt})))
	require.NoError(t, store.SetReceipts(newReceiptContext(t.Context(), 8),
		receipttest.NewReceiptRecords(t, 8, []receipthash.HashableReceipt{receipt})))

	stored, err := store.GetReceipt(newReceiptContext(t.Context(), 8), txHash)
	require.NoError(t, err)
	require.Equal(t, uint64(8), stored.OrPanic("moved receipt").BlockNumber)
	block7, err := store.GetBlockTxHashes(7)
	require.NoError(t, err)
	require.Empty(t, block7.OrPanic("stored empty block"))
	require.Equal(t, int64(8), store.LatestVersion())

	// Block 7 lost its only receipt to the move: its stats must read as a real, empty block, not
	// the stale ones computed while the receipt still belonged to it.
	stats7, err := store.GetBlockStats(newReceiptContext(t.Context(), 7), 7)
	require.NoError(t, err)
	require.Zero(t, stats7.TxCount)

	require.NoError(t, store.SetReceipts(newReceiptContext(t.Context(), 9), nil))
	require.Equal(t, int64(9), store.LatestVersion())

	// Block 9 executed no receipts but is still a real, committed block.
	stats9, err := store.GetBlockStats(newReceiptContext(t.Context(), 9), 9)
	require.NoError(t, err)
	require.Zero(t, stats9.TxCount)
}

func TestMemoryReceiptStorePrunesHistory(t *testing.T) {
	store := NewMemoryReceiptStore()
	oldReceipt, newReceipt := memoryTestReceipt(t, 1, 21_000), memoryTestReceipt(t, 2, 21_000)
	records := append(receipttest.NewReceiptRecords(t, 3, []receipthash.HashableReceipt{oldReceipt}),
		receipttest.NewReceiptRecords(t, 4, []receipthash.HashableReceipt{newReceipt})...)
	require.NoError(t, store.SetReceipts(newReceiptContext(t.Context(), 4), records))

	require.NoError(t, store.PruneHistory(4))
	pruned, err := store.GetReceipt(newReceiptContext(t.Context(), 4), oldReceipt.TxHash())
	require.NoError(t, err)
	require.False(t, pruned.IsPresent())
	kept, err := store.GetReceipt(newReceiptContext(t.Context(), 4), newReceipt.TxHash())
	require.NoError(t, err)
	require.True(t, kept.IsPresent())
	require.Equal(t, int64(4), store.EarliestVersion())
	require.Equal(t, uint64(2), store.GetRollbackFloor(2))
}

func TestMemoryReceiptStoreComputesBlockStats(t *testing.T) {
	store := NewMemoryReceiptStore()
	records := receipttest.NewReceiptRecords(t, 5,
		[]receipthash.HashableReceipt{memoryTestReceipt(t, 1, 21_000), memoryTestReceipt(t, 2, 42_000)})
	records[0].Reward = big.NewInt(100)
	records[1].Reward = big.NewInt(300)
	receiptCtx := newReceiptContext(t.Context(), 5)
	require.NoError(t, store.SetReceipts(receiptCtx, records))

	stats, err := store.GetBlockStats(receiptCtx, 5)
	require.NoError(t, err)
	require.Equal(t, uint64(63_000), stats.TotalGasUsed)
	require.Equal(t, uint32(2), stats.TxCount)
	min, ok := stats.RewardAt(0)
	require.True(t, ok)
	require.Equal(t, uint64(100), min)

	_, err = store.GetBlockStats(receiptCtx, 6)
	require.ErrorIs(t, err, receiptdb.ErrBlockStatsNotSupported)
}

// TestMemoryReceiptStoreInvalidatesStatsOnAPartialMove verifies a moved receipt invalidates its
// old block's cached stats even when other receipts remain there.
func TestMemoryReceiptStoreInvalidatesStatsOnAPartialMove(t *testing.T) {
	store := NewMemoryReceiptStore()
	receiptA, receiptB := memoryTestReceipt(t, 1, 21_000), memoryTestReceipt(t, 2, 21_000)
	require.NoError(t, store.SetReceipts(newReceiptContext(t.Context(), 7),
		receipttest.NewReceiptRecords(t, 7, []receipthash.HashableReceipt{receiptA, receiptB})))
	_, err := store.GetBlockStats(newReceiptContext(t.Context(), 7), 7)
	require.NoError(t, err, "sanity: block 7 has stats before the move")

	// receiptA is re-included at block 8; block 7 still holds receiptB, so it is not empty.
	require.NoError(t, store.SetReceipts(newReceiptContext(t.Context(), 8),
		receipttest.NewReceiptRecords(t, 8, []receipthash.HashableReceipt{receiptA})))

	require.Contains(t, store.blocks, uint64(7), "block 7 still holds receiptB")
	_, err = store.GetBlockStats(newReceiptContext(t.Context(), 7), 7)
	require.ErrorIs(t, err, receiptdb.ErrBlockStatsNotSupported,
		"block 7's stats must be invalidated, not left reporting both receipts")
}

func TestMemoryReceiptStorePruneHistoryRemovesBlockStats(t *testing.T) {
	store := NewMemoryReceiptStore()
	records := append(
		receipttest.NewReceiptRecords(t, 3, []receipthash.HashableReceipt{memoryTestReceipt(t, 1, 21_000)}),
		receipttest.NewReceiptRecords(t, 4, []receipthash.HashableReceipt{memoryTestReceipt(t, 2, 42_000)})...)
	receiptCtx := newReceiptContext(t.Context(), 4)
	require.NoError(t, store.SetReceipts(receiptCtx, records))
	require.NoError(t, store.PruneHistory(4))

	_, err := store.GetBlockStats(receiptCtx, 3)
	require.ErrorIs(t, err, receiptdb.ErrNotFound)
	stats, err := store.GetBlockStats(receiptCtx, 4)
	require.NoError(t, err)
	require.Equal(t, uint64(42_000), stats.TotalGasUsed)
}

func TestMemoryReceiptStorePruneHistoryRemovesEmptyBlocks(t *testing.T) {
	store := NewMemoryReceiptStore()
	require.NoError(t, store.SetReceipts(newReceiptContext(t.Context(), 3), nil)) // empty block
	require.NoError(t, store.SetReceipts(newReceiptContext(t.Context(), 4),
		receipttest.NewReceiptRecords(t, 4, []receipthash.HashableReceipt{memoryTestReceipt(t, 0, 21_000)})))
	block3, err := store.GetBlockTxHashes(3)
	require.NoError(t, err)
	require.Empty(t, block3.OrPanic("stored empty block"))
	_, err = store.GetBlockStats(newReceiptContext(t.Context(), 3), 3)
	require.NoError(t, err)

	require.NoError(t, store.PruneHistory(4))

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

	require.ErrorIs(t, store.SetReceipts(receiptCtx, nil), context.Canceled)
	_, err := store.GetReceipt(receiptCtx, common.Hash{})
	require.ErrorIs(t, err, context.Canceled)
	_, err = store.FilterLogs(receiptCtx, 1, 1, filters.FilterCriteria{}, nil)
	require.ErrorIs(t, err, context.Canceled)
}

// A block's stats carry the base fee its write was given, a copy of the caller's value.
func TestMemoryReceiptStoreRecordsTheBlockBaseFee(t *testing.T) {
	store := NewMemoryReceiptStore()
	baseFee := big.NewInt(1_000_000_000)

	require.NoError(t, store.SetReceipts(receiptdb.WithBlockBaseFee(newReceiptContext(t.Context(), 3), baseFee),
		receipttest.NewReceiptRecords(t, 3, []receipthash.HashableReceipt{memoryTestReceipt(t, 0, 21_000)})))
	require.NoError(t, store.SetReceipts(receiptdb.WithBlockBaseFee(newReceiptContext(t.Context(), 4), baseFee), nil))
	baseFee.SetInt64(1)

	for _, height := range []uint64{3, 4} {
		stats, err := store.GetBlockStats(newReceiptContext(t.Context(), int64(height)), height) //nolint:gosec // G115: test heights are small.
		require.NoError(t, err)
		require.Equal(t, "1000000000", stats.BaseFee.String(), "block %d", height)
	}
}
