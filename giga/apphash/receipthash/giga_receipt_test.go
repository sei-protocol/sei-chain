package receipthash

import (
	"testing"

	"github.com/ethereum/go-ethereum/common"
	ethtypes "github.com/ethereum/go-ethereum/core/types"
	"github.com/stretchr/testify/require"
)

func TestNewGigaReceiptsPlacesEachReceiptInItsBlock(t *testing.T) {
	spec := specHashableReceipts()

	placed, err := NewGigaReceipts(7, spec)
	require.NoError(t, err)
	// The receipts use 21000, 250000 and 50000 gas, and emit 2, 0 and 1 logs.
	require.Equal(t, []GigaReceipt{
		{Receipt: spec[0], BlockNumber: 7, TransactionIndex: 0, CumulativeGasUsed: 21000},
		{Receipt: spec[1], BlockNumber: 7, TransactionIndex: 1, CumulativeGasUsed: 271000, FirstLogIndex: 2},
		{Receipt: spec[2], BlockNumber: 7, TransactionIndex: 2, CumulativeGasUsed: 321000, FirstLogIndex: 2},
	}, placed)
}

func TestNewGigaReceiptsOfAnEmptyBlock(t *testing.T) {
	placed, err := NewGigaReceipts(7, nil)
	require.NoError(t, err)
	require.Empty(t, placed)
}

// A block's receipts, serialized and deserialized, place in the block exactly as the originals do.
func TestGigaReceiptsRoundTripThroughSerialization(t *testing.T) {
	blocks := append([][]HashableReceipt{specHashableReceipts()}, randomBlocks(8)...)
	for i, receipts := range blocks {
		blockNumber := uint64(1000 + i) //nolint:gosec // G115 - small test values
		want, err := NewGigaReceipts(blockNumber, receipts)
		require.NoError(t, err, "block %d", i)

		decoded, err := DeserializeReceipts(SerializeReceipts(receipts))
		require.NoError(t, err, "block %d", i)
		got, err := NewGigaReceipts(blockNumber, decoded)
		require.NoError(t, err, "block %d", i)
		require.Equal(t, want, got, "block %d", i)
	}
}

func TestConvertToEthLogsNumbersLogsAcrossTheBlock(t *testing.T) {
	placed, err := NewGigaReceipts(7, specHashableReceipts())
	require.NoError(t, err)
	log0, log1 := specHashableLogs()

	require.Equal(t, []*ethtypes.Log{
		{
			Address:     log0.Address(),
			Topics:      log0.Topics(),
			Data:        log0.Data(),
			BlockNumber: 7,
			TxHash:      repeatedHash(0xaa),
			TxIndex:     0,
			Index:       0,
		},
		{
			Address:     log1.Address(),
			Topics:      log1.Topics(),
			Data:        log1.Data(),
			BlockNumber: 7,
			TxHash:      repeatedHash(0xaa),
			TxIndex:     0,
			Index:       1,
		},
	}, ConvertToEthLogs(&placed[0]))
	require.Empty(t, ConvertToEthLogs(&placed[1]))
	require.Equal(t, []*ethtypes.Log{
		{
			Address:     log1.Address(),
			Topics:      log1.Topics(),
			Data:        log1.Data(),
			BlockNumber: 7,
			TxHash:      repeatedHash(0xcc),
			TxIndex:     2,
			Index:       2,
		},
	}, ConvertToEthLogs(&placed[2]))
	for _, receipt := range placed {
		for _, log := range ConvertToEthLogs(&receipt) {
			require.Equal(t, common.Hash{}, log.BlockHash)
		}
	}
}
