package receiptsim

import (
	"encoding/binary"
	"encoding/hex"
	"fmt"

	"github.com/ethereum/go-ethereum/common"
	ethtypes "github.com/ethereum/go-ethereum/core/types"

	crand "github.com/sei-protocol/sei-chain/sei-db/common/rand"
	receipttypes "github.com/sei-protocol/sei-chain/sei-db/receipt_db/types"
	evmtypes "github.com/sei-protocol/sei-chain/x/evm/types"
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
const transferEventTopic = "0xddf252ad1be2c89b69c2b068fc378daa952ba7f163c4a11628f55a4df523b3ef"

// erc20GasPerTransaction is the gas every receipt records.
const erc20GasPerTransaction = 50_000

// The ranges the transaction type, gas price, and transfer amount of a receipt are drawn from.
const (
	receiptTxTypeSpan   int64 = 5
	receiptGasPriceSpan int64 = 9_000_000_000
	receiptTransferSpan int64 = 10_000_000_000
)

// transferEventTopicBytes is transferEventTopic as the bytes a logs bloom is built from.
var transferEventTopicBytes = common.HexToHash(transferEventTopic)

// buildBlockReceipts returns the receipts of block blockNumber, one ERC20 transfer per transaction. It draws from
// rand.
func buildBlockReceipts(
	rand *crand.CannedRandom,
	blockNumber uint64,
	// The number of receipts in the block.
	transactions int,
	// The number of ERC20 contracts a transfer is drawn from.
	erc20Contracts int,
) ([]receipttypes.ReceiptRecord, error) {
	records := make([]receipttypes.ReceiptRecord, transactions)
	for index := range records {
		hash := syntheticTxHash(rand, blockNumber, index)
		contractID := rand.Int64Range(0, int64(erc20Contracts))
		contractAddress := rand.SeededBytes(common.AddressLength, contractID)
		contract := prefixedHex(contractAddress)
		sender := rand.Bytes(common.AddressLength)
		recipient := rand.Bytes(common.AddressLength)
		senderTopic := indexedAddressTopic(sender)
		recipientTopic := indexedAddressTopic(recipient)
		var bloom ethtypes.Bloom
		bloom.Add(contractAddress)
		bloom.Add(transferEventTopicBytes[:])
		bloom.Add(senderTopic[:])
		bloom.Add(recipientTopic[:])
		amount := make([]byte, hashLen)
		transferred := uint64(rand.Int64Range(0, receiptTransferSpan)) //nolint:gosec // G115 - non-negative
		binary.BigEndian.PutUint64(amount[hashLen-8:], transferred)

		//nolint:gosec // G115 - benchmark values are bounded well below the conversion limits
		receipt := &evmtypes.Receipt{
			TxType:            uint32(rand.Int64Range(0, receiptTxTypeSpan)),
			TxHashHex:         prefixedHex(hash[:]),
			GasUsed:           erc20GasPerTransaction,
			EffectiveGasPrice: uint64(rand.Int64Range(0, receiptGasPriceSpan)),
			CumulativeGasUsed: uint64(index+1) * erc20GasPerTransaction,
			BlockNumber:       blockNumber,
			TransactionIndex:  uint32(index),
			Status:            uint32(ethtypes.ReceiptStatusSuccessful),
			From:              prefixedHex(sender),
			To:                contract,
			ContractAddress:   contract,
			LogsBloom:         bloom.Bytes(),
			Logs: []*evmtypes.Log{{
				Address: contract,
				Topics: []string{
					transferEventTopic,
					prefixedHex(senderTopic[:]),
					prefixedHex(recipientTopic[:]),
				},
				Data:  amount,
				Index: uint32(index),
			}},
		}
		body, err := receipt.Marshal()
		if err != nil {
			return nil, fmt.Errorf("encode the receipt of transaction %d of block %d: %w",
				index, blockNumber, err)
		}
		records[index] = receipttypes.ReceiptRecord{TxHash: hash, Receipt: receipt, ReceiptBytes: body}
	}
	return records, nil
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
func indexedAddressTopic(address []byte) [hashLen]byte {
	var topic [hashLen]byte
	copy(topic[hashLen-len(address):], address)
	return topic
}

// prefixedHex renders a hash, topic or address as the 0x-prefixed hex a receipt stores.
func prefixedHex(value []byte) string {
	return "0x" + hex.EncodeToString(value)
}
