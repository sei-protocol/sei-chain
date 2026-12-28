package receiptsim

import (
	"encoding/binary"
	"fmt"
	"math/big"

	"github.com/ethereum/go-ethereum/common"

	"github.com/sei-protocol/sei-chain/giga/apphash/receipthash"
	crand "github.com/sei-protocol/sei-chain/sei-db/common/rand"
	tmutils "github.com/sei-protocol/sei-chain/sei-tendermint/libs/utils"
)

// hashLen is the width of a transaction hash and of a log topic.
const hashLen = common.HashLength

// txIDBlockStride separates one block's transaction identifiers from the next block's, so that a synthetic
// transaction hash is unique across the run. It caps a block at a million transactions.
const txIDBlockStride = 1_000_000

// txHashPositionOffset is where the position is written inside a synthetic transaction hash. It sits past the
// leading bytes so that consecutive transactions do not produce adjacent hashes.
const txHashPositionOffset = 8

// transferEventTopic is the ERC20 Transfer event signature, the first topic of a Transfer log.
var transferEventTopic = common.HexToHash("0xddf252ad1be2c89b69c2b068fc378daa952ba7f163c4a11628f55a4df523b3ef")

// erc20GasPerTransaction is the gas every receipt records.
const erc20GasPerTransaction = 50_000

// The ranges the transaction type, gas price, and transfer amount of a receipt are drawn from.
const (
	receiptTxTypeSpan   int64 = 5
	receiptGasPriceSpan int64 = 9_000_000_000
	receiptTransferSpan int64 = 10_000_000_000
)

// buildBlockReceipts returns the receipts of block blockNumber, one ERC20 transfer per transaction. It draws from
// rand.
func buildBlockReceipts(
	rand *crand.CannedRandom,
	blockNumber uint64,
	// The number of receipts in the block.
	transactions int,
	// The number of ERC20 contracts a transfer is drawn from.
	erc20Contracts int,
) ([]receipthash.HashableReceipt, error) {
	receipts := make([]receipthash.HashableReceipt, transactions)
	for index := range receipts {
		hash := syntheticTxHash(rand, blockNumber, index)
		contractID := rand.Int64Range(0, int64(erc20Contracts))
		contract := common.BytesToAddress(rand.SeededBytes(common.AddressLength, contractID))
		sender := common.BytesToAddress(rand.Bytes(common.AddressLength))
		recipient := common.BytesToAddress(rand.Bytes(common.AddressLength))
		amount := make([]byte, hashLen)
		transferred := uint64(rand.Int64Range(0, receiptTransferSpan)) //nolint:gosec // G115 - non-negative
		binary.BigEndian.PutUint64(amount[hashLen-8:], transferred)
		topics := []common.Hash{transferEventTopic, indexedAddressTopic(sender), indexedAddressTopic(recipient)}
		log, err := receipthash.NewHashableLog(contract, topics, amount)
		if err != nil {
			return nil, fmt.Errorf("build the log of transaction %d of block %d: %w",
				index, blockNumber, err)
		}

		receipt, err := receipthash.NewHashableReceipt(
			true,
			hash,
			erc20GasPerTransaction,
			uint8(rand.Int64Range(0, receiptTxTypeSpan)), //nolint:gosec // G115 - the range is [0, 5)
			sender,
			tmutils.Some(contract),
			tmutils.Some(contract),
			big.NewInt(rand.Int64Range(0, receiptGasPriceSpan)),
			[]receipthash.HashableLog{log},
		)
		if err != nil {
			return nil, fmt.Errorf("build the receipt of transaction %d of block %d: %w",
				index, blockNumber, err)
		}
		receipts[index] = receipt
	}
	return receipts, nil
}

// syntheticTxHash returns the hash of transaction txIndex of block blockNumber. The hash is unique across the run
// and depends only on the seed of rand's buffer and the position, so any clone of rand reproduces it. It does not
// advance rand, so it is safe for concurrent use.
func syntheticTxHash(rand *crand.CannedRandom, blockNumber uint64, txIndex int) common.Hash {
	position := int64(blockNumber)*txIDBlockStride + int64(txIndex) //nolint:gosec // G115 - far below the limit
	var hash common.Hash
	copy(hash[:], rand.SeededBytes(hashLen, position))
	// The position is embedded rather than left to seed the draw alone: two positions can draw from the same buffer
	// offset, and the receipt store rejects a block carrying one transaction hash twice.
	binary.BigEndian.PutUint64(hash[txHashPositionOffset:], uint64(position)) //nolint:gosec // G115 - non-negative
	return hash
}

// indexedAddressTopic returns address as the log topic of an indexed address: right-aligned in 32 bytes.
func indexedAddressTopic(address common.Address) common.Hash {
	var topic common.Hash
	copy(topic[hashLen-common.AddressLength:], address[:])
	return topic
}
