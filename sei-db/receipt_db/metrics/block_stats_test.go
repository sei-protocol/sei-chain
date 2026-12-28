package metrics

import (
	"math/big"
	"testing"

	"github.com/ethereum/go-ethereum/common"
	"github.com/stretchr/testify/require"

	"github.com/sei-protocol/sei-chain/giga/apphash/receipthash"
	"github.com/sei-protocol/sei-chain/sei-tendermint/libs/utils"
)

// pricedReceipts returns block 1 holding one receipt per entry of gasUsed, each paying the price at the same position
// of effectiveGasPrices.
func pricedReceipts(t *testing.T, gasUsed []uint64, effectiveGasPrices []int64) []receipthash.IndexedReceipt {
	t.Helper()
	receipts := make([]receipthash.HashableReceipt, len(gasUsed))
	for i := range gasUsed {
		var err error
		receipts[i], err = receipthash.NewHashableReceipt(
			true,
			common.BigToHash(big.NewInt(int64(i+1))),
			gasUsed[i],
			0,
			common.HexToAddress("0xf1"),
			utils.Some(common.HexToAddress("0xc1")),
			utils.None[common.Address](),
			big.NewInt(effectiveGasPrices[i]),
			nil,
		)
		require.NoError(t, err)
	}
	indexed, err := receipthash.NewIndexedReceipts(1, receipts)
	require.NoError(t, err)
	return indexed
}

func TestComputeIndexedBlockStatsAggregatesGasAndReward(t *testing.T) {
	// The third receipt paid no price, so it counts toward TotalGasUsed but not toward the reward.
	receipts := pricedReceipts(t, []uint64{10, 20, 5, 30}, []int64{107, 307, 0, 207})
	stats := ComputeIndexedBlockStats(receipts, big.NewInt(7), []float64{0, 50, 100})

	require.Equal(t, uint64(10+20+5+30), stats.TotalGasUsed)
	require.Equal(t, uint32(4), stats.TxCount)
	require.Equal(t, uint64(10+20+30), stats.RewardGasUsed)
	require.Len(t, stats.RewardPercentiles, 3)

	lowest, ok := stats.RewardAt(0)
	require.True(t, ok)
	require.Equal(t, uint64(100), lowest)

	highest, ok := stats.RewardAt(100)
	require.True(t, ok)
	require.Equal(t, uint64(300), highest)
}

func TestComputeIndexedBlockStatsNoRewardEligibleReceipts(t *testing.T) {
	receipts := pricedReceipts(t, []uint64{10, 20}, []int64{0, 0})
	stats := ComputeIndexedBlockStats(receipts, nil, DefaultRewardPercentiles)

	require.Equal(t, uint64(30), stats.TotalGasUsed)
	require.Equal(t, uint32(2), stats.TxCount)
	require.Equal(t, uint64(0), stats.RewardGasUsed)
	require.Empty(t, stats.RewardPercentiles)
}
