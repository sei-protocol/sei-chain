package types

import "math/big"

// PricePercentile is one gas-weighted effective gas price percentile of a block's priced receipts.
type PricePercentile struct {
	// The percentile, matched exactly against a request with no rounding or interpolation.
	Percentile float64
	// The effective gas price at Percentile.
	Price *big.Int
}

// BlockStats is the block-level aggregate of a block's receipts.
type BlockStats struct {
	// The gas used by every receipt in the block.
	TotalGasUsed uint64
	// The number of receipts in the block.
	TxCount uint32
	// The gas used by the receipts with a nonzero effective gas price, the weight PricePercentiles is taken over.
	PricedGasUsed uint64
	// The price percentiles, sorted ascending by Percentile. Empty when no receipt has a nonzero price.
	PricePercentiles []PricePercentile
}

// PriceAt returns the stored price for percentile p and whether it was found. A near miss (50.004 against a
// stored 50) is a miss.
func (s BlockStats) PriceAt(p float64) (*big.Int, bool) {
	for _, pp := range s.PricePercentiles {
		if pp.Percentile == p {
			return pp.Price, true
		}
	}
	return nil, false
}
