package evmonly

import (
	"context"
	"math/big"
	"testing"

	receiptfixture "github.com/sei-protocol/sei-chain/sei-db/receipt_db/testutil"

	abevm "github.com/sei-protocol/sei-chain/sei-tendermint/autobahn/evm"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/eth/filters"
	receiptdb "github.com/sei-protocol/sei-chain/sei-db/receipt_db"
	receipttypes "github.com/sei-protocol/sei-chain/sei-db/receipt_db/types"
	evmtypes "github.com/sei-protocol/sei-chain/x/evm/types"
	"github.com/stretchr/testify/require"
)

func TestMemoryReceiptStoreIndexesOwnedReceiptCopies(t *testing.T) {
	store := NewMemoryReceiptStore()
	txHash := common.Hash{1}
	record := receipttypes.ReceiptRecord{
		TxHash: txHash,
		Receipt: &evmtypes.Receipt{
			TxHashHex:   txHash.Hex(),
			BlockNumber: 5,
			LogsBloom:   []byte{2},
			Logs: []*evmtypes.Log{{
				Address: common.Address{3}.Hex(),
				Topics:  []string{common.Hash{4}.Hex()},
				Data:    []byte{5},
			}},
		},
	}

	receiptCtx := newReceiptContext(t.Context(), 5)
	require.NoError(t, receiptfixture.SetReceipts(store, receiptCtx, []receipttypes.ReceiptRecord{record}))
	record.Receipt.LogsBloom[0] = 12
	record.Receipt.Logs[0].Address = common.Address{13}.Hex()
	record.Receipt.Logs[0].Topics[0] = common.Hash{14}.Hex()
	record.Receipt.Logs[0].Data[0] = 15

	stored, err := store.GetReceipt(receiptCtx.Context(), txHash)
	require.NoError(t, err)
	require.Equal(t, []byte{2}, stored.LogsBloom)
	require.Equal(t, common.Address{3}.Hex(), stored.Logs[0].Address)
	require.Equal(t, []string{common.Hash{4}.Hex()}, stored.Logs[0].Topics)
	require.Equal(t, []byte{5}, stored.Logs[0].Data)

	stored.Status = 1
	stored.Logs[0].Data[0] = 16
	storedAgain, err := store.GetReceipt(receiptCtx.Context(), txHash)
	require.NoError(t, err)
	require.Zero(t, storedAgain.Status)
	require.Equal(t, []byte{5}, storedAgain.Logs[0].Data)
	require.Equal(t, abevm.EvmHeight(5), store.LatestVersion())
}

func TestMemoryReceiptStoreRefusesASecondWriteOfABlock(t *testing.T) {
	store := NewMemoryReceiptStore()
	first := receipttypes.ReceiptRecord{
		TxHash:  common.Hash{1},
		Receipt: &evmtypes.Receipt{TxHashHex: common.Hash{1}.Hex(), BlockNumber: 7, GasUsed: 21_000},
	}
	second := receipttypes.ReceiptRecord{
		TxHash:  common.Hash{2},
		Receipt: &evmtypes.Receipt{TxHashHex: common.Hash{2}.Hex(), BlockNumber: 7, GasUsed: 30_000},
	}
	ctx := newReceiptContext(t.Context(), 7)
	require.NoError(t, receiptfixture.SetReceipts(store, ctx, []receipttypes.ReceiptRecord{first}))
	stats, err := store.GetBlockStats(ctx.Context(), 7)
	require.NoError(t, err)

	err = receiptfixture.SetReceipts(store, ctx, []receipttypes.ReceiptRecord{second})
	require.ErrorContains(t, err, "receipt block 7 was already written")
	err = receiptfixture.SetReceipts(store, ctx, nil)
	require.ErrorContains(t, err, "receipt block 7 was already written")

	hashes, err := store.GetBlockTxHashes(7)
	require.NoError(t, err)
	require.Equal(t, []common.Hash{first.TxHash}, hashes.OrPanic("stored block"))
	_, err = store.GetReceipt(ctx.Context(), second.TxHash)
	require.ErrorIs(t, err, receiptdb.ErrNotFound)
	statsAfter, err := store.GetBlockStats(ctx.Context(), 7)
	require.NoError(t, err)
	require.Equal(t, stats, statsAfter)
}

func TestMemoryReceiptStoreMovesReceiptsAndRecordsEmptyBlocks(t *testing.T) {
	store := NewMemoryReceiptStore()
	txHash := common.Hash{1}
	first := &evmtypes.Receipt{TxHashHex: txHash.Hex(), BlockNumber: 7}
	second := &evmtypes.Receipt{TxHashHex: txHash.Hex(), BlockNumber: 8}

	require.NoError(t, receiptfixture.SetReceipts(store, newReceiptContext(t.Context(), 7), []receipttypes.ReceiptRecord{{TxHash: txHash, Receipt: first}}))
	require.NoError(t, receiptfixture.SetReceipts(store, newReceiptContext(t.Context(), 8), []receipttypes.ReceiptRecord{{TxHash: txHash, Receipt: second}}))

	stored, err := store.GetReceipt(t.Context(), txHash)
	require.NoError(t, err)
	require.Equal(t, uint64(8), stored.BlockNumber)
	block7, err := store.GetBlockTxHashes(7)
	require.NoError(t, err)
	require.Empty(t, block7.OrPanic("stored empty block"))
	require.Equal(t, abevm.EvmHeight(8), store.LatestVersion())

	// Block 7 lost its only receipt to the move: its stats must read as a real, empty block, not
	// the stale ones computed while the receipt still belonged to it.
	stats7, err := store.GetBlockStats(t.Context(), 7)
	require.NoError(t, err)
	require.Zero(t, stats7.TxCount)

	require.NoError(t, receiptfixture.SetReceipts(store, newReceiptContext(t.Context(), 9), nil))
	require.Equal(t, abevm.EvmHeight(9), store.LatestVersion())

	// Block 9 executed no receipts but is still a real, committed block.
	stats9, err := store.GetBlockStats(t.Context(), 9)
	require.NoError(t, err)
	require.Zero(t, stats9.TxCount)
}

func TestMemoryReceiptStorePrunesHistory(t *testing.T) {
	store := NewMemoryReceiptStore()
	oldHash := common.Hash{1}
	newHash := common.Hash{2}
	records := []receipttypes.ReceiptRecord{
		{TxHash: oldHash, Receipt: &evmtypes.Receipt{TxHashHex: oldHash.Hex(), BlockNumber: 3}},
		{TxHash: newHash, Receipt: &evmtypes.Receipt{TxHashHex: newHash.Hex(), BlockNumber: 4}},
	}
	require.NoError(t, receiptfixture.SetReceipts(store, newReceiptContext(t.Context(), 4), records))

	require.NoError(t, store.PruneHistory(4))
	_, err := store.GetReceipt(t.Context(), oldHash)
	require.ErrorIs(t, err, receiptdb.ErrNotFound)
	_, err = store.GetReceipt(t.Context(), newHash)
	require.NoError(t, err)
	require.Equal(t, abevm.EvmHeight(4), store.EarliestVersion())
	require.Equal(t, uint64(2), store.GetRollbackFloor(2))
}

func TestMemoryReceiptStoreComputesBlockStats(t *testing.T) {
	store := NewMemoryReceiptStore()
	hash1, hash2 := common.Hash{1}, common.Hash{2}
	records := []receipttypes.ReceiptRecord{
		{TxHash: hash1, Receipt: &evmtypes.Receipt{TxHashHex: hash1.Hex(), BlockNumber: 5, GasUsed: 10}, Reward: big.NewInt(100)},
		{TxHash: hash2, Receipt: &evmtypes.Receipt{TxHashHex: hash2.Hex(), BlockNumber: 5, GasUsed: 20}, Reward: big.NewInt(300)},
	}
	receiptCtx := newReceiptContext(t.Context(), 5)
	require.NoError(t, receiptfixture.SetReceipts(store, receiptCtx, records))

	stats, err := store.GetBlockStats(receiptCtx.Context(), 5)
	require.NoError(t, err)
	require.Equal(t, uint64(30), stats.TotalGasUsed)
	require.Equal(t, uint32(2), stats.TxCount)
	min, ok := stats.RewardAt(0)
	require.True(t, ok)
	require.Equal(t, uint64(100), min)

	_, err = store.GetBlockStats(receiptCtx.Context(), 6)
	require.ErrorIs(t, err, receiptdb.ErrBlockStatsNotSupported)
}

// TestMemoryReceiptStoreInvalidatesStatsOnAPartialMove verifies a moved receipt invalidates its
// old block's cached stats even when other receipts remain there.
func TestMemoryReceiptStoreInvalidatesStatsOnAPartialMove(t *testing.T) {
	store := NewMemoryReceiptStore()
	hashA, hashB := common.Hash{1}, common.Hash{2}
	require.NoError(t, receiptfixture.SetReceipts(store, newReceiptContext(t.Context(), 7), []receipttypes.ReceiptRecord{
		{TxHash: hashA, Receipt: &evmtypes.Receipt{TxHashHex: hashA.Hex(), BlockNumber: 7, GasUsed: 10}},
		{TxHash: hashB, Receipt: &evmtypes.Receipt{TxHashHex: hashB.Hex(), BlockNumber: 7, GasUsed: 20}},
	}))
	_, err := store.GetBlockStats(t.Context(), 7)
	require.NoError(t, err, "sanity: block 7 has stats before the move")

	// hashA is re-included at block 8; block 7 still holds hashB, so it is not empty.
	require.NoError(t, receiptfixture.SetReceipts(store, newReceiptContext(t.Context(), 8),
		[]receipttypes.ReceiptRecord{{TxHash: hashA, Receipt: &evmtypes.Receipt{TxHashHex: hashA.Hex(), BlockNumber: 8, GasUsed: 10}}}))

	require.Contains(t, store.blocks, abevm.EvmHeight(7), "block 7 still holds hashB")
	_, err = store.GetBlockStats(t.Context(), 7)
	require.ErrorIs(t, err, receiptdb.ErrBlockStatsNotSupported,
		"block 7's stats must be invalidated, not left reporting both receipts")
}

func TestMemoryReceiptStorePruneHistoryRemovesBlockStats(t *testing.T) {
	store := NewMemoryReceiptStore()
	oldHash, newHash := common.Hash{1}, common.Hash{2}
	records := []receipttypes.ReceiptRecord{
		{TxHash: oldHash, Receipt: &evmtypes.Receipt{TxHashHex: oldHash.Hex(), BlockNumber: 3, GasUsed: 1}},
		{TxHash: newHash, Receipt: &evmtypes.Receipt{TxHashHex: newHash.Hex(), BlockNumber: 4, GasUsed: 2}},
	}
	receiptCtx := newReceiptContext(t.Context(), 4)
	require.NoError(t, receiptfixture.SetReceipts(store, receiptCtx, records))
	require.NoError(t, store.PruneHistory(4))

	_, err := store.GetBlockStats(receiptCtx.Context(), 3)
	require.ErrorIs(t, err, receiptdb.ErrNotFound)
	stats, err := store.GetBlockStats(receiptCtx.Context(), 4)
	require.NoError(t, err)
	require.Equal(t, uint64(2), stats.TotalGasUsed)
}

func TestMemoryReceiptStorePruneHistoryRemovesEmptyBlocks(t *testing.T) {
	store := NewMemoryReceiptStore()
	require.NoError(t, receiptfixture.SetReceipts(store, newReceiptContext(t.Context(), 3), nil)) // empty block
	require.NoError(t, receiptfixture.SetReceipts(store, newReceiptContext(t.Context(), 4), []receipttypes.ReceiptRecord{{TxHash: common.Hash{1}, Receipt: &evmtypes.Receipt{TxHashHex: common.Hash{1}.Hex(), BlockNumber: 4}}}))
	block3, err := store.GetBlockTxHashes(3)
	require.NoError(t, err)
	require.Empty(t, block3.OrPanic("stored empty block"))
	_, err = store.GetBlockStats(t.Context(), 3)
	require.NoError(t, err)

	require.NoError(t, store.PruneHistory(4))

	block3, err = store.GetBlockTxHashes(3)
	require.NoError(t, err)
	require.False(t, block3.IsPresent())
	_, err = store.GetBlockStats(t.Context(), 3)
	require.ErrorIs(t, err, receiptdb.ErrNotFound)
}

func TestMemoryReceiptStoreHonorsCanceledContext(t *testing.T) {
	store := NewMemoryReceiptStore()
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	receiptCtx := newReceiptContext(ctx, 1)

	require.ErrorIs(t, receiptfixture.SetReceipts(store, receiptCtx, nil), context.Canceled)
	_, err := store.GetReceipt(receiptCtx.Context(), common.Hash{})
	require.ErrorIs(t, err, context.Canceled)
	_, err = store.FilterLogs(receiptCtx.Context(), 1, 1, filters.FilterCriteria{}, nil)
	require.ErrorIs(t, err, context.Canceled)
}

// A block's stats carry the base fee its write was given, a copy of the caller's value.
func TestMemoryReceiptStoreRecordsTheBlockBaseFee(t *testing.T) {
	store := NewMemoryReceiptStore()
	baseFee := big.NewInt(1_000_000_000)
	txHash := common.Hash{1}

	require.NoError(t, receiptfixture.SetReceipts(store, receiptfixture.WithBlockBaseFee(newReceiptContext(t.Context(), 3), baseFee),
		[]receipttypes.ReceiptRecord{{TxHash: txHash, Receipt: &evmtypes.Receipt{TxHashHex: txHash.Hex(), BlockNumber: 3}}}))
	require.NoError(t, receiptfixture.SetReceipts(store, receiptfixture.WithBlockBaseFee(newReceiptContext(t.Context(), 4), baseFee), nil))
	baseFee.SetInt64(1)

	for _, height := range []uint64{3, 4} {
		stats, err := store.GetBlockStats(t.Context(), abevm.EvmHeight(height)) //nolint:gosec // G115: test heights are small.
		require.NoError(t, err)
		require.Equal(t, "1000000000", stats.BaseFee.String(), "block %d", height)
	}
}
