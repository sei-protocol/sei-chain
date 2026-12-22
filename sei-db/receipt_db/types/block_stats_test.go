package types

import (
	"math/big"
	"testing"

	"github.com/stretchr/testify/require"
)

// TestBlockStatsPriceAtIsPerEntryNotPositional verifies a percentile lookup matches by value,
// not position, so a miss is always a clean miss.
func TestBlockStatsPriceAtIsPerEntryNotPositional(t *testing.T) {
	stats := BlockStats{PricePercentiles: []PricePercentile{
		{Percentile: 25, Price: big.NewInt(111)},
		{Percentile: 75, Price: big.NewInt(333)},
	}}

	got, ok := stats.PriceAt(25)
	require.True(t, ok)
	require.Equal(t, big.NewInt(111), got)

	got, ok = stats.PriceAt(75)
	require.True(t, ok)
	require.Equal(t, big.NewInt(333), got)

	// 50 was never stored (e.g. config changed): a miss, not a value borrowed from a neighboring slot.
	_, ok = stats.PriceAt(50)
	require.False(t, ok)

	// An empty list (no priced tx at all) misses every request, never panics.
	_, ok = BlockStats{}.PriceAt(50)
	require.False(t, ok)
}
