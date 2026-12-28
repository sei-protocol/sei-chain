package receipthash

import (
	"crypto/sha256"
	"math/big"
	"testing"

	"github.com/ethereum/go-ethereum/common"
	"github.com/stretchr/testify/require"

	"github.com/sei-protocol/sei-chain/sei-tendermint/libs/utils"
)

func TestReceiptHashOfNoReceipts(t *testing.T) {
	require.Equal(t, computeReceiptHash(0, sha256.Sum256(nil)), ComputeReceiptHash(nil))
	require.Equal(t, computeReceiptHash(0, sha256.Sum256(nil)), ComputeReceiptHash([]HashableReceipt{}))
}

func TestReceiptHashCommitsToEveryField(t *testing.T) {
	original := ComputeReceiptHash(specHashableReceipts())

	mutations := map[string]func(receipts []HashableReceipt){
		"status": func(receipts []HashableReceipt) {
			receipts[1].succeeded = true
		},
		"tx hash": func(receipts []HashableReceipt) {
			receipts[1].txHash = repeatedHash(0xbc)
		},
		"gas used": func(receipts []HashableReceipt) {
			receipts[1].gasUsed++
		},
		"log added": func(receipts []HashableReceipt) {
			receipts[1].logs = append(receipts[1].logs, HashableLog{})
		},
		"log removed": func(receipts []HashableReceipt) {
			receipts[0].logs = receipts[0].logs[:1]
		},
		"log order": func(receipts []HashableReceipt) {
			receipts[0].logs[0], receipts[0].logs[1] = receipts[0].logs[1], receipts[0].logs[0]
		},
		"log address": func(receipts []HashableReceipt) {
			receipts[0].logs[0].address = repeatedAddress(0x12)
		},
		"log topic": func(receipts []HashableReceipt) {
			receipts[0].logs[0].topics[0] = repeatedHash(0x23)
		},
		"zero topic added": func(receipts []HashableReceipt) {
			receipts[0].logs[0].topics = append(receipts[0].logs[0].topics, common.Hash{})
		},
		"log data": func(receipts []HashableReceipt) {
			receipts[0].logs[0].data[1] ^= 0x01
		},
		"log data truncated": func(receipts []HashableReceipt) {
			receipts[0].logs[0].data = receipts[0].logs[0].data[:1]
		},
		"receipt order": func(receipts []HashableReceipt) {
			receipts[0].txHash, receipts[1].txHash = receipts[1].txHash, receipts[0].txHash
		},
		"tx type": func(receipts []HashableReceipt) {
			receipts[1].txType = 1
		},
		"from": func(receipts []HashableReceipt) {
			receipts[1].from = repeatedAddress(0x67)
		},
		"to": func(receipts []HashableReceipt) {
			receipts[1].to = utils.Some(repeatedAddress(0x56))
		},
		"to removed": func(receipts []HashableReceipt) {
			receipts[1].to = utils.None[common.Address]()
		},
		"zero address added as to": func(receipts []HashableReceipt) {
			receipts[2].to = utils.Some(common.Address{})
		},
		"contract address": func(receipts []HashableReceipt) {
			receipts[2].contractAddress = utils.Some(repeatedAddress(0x78))
		},
		"contract address removed": func(receipts []HashableReceipt) {
			receipts[2].contractAddress = utils.None[common.Address]()
		},
		"contract address moved to to": func(receipts []HashableReceipt) {
			receipts[2].to = receipts[2].contractAddress
			receipts[2].contractAddress = utils.None[common.Address]()
		},
		"effective gas price": func(receipts []HashableReceipt) {
			receipts[1].effectiveGasPrice = big.NewInt(8)
		},
		"effective gas price above 64 bits": func(receipts []HashableReceipt) {
			receipts[1].effectiveGasPrice = new(big.Int).Lsh(big.NewInt(7), 64)
		},
	}
	for name, mutate := range mutations {
		t.Run(name, func(t *testing.T) {
			receipts := specHashableReceipts()
			mutate(receipts)
			require.NotEqual(t, original, ComputeReceiptHash(receipts))
		})
	}

	t.Run("count", func(t *testing.T) {
		require.NotEqual(t, original, ComputeReceiptHash(specHashableReceipts()[:2]))
	})
}
