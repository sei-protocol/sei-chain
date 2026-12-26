package littidx

import (
	"encoding/binary"
	"fmt"
	"math"
	"math/big"

	receipttypes "github.com/sei-protocol/sei-chain/sei-db/receipt_db/types"
)

const (
	blockStatsKeyPrefix = 's'
	// blockStatsV1 is the version of the block stats value encodeBlockStats() writes.
	blockStatsV1 = 1
	// blockStatsHeaderLen is the width of a block stats value ahead of its percentiles: version, TotalGasUsed,
	// TxCount, PricedGasUsed and the percentile count.
	blockStatsHeaderLen = versionLen + 8 + 4 + 8 + 2
	// percentileFixedPointLen is the width of an encoded receipttypes.PricePercentile.Percentile.
	percentileFixedPointLen = 4
	// priceLen is the width of an encoded receipttypes.PricePercentile.Price, the width of an effective gas
	// price in a receipt.
	priceLen = 12
)

func roundPercentile(p float64) int32 {
	return int32(math.Round(p * 100)) //nolint:gosec // percentiles are bounded to [0,100]
}

// blockStatsKey identifies blockNumber's stats entry in the pebble index, distinct from the 'm:'
// metadata keys and the 't' tag-index keys sharing that store.
func blockStatsKey(blockNumber uint64) []byte {
	key := make([]byte, 1+blockNumLen)
	key[0] = blockStatsKeyPrefix
	binary.BigEndian.PutUint64(key[1:], blockNumber)
	return key
}

// encodeBlockStats serializes stats as:
//
//	[version:1][TotalGasUsed:8][TxCount:4][PricedGasUsed:8][count:2]
//	  [count × (percentile × 100 rounded:4 signed, price:12)]
//
// Integers are big-endian. Every price must fit in 96 bits, as a receipt's effective gas price does.
func encodeBlockStats(stats receipttypes.BlockStats) []byte {
	buf := make([]byte, blockStatsHeaderLen+len(stats.PricePercentiles)*(percentileFixedPointLen+priceLen))
	buf[0] = blockStatsV1
	off := versionLen
	binary.BigEndian.PutUint64(buf[off:], stats.TotalGasUsed)
	off += 8
	binary.BigEndian.PutUint32(buf[off:], stats.TxCount)
	off += 4
	binary.BigEndian.PutUint64(buf[off:], stats.PricedGasUsed)
	off += 8
	//nolint:gosec // bounded by percentile config, never near 65536
	binary.BigEndian.PutUint16(buf[off:], uint16(len(stats.PricePercentiles)))
	off += 2
	for _, pp := range stats.PricePercentiles {
		//nolint:gosec // percentiles are bounded to [0,100]
		binary.BigEndian.PutUint32(buf[off:], uint32(roundPercentile(pp.Percentile)))
		off += percentileFixedPointLen
		pp.Price.FillBytes(buf[off : off+priceLen])
		off += priceLen
	}
	return buf
}

// decodeBlockStats deserializes a value encodeBlockStats() wrote. It returns an error for an unknown version or a
// length that does not match the percentile count.
func decodeBlockStats(bz []byte) (receipttypes.BlockStats, error) {
	if len(bz) < blockStatsHeaderLen {
		return receipttypes.BlockStats{}, fmt.Errorf("block stats value too short: %d bytes", len(bz))
	}
	if bz[0] != blockStatsV1 {
		return receipttypes.BlockStats{}, fmt.Errorf("unsupported block stats version %d", bz[0])
	}
	var stats receipttypes.BlockStats
	off := versionLen
	stats.TotalGasUsed = binary.BigEndian.Uint64(bz[off:])
	off += 8
	stats.TxCount = binary.BigEndian.Uint32(bz[off:])
	off += 4
	stats.PricedGasUsed = binary.BigEndian.Uint64(bz[off:])
	off += 8
	count := int(binary.BigEndian.Uint16(bz[off:]))
	off += 2
	if want := blockStatsHeaderLen + count*(percentileFixedPointLen+priceLen); len(bz) != want {
		return receipttypes.BlockStats{}, fmt.Errorf(
			"block stats value has %d bytes, want %d for %d percentiles", len(bz), want, count)
	}
	if count == 0 {
		return stats, nil
	}
	stats.PricePercentiles = make([]receipttypes.PricePercentile, count)
	for i := range stats.PricePercentiles {
		//nolint:gosec // round-trips a value this package encoded
		fixedPoint := int32(binary.BigEndian.Uint32(bz[off:]))
		off += percentileFixedPointLen
		price := new(big.Int).SetBytes(bz[off : off+priceLen])
		off += priceLen
		stats.PricePercentiles[i] = receipttypes.PricePercentile{
			Percentile: float64(fixedPoint) / 100,
			Price:      price,
		}
	}
	return stats, nil
}
