package receipthash

import (
	"testing"

	"github.com/ethereum/go-ethereum/common"
	ethtypes "github.com/ethereum/go-ethereum/core/types"
	"github.com/stretchr/testify/require"
)

func TestNewIndexedReceiptsIndexesEachReceiptWithinItsBlock(t *testing.T) {
	spec := specHashableReceipts()

	indexed, err := NewIndexedReceipts(7, spec)
	require.NoError(t, err)
	log0, log1 := specHashableLogs()
	// The receipts use 21000, 250000 and 50000 gas, and emit logs 0 and 1, no logs, and log 1.
	require.Equal(t, []IndexedReceipt{
		{
			Receipt:           spec[0],
			BlockNumber:       7,
			TransactionIndex:  0,
			CumulativeGasUsed: 21000,
			LogsBloom:         gethLogsBloom(log0, log1),
		},
		{Receipt: spec[1], BlockNumber: 7, TransactionIndex: 1, CumulativeGasUsed: 271000, FirstLogIndex: 2},
		{
			Receipt:           spec[2],
			BlockNumber:       7,
			TransactionIndex:  2,
			CumulativeGasUsed: 321000,
			FirstLogIndex:     2,
			LogsBloom:         gethLogsBloom(log1),
		},
	}, indexed)
}

func TestNewIndexedReceiptCarriesItsPlaceAndTheBloomOfItsLogs(t *testing.T) {
	spec := specHashableReceipts()
	log0, log1 := specHashableLogs()

	require.Equal(t, IndexedReceipt{
		Receipt:           spec[0],
		BlockNumber:       7,
		TransactionIndex:  3,
		CumulativeGasUsed: 90000,
		FirstLogIndex:     5,
		LogsBloom:         gethLogsBloom(log0, log1),
	}, NewIndexedReceipt(spec[0], 7, 3, 90000, 5))
}

// gethLogsBloom returns the bloom that go-ethereum computes for a receipt with the given logs.
func gethLogsBloom(logs ...HashableLog) ethtypes.Bloom {
	ethLogs := make([]*ethtypes.Log, len(logs))
	for i := range logs {
		ethLogs[i] = &ethtypes.Log{Address: logs[i].Address(), Topics: logs[i].Topics()}
	}
	return ethtypes.CreateBloom(&ethtypes.Receipt{Logs: ethLogs})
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
		blockNumber := uint64(1000 + i) //nolint:gosec // G115 - small test values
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
