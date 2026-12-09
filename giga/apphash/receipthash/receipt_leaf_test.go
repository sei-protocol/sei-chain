package receipthash

import (
	"bytes"
	"math/rand"
	"testing"

	"github.com/ethereum/go-ethereum/common"
	"github.com/stretchr/testify/require"

	"github.com/sei-protocol/sei-chain/sei-tendermint/libs/utils"
)

// randomReceipts returns count random receipts with strictly increasing block indices, leaving random gaps for
// rejected transactions. About a quarter of them create a contract and have no recipient.
func randomReceipts(rng *rand.Rand, count int) []HashableReceipt {
	receipts := make([]HashableReceipt, 0, count)
	blockIndex := uint32(rng.Intn(3)) //nolint:gosec // G115 - small test values
	for range count {
		receipt := HashableReceipt{
			Succeeded:         rng.Intn(2) == 1,
			TxHash:            randomHash(rng),
			BlockIndex:        blockIndex,
			GasUsed:           rng.Uint64() >> rng.Intn(64),
			Logs:              randomLogs(rng, rng.Intn(5)),
			TxType:            uint8(rng.Intn(5)), //nolint:gosec // G115 - small test values
			From:              randomAddress(rng),
			EffectiveGasPrice: rng.Uint64() >> rng.Intn(64),
		}
		if rng.Intn(4) == 0 {
			receipt.ContractAddress = utils.Some(randomAddress(rng))
		} else {
			receipt.To = utils.Some(randomAddress(rng))
		}
		if !receipt.Succeeded {
			vmError := make([]byte, rng.Intn(40))
			for i := range vmError {
				vmError[i] = byte('a' + rng.Intn(26))
			}
			receipt.VMError = string(vmError)
		}
		receipts = append(receipts, receipt)
		blockIndex += 1 + uint32(rng.Intn(3)) //nolint:gosec // G115 - small test values
	}
	return receipts
}

// randomLogs returns count random logs, each with 0 to 4 topics and 0 to 64 bytes of data.
func randomLogs(rng *rand.Rand, count int) []HashableLog {
	logs := make([]HashableLog, 0, count)
	for range count {
		log := HashableLog{
			Address: randomAddress(rng),
			Topics:  make([]common.Hash, rng.Intn(maxLogTopics+1)),
			Data:    make([]byte, rng.Intn(65)),
		}
		for i := range log.Topics {
			log.Topics[i] = randomHash(rng)
		}
		_, _ = rng.Read(log.Data)
		logs = append(logs, log)
	}
	return logs
}

// randomHash returns a random hash.
func randomHash(rng *rand.Rand) common.Hash {
	var hash common.Hash
	_, _ = rng.Read(hash[:])
	return hash
}

// randomAddress returns a random address.
func randomAddress(rng *rand.Rand) common.Address {
	var address common.Address
	_, _ = rng.Read(address[:])
	return address
}

// repeatedHash returns a hash whose every byte is b.
func repeatedHash(b byte) common.Hash {
	return common.BytesToHash(bytes.Repeat([]byte{b}, common.HashLength))
}

// repeatedAddress returns an address whose every byte is b.
func repeatedAddress(b byte) common.Address {
	return common.BytesToAddress(bytes.Repeat([]byte{b}, common.AddressLength))
}

// specLogs returns the two logs of the test vectors in the receipt hash specification.
func specLogs() (HashableLog, HashableLog) {
	log0 := HashableLog{
		Address: repeatedAddress(0x11),
		Topics:  []common.Hash{repeatedHash(0x22)},
		Data:    []byte{0xbe, 0xef},
	}
	log1 := HashableLog{
		Address: repeatedAddress(0x33),
		Topics:  []common.Hash{},
		Data:    []byte{},
	}
	return log0, log1
}

// specReceipts returns the three receipts of the test vectors in the receipt hash specification. Each call returns new
// receipts and logs, so a test may mutate them.
func specReceipts() []HashableReceipt {
	log0, log1 := specLogs()
	_, log1Copy := specLogs()
	return []HashableReceipt{
		{
			Succeeded:         true,
			TxHash:            repeatedHash(0xaa),
			BlockIndex:        0,
			GasUsed:           21000,
			Logs:              []HashableLog{log0, log1},
			TxType:            2,
			From:              repeatedAddress(0x44),
			To:                utils.Some(repeatedAddress(0x55)),
			EffectiveGasPrice: 1_000_000_000,
		},
		{
			Succeeded:         false,
			TxHash:            repeatedHash(0xbb),
			BlockIndex:        2,
			GasUsed:           250000,
			Logs:              []HashableLog{},
			TxType:            0,
			From:              repeatedAddress(0x66),
			To:                utils.Some(repeatedAddress(0x55)),
			EffectiveGasPrice: 7,
			VMError:           "execution reverted",
		},
		{
			Succeeded:         true,
			TxHash:            repeatedHash(0xcc),
			BlockIndex:        3,
			GasUsed:           50000,
			Logs:              []HashableLog{log1Copy},
			TxType:            2,
			From:              repeatedAddress(0x44),
			ContractAddress:   utils.Some(repeatedAddress(0x77)),
			EffectiveGasPrice: 1_000_000_000,
		},
	}
}

func TestComputeReceiptHashRejectsInvalidReceipts(t *testing.T) {
	testCases := map[string]func(receipts []HashableReceipt){
		"five topics": func(receipts []HashableReceipt) {
			receipts[0].Logs[0].Topics = make([]common.Hash, maxLogTopics+1)
		},
		"repeated block index": func(receipts []HashableReceipt) {
			receipts[2].BlockIndex = receipts[1].BlockIndex
		},
		"decreasing block index": func(receipts []HashableReceipt) {
			receipts[0], receipts[1] = receipts[1], receipts[0]
		},
	}
	for name, corrupt := range testCases {
		t.Run(name, func(t *testing.T) {
			receipts := specReceipts()
			corrupt(receipts)
			_, err := ComputeReceiptHash(receipts)
			require.Error(t, err)
		})
	}
}

func TestComputeReceiptHashAcceptsFourTopics(t *testing.T) {
	receipts := specReceipts()
	receipts[2].Logs[0].Topics = make([]common.Hash, maxLogTopics)
	_, err := ComputeReceiptHash(receipts)
	require.NoError(t, err)
}
