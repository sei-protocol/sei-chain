package rpc

import (
	"encoding/json"
	"math"
	"strings"
	"testing"

	"github.com/ethereum/go-ethereum/common"
	"github.com/stretchr/testify/require"

	receipttypes "github.com/sei-protocol/sei-chain/sei-db/receipt_db/types"
	evmtypes "github.com/sei-protocol/sei-chain/x/evm/types"
)

// TestAppendReceiptJSONMatchesEncodeReceipt pins the direct encoding to the JSON encoding of
// encodeReceipt's result, byte for byte.
func TestAppendReceiptJSONMatchesEncodeReceipt(t *testing.T) {
	hash := common.HexToHash("0x1234")
	blockHash := common.HexToHash("0xabcd")
	address := "0x00000000000000000000000000000000DeaDBeef"
	topic := common.HexToHash("0xfeed").Hex()
	fullBloom := make([]byte, 256)
	for i := range fullBloom {
		fullBloom[i] = byte(i)
	}

	for _, tc := range []struct {
		name   string
		stored *evmtypes.Receipt
	}{
		{name: "zero receipt", stored: &evmtypes.Receipt{}},
		{name: "contract creation", stored: &evmtypes.Receipt{ContractAddress: address, From: address, Status: 1}},
		{name: "largest quantities", stored: &evmtypes.Receipt{
			TxType: math.MaxUint32, CumulativeGasUsed: math.MaxUint64, GasUsed: math.MaxUint64,
			EffectiveGasPrice: math.MaxUint64, BlockNumber: math.MaxUint64, TransactionIndex: math.MaxUint32,
			Status: math.MaxUint32,
		}},
		{name: "logs", stored: &evmtypes.Receipt{
			TxType: 2, BlockNumber: 9, TransactionIndex: 3, From: address, To: address, LogsBloom: fullBloom,
			Logs: []*evmtypes.Log{
				{Address: address, Topics: []string{topic, topic}, Data: []byte{1, 2, 3}, Index: 7},
				nil,
				{Address: address, Index: 8},
			},
		}},
		{name: "only nil logs", stored: &evmtypes.Receipt{Logs: []*evmtypes.Log{nil, nil}}},
		{name: "short bloom", stored: &evmtypes.Receipt{LogsBloom: []byte{0xff, 0x01}}},
		{name: "malformed stored hex", stored: &evmtypes.Receipt{
			From: "zz", To: "abc", ContractAddress: strings.Repeat("f", 50),
			Logs: []*evmtypes.Log{{Address: "0x", Topics: []string{"", "0xzz", strings.Repeat("a", 70)}}},
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			want, err := json.Marshal(encodeReceipt(hash, tc.stored, blockHash))
			require.NoError(t, err)
			require.Equal(t, string(want), string(appendReceiptJSON(nil, hash, tc.stored, blockHash)))

			records := []receipttypes.ReceiptRecord{{TxHash: hash, Receipt: tc.stored}, {TxHash: hash, Receipt: tc.stored}}
			require.Equal(t, "["+string(want)+","+string(want)+"]", string(appendBlockReceiptsJSON(nil, records, blockHash)))
			require.GreaterOrEqual(t, blockReceiptsJSONLen(records), 2*len(want)+3)
		})
	}
	require.Equal(t, "[]", string(appendBlockReceiptsJSON(nil, nil, blockHash)))
}
