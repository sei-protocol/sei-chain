package gigasim

import (
	"encoding/binary"
	"fmt"
	"math/big"

	"github.com/ethereum/go-ethereum/common"

	"github.com/sei-protocol/sei-chain/giga/apphash/receipthash"
	"github.com/sei-protocol/sei-chain/sei-db/common/keys"
	crand "github.com/sei-protocol/sei-chain/sei-db/common/rand"
	tmutils "github.com/sei-protocol/sei-chain/sei-tendermint/libs/utils"
)

const hashLen = 32

// transferEventTopic is the ERC20 Transfer event signature, the first topic of a Transfer log.
var transferEventTopic = common.HexToHash("0xddf252ad1be2c89b69c2b068fc378daa952ba7f163c4a11628f55a4df523b3ef")

// The ranges the synthetic transaction type, gas price, and transfer amount are drawn from.
// drawReceiptInputs takes one draw from each range that applies to the transaction kind.
const (
	receiptTxTypeSpan   int64 = 5
	receiptGasPriceSpan int64 = 9_000_000_000
	receiptTransferSpan int64 = 10_000_000_000
)

// txIDBlockStride separates one block's transaction identifiers from the next block's, so that a
// synthetic transaction hash is unique across the run. It caps a block at a million transactions.
const txIDBlockStride int64 = 1_000_000

// txHashPositionOffset is where the position is written inside a synthetic transaction hash. It sits
// past the leading bytes so that consecutive transactions do not produce adjacent hashes.
const txHashPositionOffset = 8

// topicsPerTransferLog is the Transfer event signature plus its two indexed address topics.
const topicsPerTransferLog = 3

// receiptDraw is the transaction type, gas price, and token amount one receipt records.
type receiptDraw struct {
	txType   uint8
	gasPrice uint64
	amount   uint64
}

// writeSyntheticTxHash writes into dst, which must be hashLen bytes, the transaction hash for a position
// in the chain. The hash is unique across the run and depends only on the seed and the position, so an
// identically seeded buffer reproduces it from the block number and transaction index alone.
func writeSyntheticTxHash(dst []byte, rand *crand.CannedRandom, blockNumber int64, txIndex int) {
	position := blockNumber*txIDBlockStride + int64(txIndex)
	copy(dst, rand.SeededBytes(hashLen, position))
	// The position is embedded rather than left to seed the draw alone: two positions can draw from the
	// same buffer offset, and the receipt store rejects a block carrying one transaction hash twice.
	//nolint:gosec // G115 - a position is non-negative, and wrapping would still be injective
	binary.BigEndian.PutUint64(dst[txHashPositionOffset:], uint64(position))
}

// drawReceiptInputs draws the transaction type, gas price, and, for an ERC20 transfer, the token amount
// that the receipt records.
func drawReceiptInputs(rand *crand.CannedRandom, kind transactionKind) receiptDraw {
	drawn := receiptDraw{
		txType:   uint8(rand.Int64Range(0, receiptTxTypeSpan)),    //nolint:gosec // G115 - the range is [0, 5)
		gasPrice: uint64(rand.Int64Range(0, receiptGasPriceSpan)), //nolint:gosec // G115 - the range is non-negative
	}
	if kind != nativeTransfer {
		drawn.amount = uint64(rand.Int64Range(0, receiptTransferSpan)) //nolint:gosec // G115 - the range is non-negative
	}
	return drawn
}

// receiptBuffer holds one block's receipts.
type receiptBuffer struct {
	receipts []receipthash.HashableReceipt

	// Backing storage for the Transfer logs' topics and amounts, one log's worth per transaction.
	topics  []common.Hash
	amounts []byte

	// The gas every receipt in the block records, the same figure the block's gas totals and
	// gigasim_gas_used_total count.
	gasPerTransaction uint64
}

// newReceiptBuffer allocates the backing storage for one block of receipts, each recording
// gasPerTransaction gas.
func newReceiptBuffer(count int, gasPerTransaction uint64) *receiptBuffer {
	return &receiptBuffer{
		receipts:          make([]receipthash.HashableReceipt, count),
		topics:            make([]common.Hash, count*topicsPerTransferLog),
		amounts:           make([]byte, count*hashLen),
		gasPerTransaction: gasPerTransaction,
	}
}

// build records the receipt for txn at index. It records txn.drawn, the sender, and the recipient or the
// contract. An ERC20 transfer carries one Transfer log; a native transfer carries none. It does not draw from rand.
func (b *receiptBuffer) build(index int, rand *crand.CannedRandom, txn *transaction, blockNumber int64) error {
	var txHash common.Hash
	writeSyntheticTxHash(txHash[:], rand, blockNumber, index)

	to := tmutils.Some(common.BytesToAddress(addressFromKey(txn.dstAccount)))
	contractAddress := tmutils.None[common.Address]()
	var logs []receipthash.HashableLog
	if txn.kind != nativeTransfer {
		contract := common.BytesToAddress(addressFromKey(txn.erc20Contract))
		to = tmutils.Some(contract)
		contractAddress = tmutils.Some(contract)
		log, err := b.transferLog(index, txn, contract, txn.drawn.amount)
		if err != nil {
			return fmt.Errorf("failed to build the log for transaction %d of block %d: %w",
				index, blockNumber, err)
		}
		logs = []receipthash.HashableLog{log}
	}
	receipt, err := receipthash.NewHashableReceipt(
		true,
		txHash,
		b.gasPerTransaction,
		txn.drawn.txType,
		common.BytesToAddress(addressFromKey(txn.srcAccount)),
		to,
		contractAddress,
		new(big.Int).SetUint64(txn.drawn.gasPrice),
		logs,
	)
	if err != nil {
		return fmt.Errorf("failed to build the receipt for transaction %d of block %d: %w",
			index, blockNumber, err)
	}
	b.receipts[index] = receipt
	return nil
}

// transferLog returns txn's ERC20 Transfer log. The log has contract as the emitter, the sender and recipient as
// indexed topics, and amount as the 32-byte data.
func (b *receiptBuffer) transferLog(
	index int,
	txn *transaction,
	contract common.Address,
	amount uint64,
) (receipthash.HashableLog, error) {
	topics := b.topics[index*topicsPerTransferLog : (index+1)*topicsPerTransferLog]
	topics[0] = transferEventTopic
	topics[1] = indexedAddressTopic(addressFromKey(txn.srcAccount))
	topics[2] = indexedAddressTopic(addressFromKey(txn.dstAccount))
	data := b.amounts[index*hashLen : (index+1)*hashLen]
	binary.BigEndian.PutUint64(data[hashLen-8:], amount)
	log, err := receipthash.NewHashableLog(contract, topics, data)
	if err != nil {
		return receipthash.HashableLog{}, fmt.Errorf("failed to build the Transfer log: %w", err)
	}
	return log, nil
}

// indexedAddressTopic right-aligns an address in a log topic, which is how an indexed address is encoded.
func indexedAddressTopic(address []byte) common.Hash {
	var topic common.Hash
	copy(topic[hashLen-len(address):], address)
	return topic
}

// addressFromKey takes the address out of an EVM key, which carries it after a one-byte prefix. A
// storage key holds a slot after the address, which is dropped.
func addressFromKey(key []byte) []byte {
	return key[1 : 1+keys.AddressLen]
}
