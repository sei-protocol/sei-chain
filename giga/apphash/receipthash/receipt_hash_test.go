package receipthash

import (
	"crypto/sha256"
	"testing"

	"github.com/ethereum/go-ethereum/common"
	"github.com/stretchr/testify/require"

	"github.com/sei-protocol/sei-chain/giga/apphash"
	"github.com/sei-protocol/sei-chain/sei-tendermint/libs/utils"
)

// receiptHashOf returns ComputeReceiptHash(), failing the test on an error.
func receiptHashOf(t *testing.T, receipts []HashableReceipt) apphash.ReceiptHash {
	t.Helper()

	receiptHash, err := ComputeReceiptHash(receipts)
	require.NoError(t, err)
	return receiptHash
}

func TestReceiptHashOfNoReceipts(t *testing.T) {
	require.Equal(t, computeReceiptHash(0, sha256.Sum256(nil)), receiptHashOf(t, nil))
	require.Equal(t, computeReceiptHash(0, sha256.Sum256(nil)), receiptHashOf(t, []HashableReceipt{}))
}

func TestReceiptHashCommitsToEveryField(t *testing.T) {
	original := receiptHashOf(t, specReceipts())

	mutations := map[string]func(receipts []HashableReceipt){
		"status": func(receipts []HashableReceipt) {
			receipts[1].Succeeded = true
		},
		"tx hash": func(receipts []HashableReceipt) {
			receipts[1].TxHash = repeatedHash(0xbc)
		},
		"block index": func(receipts []HashableReceipt) {
			receipts[1].BlockIndex = 1
		},
		"gas used": func(receipts []HashableReceipt) {
			receipts[1].GasUsed++
		},
		"log added": func(receipts []HashableReceipt) {
			receipts[1].Logs = append(receipts[1].Logs, HashableLog{})
		},
		"log removed": func(receipts []HashableReceipt) {
			receipts[0].Logs = receipts[0].Logs[:1]
		},
		"log order": func(receipts []HashableReceipt) {
			receipts[0].Logs[0], receipts[0].Logs[1] = receipts[0].Logs[1], receipts[0].Logs[0]
		},
		"log address": func(receipts []HashableReceipt) {
			receipts[0].Logs[0].Address = repeatedAddress(0x12)
		},
		"log topic": func(receipts []HashableReceipt) {
			receipts[0].Logs[0].Topics[0] = repeatedHash(0x23)
		},
		"zero topic added": func(receipts []HashableReceipt) {
			receipts[0].Logs[0].Topics = append(receipts[0].Logs[0].Topics, common.Hash{})
		},
		"log data": func(receipts []HashableReceipt) {
			receipts[0].Logs[0].Data[1] ^= 0x01
		},
		"log data truncated": func(receipts []HashableReceipt) {
			receipts[0].Logs[0].Data = receipts[0].Logs[0].Data[:1]
		},
		"receipt order": func(receipts []HashableReceipt) {
			receipts[0].TxHash, receipts[1].TxHash = receipts[1].TxHash, receipts[0].TxHash
		},
		"tx type": func(receipts []HashableReceipt) {
			receipts[1].TxType = 1
		},
		"from": func(receipts []HashableReceipt) {
			receipts[1].From = repeatedAddress(0x67)
		},
		"to": func(receipts []HashableReceipt) {
			receipts[1].To = utils.Some(repeatedAddress(0x56))
		},
		"to removed": func(receipts []HashableReceipt) {
			receipts[1].To = utils.None[common.Address]()
		},
		"zero address added as to": func(receipts []HashableReceipt) {
			receipts[2].To = utils.Some(common.Address{})
		},
		"contract address": func(receipts []HashableReceipt) {
			receipts[2].ContractAddress = utils.Some(repeatedAddress(0x78))
		},
		"contract address removed": func(receipts []HashableReceipt) {
			receipts[2].ContractAddress = utils.None[common.Address]()
		},
		"contract address moved to to": func(receipts []HashableReceipt) {
			receipts[2].To = receipts[2].ContractAddress
			receipts[2].ContractAddress = utils.None[common.Address]()
		},
		"effective gas price": func(receipts []HashableReceipt) {
			receipts[1].EffectiveGasPrice++
		},
		"vm error": func(receipts []HashableReceipt) {
			receipts[1].VMError = "execution reverteD"
		},
		"vm error added": func(receipts []HashableReceipt) {
			receipts[0].VMError = "out of gas"
		},
	}
	for name, mutate := range mutations {
		t.Run(name, func(t *testing.T) {
			receipts := specReceipts()
			mutate(receipts)
			require.NotEqual(t, original, receiptHashOf(t, receipts))
		})
	}

	t.Run("count", func(t *testing.T) {
		require.NotEqual(t, original, receiptHashOf(t, specReceipts()[:2]))
	})
}
