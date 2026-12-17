package littidx

import (
	"math/big"
	"testing"

	receiptfixture "github.com/sei-protocol/sei-chain/sei-db/receipt_db/testutil"

	receiptdb "github.com/sei-protocol/sei-chain/sei-db/receipt_db"

	dbtypes "github.com/sei-protocol/sei-chain/sei-db/db_engine/types"
	receipttypes "github.com/sei-protocol/sei-chain/sei-db/receipt_db/types"
	"github.com/stretchr/testify/require"
)

func TestLittGetBlockStatsWriteRead(t *testing.T) {
	s, cleanup := setupLittCtxStore(t)
	defer cleanup()

	txHash1, r1 := littCtxTestReceipt(1, 0, [20]byte{}, [32]byte{}, 0)
	r1.GasUsed = 10
	r1.EffectiveGasPrice = 200
	txHash2, r2 := littCtxTestReceipt(1, 1, [20]byte{}, [32]byte{}, 0)
	r2.GasUsed = 20

	ctx := newTestCtxAtHeight(1)
	require.NoError(t, receiptfixture.SetReceipts(s, ctx, []receipttypes.ReceiptRecord{
		{TxHash: txHash1, Receipt: r1, Reward: big.NewInt(100)},
		{TxHash: txHash2, Receipt: r2}, // no Reward: excluded from the percentile walk
	}))
	requireReceiptVersion(t, s, 1)

	stats, err := s.GetBlockStats(ctx.Context(), 1)
	require.NoError(t, err)
	require.Equal(t, uint64(30), stats.TotalGasUsed)
	require.Equal(t, uint32(2), stats.TxCount)
	reward, ok := stats.RewardAt(50)
	require.True(t, ok)
	require.Equal(t, uint64(100), reward)
}

func TestLittGetBlockStatsMissingBlockIsUnsupported(t *testing.T) {
	s, cleanup := setupLittCtxStore(t)
	defer cleanup()

	_, err := s.GetBlockStats(newTestCtxAtHeight(1).Context(), 999)
	require.ErrorIs(t, err, receiptdb.ErrBlockStatsNotSupported)
}

func TestLittGetBlockStatsBelowRetentionFloorIsNotFound(t *testing.T) {
	s, cleanup := setupLittCtxStore(t)
	defer cleanup()

	// pruneBlocksBelow caps its cutoff at the store's head (never prunes the block just written),
	// so block 1 needs a later block ahead of it before a prune can retire it.
	txHash1, r1 := littCtxTestReceipt(1, 0, [20]byte{}, [32]byte{}, 0)
	require.NoError(t, receiptfixture.SetReceipts(s, newTestCtxAtHeight(1),
		[]receipttypes.ReceiptRecord{{TxHash: txHash1, Receipt: r1}}))
	txHash2, r2 := littCtxTestReceipt(2, 0, [20]byte{}, [32]byte{}, 0)
	require.NoError(t, receiptfixture.SetReceipts(s, newTestCtxAtHeight(2),
		[]receipttypes.ReceiptRecord{{TxHash: txHash2, Receipt: r2}}))
	requireReceiptVersion(t, s, 2)

	require.NoError(t, s.pruneBlocksBelow(2))

	_, err := s.GetBlockStats(newTestCtxAtHeight(1).Context(), 1)
	require.ErrorIs(t, err, receiptdb.ErrNotFound)

	// The physical key is gone too, not merely masked by the floor check.
	_, getErr := s.index.Get(blockStatsKey(1))
	require.Error(t, getErr)

	// Block 2 is at the new floor and still has its stats.
	stats, err := s.GetBlockStats(newTestCtxAtHeight(2).Context(), 2)
	require.NoError(t, err)
	require.Equal(t, uint32(1), stats.TxCount)
}

// TestLittGetBlockStatsCorruptDataFallsBack verifies an undecodable stats entry answers
// receiptdb.ErrBlockStatsNotSupported instead of a raw decode error.
func TestLittGetBlockStatsCorruptDataFallsBack(t *testing.T) {
	s, cleanup := setupLittCtxStore(t)
	defer cleanup()

	require.NoError(t, s.index.Set(blockStatsKey(1), []byte{0x01, 0x02}, dbtypes.WriteOptions{}))

	_, err := s.GetBlockStats(newTestCtxAtHeight(1).Context(), 1)
	require.ErrorIs(t, err, receiptdb.ErrBlockStatsNotSupported)
}

// TestLittGetBlockStatsForEmptyBlockIsZeroNotUnsupported is the case an executed block with no
// transactions must still answer: a real block that happens to be empty, not a missing one.
func TestLittGetBlockStatsForEmptyBlockIsZeroNotUnsupported(t *testing.T) {
	s, cleanup := setupLittCtxStore(t)
	defer cleanup()

	require.NoError(t, receiptfixture.SetReceipts(s, newTestCtxAtHeight(1), nil))
	requireReceiptVersion(t, s, 1)

	stats, err := s.GetBlockStats(newTestCtxAtHeight(1).Context(), 1)
	require.NoError(t, err)
	require.Zero(t, stats.TotalGasUsed)
	require.Zero(t, stats.TxCount)
	require.Empty(t, stats.RewardPercentiles)
}

// A block's stats carry the base fee its write was given, a copy of the caller's value.
func TestLittGetBlockStatsRecordsTheBlockBaseFee(t *testing.T) {
	s, cleanup := setupLittCtxStore(t)
	defer cleanup()
	baseFee := big.NewInt(1_000_000_000)

	require.NoError(t, receiptfixture.SetReceipts(s, receiptfixture.WithBlockBaseFee(newTestCtxAtHeight(1), baseFee), nil))
	baseFee.SetInt64(1)
	requireReceiptVersion(t, s, 1)

	stats, err := s.GetBlockStats(newTestCtxAtHeight(1).Context(), 1)
	require.NoError(t, err)
	require.Equal(t, big.NewInt(1_000_000_000).String(), stats.BaseFee.String())
}

func TestLittSetReceiptsRejectsABaseFeeThatDoesNotFit(t *testing.T) {
	s, cleanup := setupLittCtxStore(t)
	defer cleanup()

	ctx := receiptfixture.WithBlockBaseFee(newTestCtxAtHeight(1), new(big.Int).Lsh(big.NewInt(1), 256))
	require.Error(t, receiptfixture.SetReceipts(s, ctx, nil))
}
