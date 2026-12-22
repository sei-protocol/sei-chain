package littidx

import (
	"math/big"
	"testing"

	"github.com/stretchr/testify/require"

	receipttypes "github.com/sei-protocol/sei-chain/sei-db/receipt_db/types"
)

func TestEncodeDecodeBlockStatsRoundTrip(t *testing.T) {
	widest := new(big.Int).Sub(new(big.Int).Lsh(big.NewInt(1), 8*priceLen), big.NewInt(1))
	cases := []struct {
		name  string
		stats receipttypes.BlockStats
	}{
		{
			name: "typical",
			stats: receipttypes.BlockStats{
				TotalGasUsed:  1234,
				TxCount:       7,
				PricedGasUsed: 900,
				PricePercentiles: []receipttypes.PricePercentile{
					{Percentile: 0, Price: big.NewInt(10)},
					{Percentile: 12.5, Price: big.NewInt(20)},
					{Percentile: 100, Price: big.NewInt(30)},
				},
			},
		},
		{
			name: "a price wider than 64 bits",
			stats: receipttypes.BlockStats{
				TotalGasUsed:     21_000,
				TxCount:          1,
				PricedGasUsed:    21_000,
				PricePercentiles: []receipttypes.PricePercentile{{Percentile: 50, Price: widest}},
			},
		},
		{
			name:  "no priced tx",
			stats: receipttypes.BlockStats{TotalGasUsed: 500, TxCount: 3},
		},
		{
			name:  "empty block",
			stats: receipttypes.BlockStats{},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := decodeBlockStats(encodeBlockStats(tc.stats))
			require.NoError(t, err)
			require.Equal(t, tc.stats, got)
		})
	}
}

// TestDecodeBlockStatsRejectsMalformedInput verifies a short, long or unknown-version value errors rather than
// decoding into a wrong one.
func TestDecodeBlockStatsRejectsMalformedInput(t *testing.T) {
	valid := encodeBlockStats(receipttypes.BlockStats{
		TotalGasUsed:     1,
		PricePercentiles: []receipttypes.PricePercentile{{Percentile: 50, Price: big.NewInt(1)}},
	})

	_, err := decodeBlockStats(nil)
	require.Error(t, err)

	_, err = decodeBlockStats(valid[:len(valid)-1])
	require.Error(t, err)

	_, err = decodeBlockStats(append(valid, 0x00))
	require.Error(t, err)

	unknownVersion := append([]byte(nil), valid...)
	unknownVersion[0] = blockStatsV1 + 1
	_, err = decodeBlockStats(unknownVersion)
	require.ErrorContains(t, err, "unsupported block stats version")
}
