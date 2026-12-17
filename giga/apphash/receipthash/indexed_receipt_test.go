package receipthash

import (
	"testing"

	abevm "github.com/sei-protocol/sei-chain/sei-tendermint/autobahn/evm"

	"github.com/ethereum/go-ethereum/common"
	ethtypes "github.com/ethereum/go-ethereum/core/types"
	"github.com/stretchr/testify/require"
)

func TestNewIndexedReceiptsIndexesEachReceiptWithinItsBlock(t *testing.T) {
	spec := specHashableReceipts()

	indexed, err := NewIndexedReceipts(7, spec)
	require.NoError(t, err)
	// The receipts use 21000, 250000 and 50000 gas, and emit 2, 0 and 1 logs.
	require.Equal(t, []IndexedReceipt{
		{Receipt: spec[0], BlockNumber: 7, TransactionIndex: 0, CumulativeGasUsed: 21000},
		{Receipt: spec[1], BlockNumber: 7, TransactionIndex: 1, CumulativeGasUsed: 271000, FirstLogIndex: 2},
		{Receipt: spec[2], BlockNumber: 7, TransactionIndex: 2, CumulativeGasUsed: 321000, FirstLogIndex: 2},
	}, indexed)
}

func TestNewIndexedReceiptsOfAnEmptyBlock(t *testing.T) {
	indexed, err := NewIndexedReceipts(7, nil)
	require.NoError(t, err)
	require.Empty(t, indexed)
}

// A block's receipts, serialized and deserialized, index exactly as the originals do.
func TestIndexedReceiptsRoundTripThroughSerialization(t *testing.T) {
	blocks := append([][]HashableReceipt{specHashableReceipts()}, randomBlocks(8)...)
	for i, receipts := range blocks {
		blockNumber := abevm.EvmHeight(1000 + i) //nolint:gosec // G115 - small test values
		want, err := NewIndexedReceipts(blockNumber, receipts)
		require.NoError(t, err, "block %d", i)

		decoded, err := DeserializeReceipts(SerializeReceipts(receipts))
		require.NoError(t, err, "block %d", i)
		got, err := NewIndexedReceipts(blockNumber, decoded)
		require.NoError(t, err, "block %d", i)
		require.Equal(t, want, got, "block %d", i)
	}
}

func TestConvertToEthLogsNumbersLogsAcrossTheBlock(t *testing.T) {
	indexed, err := NewIndexedReceipts(7, specHashableReceipts())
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
	}, ConvertToEthLogs(&indexed[0]))
	require.Empty(t, ConvertToEthLogs(&indexed[1]))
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
	}, ConvertToEthLogs(&indexed[2]))
	for _, receipt := range indexed {
		for _, log := range ConvertToEthLogs(&receipt) {
			require.Equal(t, common.Hash{}, log.BlockHash)
		}
	}
}
