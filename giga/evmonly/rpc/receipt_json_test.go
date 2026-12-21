package rpc

import (
	"encoding/json"
	"math"
	"math/big"
	"testing"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
	ethtypes "github.com/ethereum/go-ethereum/core/types"
	"github.com/stretchr/testify/require"

	"github.com/sei-protocol/sei-chain/giga/apphash/receipthash"
	"github.com/sei-protocol/sei-chain/sei-tendermint/libs/utils"
)

// decodeReceipt decodes a receipt as eth_getTransactionReceipt encodes it.
func decodeReceipt(t *testing.T, encoded json.RawMessage) *ethtypes.Receipt {
	t.Helper()
	receipt := new(ethtypes.Receipt)
	require.NoError(t, json.Unmarshal(encoded, receipt))
	return receipt
}

// reflectedReceiptJSON returns what encoding/json makes of receipt, held by the block with blockHash, when
// given its fields as go-ethereum types: the encoding eth_getTransactionReceipt has to keep.
func reflectedReceiptJSON(t *testing.T, receipt *receipthash.IndexedReceipt, blockHash common.Hash) string {
	t.Helper()
	logs := receipthash.ConvertToEthLogs(receipt)
	for _, log := range logs {
		log.BlockHash = blockHash
	}
	var status uint64
	if receipt.Receipt.Succeeded() {
		status = ethtypes.ReceiptStatusSuccessful
	}
	optional := func(address utils.Option[common.Address]) *common.Address {
		if got, ok := address.Get(); ok {
			return &got
		}
		return nil
	}
	encoded, err := json.Marshal(map[string]any{
		"blockHash":         blockHash,
		"blockNumber":       hexutil.Uint64(receipt.BlockNumber),
		"contractAddress":   optional(receipt.Receipt.ContractAddress()),
		"cumulativeGasUsed": hexutil.Uint64(receipt.CumulativeGasUsed),
		"effectiveGasPrice": (*hexutil.Big)(receipt.Receipt.EffectiveGasPrice()),
		"from":              receipt.Receipt.From(),
		"gasUsed":           hexutil.Uint64(receipt.Receipt.GasUsed()),
		"logs":              logs,
		"logsBloom":         receipt.LogsBloom,
		"status":            hexutil.Uint64(status),
		"to":                optional(receipt.Receipt.To()),
		"transactionHash":   receipt.Receipt.TxHash(),
		"transactionIndex":  hexutil.Uint64(receipt.TransactionIndex),
		"type":              hexutil.Uint64(receipt.Receipt.TxType()),
	})
	require.NoError(t, err)
	return string(encoded)
}

func TestEncodeReceiptMatchesReflectedEncoding(t *testing.T) {
	blockHash := common.HexToHash("0xabcd")
	address := common.HexToAddress("0x00000000000000000000000000000000DeaDBeef")
	topic := common.HexToHash("0xfeed")
	maxPrice := new(big.Int).Sub(new(big.Int).Lsh(big.NewInt(1), 96), big.NewInt(1))
	newLog := func(topics []common.Hash, data []byte) receipthash.HashableLog {
		log, err := receipthash.NewHashableLog(address, topics, data)
		require.NoError(t, err)
		return log
	}
	newReceipt := func(
		succeeded bool, gasUsed uint64, txType uint8, to, created utils.Option[common.Address], price *big.Int,
		logs ...receipthash.HashableLog,
	) receipthash.HashableReceipt {
		receipt, err := receipthash.NewHashableReceipt(succeeded, common.HexToHash("0x1234"), gasUsed, txType,
			address, to, created, price, logs)
		require.NoError(t, err)
		return receipt
	}
	none := utils.None[common.Address]()

	for _, tc := range []struct {
		name    string
		receipt receipthash.IndexedReceipt
	}{
		{name: "zero receipt"},
		{
			name:    "failed call",
			receipt: receipthash.NewIndexedReceipt(newReceipt(false, 21_000, 0, utils.Some(address), none, new(big.Int)), 9, 0, 21_000, 0),
		},
		{
			name:    "contract creation",
			receipt: receipthash.NewIndexedReceipt(newReceipt(true, 53_000, 2, none, utils.Some(address), big.NewInt(1e9)), 9, 1, 74_000, 0),
		},
		{
			name: "largest quantities",
			receipt: receipthash.NewIndexedReceipt(
				newReceipt(true, math.MaxUint64, math.MaxUint8, utils.Some(address), utils.Some(address), maxPrice,
					newLog([]common.Hash{topic, topic, topic, topic}, []byte{0xff})),
				math.MaxUint64, math.MaxUint32, math.MaxUint64, math.MaxUint32),
		},
		{
			name: "logs",
			receipt: receipthash.NewIndexedReceipt(
				newReceipt(true, 60_000, 2, utils.Some(address), none, big.NewInt(17),
					newLog([]common.Hash{topic, blockHash}, []byte{1, 2, 3}),
					newLog(nil, nil),
					newLog([]common.Hash{}, []byte{}),
					newLog([]common.Hash{topic}, make([]byte, 96))),
				9, 3, 81_000, 7),
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			want := reflectedReceiptJSON(t, &tc.receipt, blockHash)

			got := encodeReceipt(&tc.receipt, blockHash)
			require.Equal(t, want, string(got))
			require.LessOrEqual(t, len(got), receiptJSONLen(&tc.receipt))

			pair := []receipthash.IndexedReceipt{tc.receipt, tc.receipt}
			require.Equal(t, "["+want+","+want+"]", string(encodeBlockReceipts(pair, blockHash)))
		})
	}
	require.Equal(t, "[]", string(encodeBlockReceipts(nil, blockHash)))
}
