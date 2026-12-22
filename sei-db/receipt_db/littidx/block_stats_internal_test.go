package littidx

import (
	"math/big"
	"testing"

	"github.com/ethereum/go-ethereum/common"
	"github.com/stretchr/testify/require"

	"github.com/sei-protocol/sei-chain/giga/apphash/receipthash"
	dbtypes "github.com/sei-protocol/sei-chain/sei-db/db_engine/types"
	receiptdb "github.com/sei-protocol/sei-chain/sei-db/receipt_db"
)

func TestLittGetBlockStatsWriteRead(t *testing.T) {
	s, cleanup := setupLittCtxStore(t)
	defer cleanup()

	ctx := newTestCtxAtHeight(1)
	require.NoError(t, s.SetReceipts(ctx, 1, []receipthash.HashableReceipt{
		newTestReceipt(t, common.HexToHash("0x01"), 10, 107),
		// No price: excluded from the percentile walk.
		newTestReceipt(t, common.HexToHash("0x02"), 20, 0),
	}))
	requireReceiptVersion(t, s, 1)

	stats, err := s.GetBlockStats(ctx, 1)
	require.NoError(t, err)
	require.Equal(t, uint64(30), stats.TotalGasUsed)
	require.Equal(t, uint32(2), stats.TxCount)
	require.Equal(t, uint64(10), stats.PricedGasUsed)
	price, ok := stats.PriceAt(50)
	require.True(t, ok)
	require.Equal(t, big.NewInt(107), price)
}

func TestLittGetBlockStatsMissingBlockIsNotFound(t *testing.T) {
	s, cleanup := setupLittCtxStore(t)
	defer cleanup()

	_, err := s.GetBlockStats(newTestCtxAtHeight(1), 999)
	require.ErrorIs(t, err, receiptdb.ErrNotFound)
}

func TestLittGetBlockStatsBelowRetentionFloorIsNotFound(t *testing.T) {
	s, cleanup := setupLittCtxStore(t)
	defer cleanup()

	// pruneBlocksBelow caps its cutoff at the store's head (never prunes the block just written),
	// so block 1 needs a later block ahead of it before a prune can retire it.
	r1 := littCtxTestReceipt(t, 1, 0, [20]byte{}, [32]byte{}, 0)
	require.NoError(t, s.SetReceipts(newTestCtxAtHeight(1), 1, []receipthash.HashableReceipt{r1}))
	r2 := littCtxTestReceipt(t, 2, 0, [20]byte{}, [32]byte{}, 0)
	require.NoError(t, s.SetReceipts(newTestCtxAtHeight(2), 2, []receipthash.HashableReceipt{r2}))
	requireReceiptVersion(t, s, 2)

	require.NoError(t, s.pruneBlocksBelow(2))

	_, err := s.GetBlockStats(newTestCtxAtHeight(1), 1)
	require.ErrorIs(t, err, receiptdb.ErrNotFound)

	// The physical key is gone too, not merely masked by the floor check.
	_, getErr := s.index.Get(blockStatsKey(1))
	require.Error(t, getErr)

	// Block 2 is at the new floor and still has its stats.
	stats, err := s.GetBlockStats(newTestCtxAtHeight(2), 2)
	require.NoError(t, err)
	require.Equal(t, uint32(1), stats.TxCount)
}

// TestLittGetBlockStatsCorruptDataFails verifies an undecodable stats entry fails the read.
func TestLittGetBlockStatsCorruptDataFails(t *testing.T) {
	s, cleanup := setupLittCtxStore(t)
	defer cleanup()

	require.NoError(t, s.index.Set(blockStatsKey(1), []byte{0x01, 0x02}, dbtypes.WriteOptions{}))

	_, err := s.GetBlockStats(newTestCtxAtHeight(1), 1)
	require.Error(t, err)
	require.NotErrorIs(t, err, receiptdb.ErrNotFound)
}

// TestLittGetBlockStatsForEmptyBlockIsZero is the case an executed block with no transactions must still answer: a
// real block that happens to be empty, not a missing one.
func TestLittGetBlockStatsForEmptyBlockIsZero(t *testing.T) {
	s, cleanup := setupLittCtxStore(t)
	defer cleanup()

	require.NoError(t, s.SetReceipts(newTestCtxAtHeight(1), 1, nil))
	requireReceiptVersion(t, s, 1)

	stats, err := s.GetBlockStats(newTestCtxAtHeight(1), 1)
	require.NoError(t, err)
	require.Zero(t, stats.TotalGasUsed)
	require.Zero(t, stats.TxCount)
	require.Empty(t, stats.PricePercentiles)
}

func TestLittSetReceiptsRejectsBlockZero(t *testing.T) {
	s, cleanup := setupLittCtxStore(t)
	defer cleanup()

	require.ErrorContains(t, s.SetReceipts(newTestCtxAtHeight(0), 0, nil), "must be at least 1")
	require.Equal(t, uint64(0), s.LatestVersion())
}
