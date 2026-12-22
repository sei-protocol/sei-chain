package receipthash

import (
	"fmt"
	"math/big"
	"math/rand"
	"testing"

	"github.com/ethereum/go-ethereum/common"
	"github.com/stretchr/testify/require"

	"github.com/sei-protocol/sei-chain/sei-tendermint/libs/utils"
)

func TestProofsRecomputeReceiptHash(t *testing.T) {
	rng := rand.New(rand.NewSource(3))
	for count := 0; count <= 17; count++ {
		receipts := randomHashableReceipts(rng, count)
		t.Run(fmt.Sprintf("count %d", count), func(t *testing.T) {
			requireProofsRecomputeReceiptHash(t, receipts)
		})
	}
}

// requireProofsRecomputeReceiptHash requires the proof of every receipt and log of a block to recompute the block's
// receipt hash, and to report the fields it proves.
func requireProofsRecomputeReceiptHash(t *testing.T, receipts []HashableReceipt) {
	t.Helper()

	receiptHash := ComputeReceiptHash(receipts)
	for i, receipt := range receipts {
		proof, err := BuildReceiptProof(receipts, i)
		require.NoError(t, err, "receipt %d", i)
		proofHash, err := proof.ComputeReceiptHash()
		require.NoError(t, err, "receipt %d", i)
		require.Equal(t, receiptHash, proofHash, "receipt %d", i)
		require.Equal(t, receipt.txHash, proof.TxHash())
		require.Equal(t, receipt.succeeded, proof.Succeeded())
		require.Equal(t, receipt.gasUsed, proof.GasUsed())
		require.Equal(t, uint64(len(receipt.logs)), proof.LogCount())
		require.Equal(t, uint64(i), proof.Index()) //nolint:gosec // G115 - a slice index is never negative
		require.Equal(t, receipt.txType, proof.TxType())
		require.Equal(t, receipt.from, proof.From())
		require.Equal(t, receipt.to, proof.To())
		require.Equal(t, receipt.contractAddress, proof.ContractAddress())
		require.Equal(t, receipt.effectiveGasPrice, proof.EffectiveGasPrice())

		for j, log := range receipt.logs {
			logProof, err := BuildLogProof(receipts, i, j)
			require.NoError(t, err, "receipt %d log %d", i, j)
			logProofHash, err := logProof.ComputeReceiptHash()
			require.NoError(t, err, "receipt %d log %d", i, j)
			require.Equal(t, receiptHash, logProofHash, "receipt %d log %d", i, j)
			require.Equal(t, log.address, logProof.Address())
			require.Equal(t, log.topics, logProof.Topics())
			require.Equal(t, log.data, logProof.Data())
			require.Equal(t, uint64(j), logProof.LogIndex()) //nolint:gosec // G115 - a slice index
			require.Equal(t, receipt.txHash, logProof.TxHash())
			require.Equal(t, uint64(i), logProof.ReceiptIndex()) //nolint:gosec // G115 - a slice index
			require.Equal(t, receipt.succeeded, logProof.Succeeded())
			require.Equal(t, receipt.gasUsed, logProof.GasUsed())
			require.Equal(t, uint64(len(receipt.logs)), logProof.ReceiptLogCount())
			require.Equal(t, receipt.txType, logProof.TxType())
			require.Equal(t, receipt.from, logProof.From())
			require.Equal(t, receipt.to, logProof.To())
			require.Equal(t, receipt.contractAddress, logProof.ContractAddress())
			require.Equal(t, receipt.effectiveGasPrice, logProof.EffectiveGasPrice())
		}
	}
}

// receiptMutations change one field of the receipt a proof holds.
var receiptMutations = map[string]func(receipt *HashableReceipt){
	"status":   func(receipt *HashableReceipt) { receipt.succeeded = !receipt.succeeded },
	"tx hash":  func(receipt *HashableReceipt) { receipt.txHash[0] ^= 0x01 },
	"gas used": func(receipt *HashableReceipt) { receipt.gasUsed++ },
	"tx type":  func(receipt *HashableReceipt) { receipt.txType++ },
	"from":     func(receipt *HashableReceipt) { receipt.from[0] ^= 0x01 },
	"to":       func(receipt *HashableReceipt) { receipt.to = utils.None[common.Address]() },
	"contract address": func(receipt *HashableReceipt) {
		receipt.contractAddress = utils.Some(common.Address{})
	},
	"effective gas price": func(receipt *HashableReceipt) {
		receipt.effectiveGasPrice = new(big.Int).Add(receipt.effectiveGasPrice, big.NewInt(1))
	},
}

func TestReceiptProofCommitsToEveryField(t *testing.T) {
	receipts := specHashableReceipts()
	receiptHash := ComputeReceiptHash(receipts)

	mutations := map[string]func(proof *ReceiptProof){
		"log count": func(proof *ReceiptProof) { proof.logCount++ },
		"logs root": func(proof *ReceiptProof) { proof.logsRoot[0] ^= 0x01 },
		"index":     func(proof *ReceiptProof) { proof.index = 1 },
		"sibling":   func(proof *ReceiptProof) { proof.siblings[0][0] ^= 0x01 },
	}
	for name, mutate := range receiptMutations {
		mutations[name] = func(proof *ReceiptProof) { mutate(&proof.receipt) }
	}
	for name, mutate := range mutations {
		t.Run(name, func(t *testing.T) {
			proof, err := BuildReceiptProof(receipts, 0)
			require.NoError(t, err)
			mutate(proof)
			hash, err := proof.ComputeReceiptHash()
			if err == nil {
				// A mutation that changes how many siblings the proof needs is rejected instead.
				require.NotEqual(t, receiptHash, hash)
			}
		})
	}
}

func TestLogProofCommitsToEveryField(t *testing.T) {
	receipts := specHashableReceipts()
	receiptHash := ComputeReceiptHash(receipts)

	mutations := map[string]func(proof *LogProof){
		"address":          func(proof *LogProof) { proof.address[0] ^= 0x01 },
		"topic":            func(proof *LogProof) { proof.topics[0][0] ^= 0x01 },
		"zero topic added": func(proof *LogProof) { proof.topics = append(proof.topics, common.Hash{}) },
		"data":             func(proof *LogProof) { proof.data[0] ^= 0x01 },
		"log index":        func(proof *LogProof) { proof.logIndex = 1 },
		"log sibling":      func(proof *LogProof) { proof.logSiblings[0][0] ^= 0x01 },
		"receipt index":    func(proof *LogProof) { proof.receiptIndex = 1 },
		"receipt sibling":  func(proof *LogProof) { proof.receiptSiblings[0][0] ^= 0x01 },
	}
	for name, mutate := range receiptMutations {
		mutations[name] = func(proof *LogProof) { mutate(&proof.receipt) }
	}
	for name, mutate := range mutations {
		t.Run(name, func(t *testing.T) {
			proof, err := BuildLogProof(receipts, 0, 0)
			require.NoError(t, err)
			mutate(proof)
			hash, err := proof.ComputeReceiptHash()
			if err == nil {
				// A mutation that changes how many siblings the proof needs is rejected instead.
				require.NotEqual(t, receiptHash, hash)
			}
		})
	}
}

func TestBuildProofsRejectOutOfRangeIndices(t *testing.T) {
	receipts := specHashableReceipts()
	for _, index := range []int{-1, len(receipts)} {
		_, err := BuildReceiptProof(receipts, index)
		require.Error(t, err, "receipt %d", index)
		_, err = BuildLogProof(receipts, index, 0)
		require.Error(t, err, "receipt %d", index)
	}
	for _, logIndex := range []int{-1, len(receipts[0].logs)} {
		_, err := BuildLogProof(receipts, 0, logIndex)
		require.Error(t, err, "log %d", logIndex)
	}
	_, err := BuildLogProof(receipts, 1, 0)
	require.Error(t, err, "receipt without logs")
}

func TestZeroProofsDoNotPanic(t *testing.T) {
	var proof ReceiptProof
	_, err := proof.ComputeReceiptHash()
	require.Error(t, err)
	var logProof LogProof
	_, err = logProof.ComputeReceiptHash()
	require.Error(t, err)
}
