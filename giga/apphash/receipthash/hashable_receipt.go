package receipthash

import (
	"fmt"
	"math/big"

	"github.com/ethereum/go-ethereum/common"
	ethtypes "github.com/ethereum/go-ethereum/core/types"

	"github.com/sei-protocol/sei-chain/sei-tendermint/libs/utils"
)

// maxEffectiveGasPriceBits is the most bits a receipt's effective gas price may take.
const maxEffectiveGasPriceBits = 8 * effectiveGasPriceLen

// HashableReceipt holds the fields of a receipt that the receipt hash commits to. Create one with
// NewHashableReceipt().
type HashableReceipt struct {
	// Whether the transaction succeeded.
	succeeded bool

	// The hash of the transaction.
	txHash common.Hash

	// The gas used by this transaction alone.
	gasUsed uint64

	// The transaction's EIP-2718 type.
	txType uint8

	// The account that sent the transaction.
	from common.Address

	// The transaction's recipient. None for a contract creation.
	to utils.Option[common.Address]

	// The address a contract creation deploys to, even one that reverted. None for any other transaction.
	contractAddress utils.Option[common.Address]

	// The price per unit of gas the transaction paid, in wei. Never negative, and at most maxEffectiveGasPriceBits
	// bits. Nil only in the zero HashableReceipt, where it reads as 0.
	effectiveGasPrice *big.Int

	// The logs the transaction emitted, in emission order.
	logs []HashableLog
}

// HashableLog holds the fields of a log that the receipt hash commits to. Create one with NewHashableLog().
type HashableLog struct {
	// The account that emitted the log.
	address common.Address

	// The log's topics. At most maxLogTopics.
	topics []common.Hash

	// The log's data.
	data []byte
}

// NewHashableReceipt returns a receipt holding the given fields. It returns an error if effectiveGasPrice is nil,
// negative, or wider than 96 bits. The receipt retains logs, so they must not be mutated afterward.
func NewHashableReceipt(
	// Whether the transaction succeeded.
	succeeded bool,
	// The hash of the transaction.
	txHash common.Hash,
	// The gas used by this transaction alone.
	gasUsed uint64,
	// The transaction's EIP-2718 type.
	txType uint8,
	// The account that sent the transaction.
	from common.Address,
	// The transaction's recipient. None for a contract creation.
	to utils.Option[common.Address],
	// The address a contract creation deploys to, even one that reverted. None for any other transaction.
	contractAddress utils.Option[common.Address],
	// The price per unit of gas the transaction paid, in wei. Copied, so the caller may mutate it afterward.
	effectiveGasPrice *big.Int,
	// The logs the transaction emitted, in emission order.
	logs []HashableLog,
) (HashableReceipt, error) {
	if effectiveGasPrice == nil {
		return HashableReceipt{}, fmt.Errorf("receipt of tx %s has no effective gas price", txHash)
	}
	if effectiveGasPrice.Sign() < 0 || effectiveGasPrice.BitLen() > maxEffectiveGasPriceBits {
		return HashableReceipt{}, fmt.Errorf("receipt of tx %s has effective gas price %s, outside [0, 2^%d)",
			txHash, effectiveGasPrice, maxEffectiveGasPriceBits)
	}
	return HashableReceipt{
		succeeded:         succeeded,
		txHash:            txHash,
		gasUsed:           gasUsed,
		txType:            txType,
		from:              from,
		to:                to,
		contractAddress:   contractAddress,
		effectiveGasPrice: new(big.Int).Set(effectiveGasPrice),
		logs:              logs,
	}, nil
}

// NewHashableLog returns a log holding the given fields. It returns an error if topics holds more than 4 topics. The
// log retains topics and data, so they must not be mutated afterward.
func NewHashableLog(
	// The account that emitted the log.
	address common.Address,
	// The log's topics.
	topics []common.Hash,
	// The log's data.
	data []byte,
) (HashableLog, error) {
	if len(topics) > maxLogTopics {
		return HashableLog{}, fmt.Errorf("log has %d topics, more than %d", len(topics), maxLogTopics)
	}
	return HashableLog{address: address, topics: topics, data: data}, nil
}

// Succeeded returns whether the transaction succeeded.
func (r *HashableReceipt) Succeeded() bool {
	return r.succeeded
}

// TxHash returns the hash of the transaction.
func (r *HashableReceipt) TxHash() common.Hash {
	return r.txHash
}

// GasUsed returns the gas used by this transaction alone.
func (r *HashableReceipt) GasUsed() uint64 {
	return r.gasUsed
}

// TxType returns the transaction's EIP-2718 type.
func (r *HashableReceipt) TxType() uint8 {
	return r.txType
}

// From returns the account that sent the transaction.
func (r *HashableReceipt) From() common.Address {
	return r.from
}

// To returns the transaction's recipient, or None for a contract creation.
func (r *HashableReceipt) To() utils.Option[common.Address] {
	return r.to
}

// ContractAddress returns the address a contract creation deploys to, even one that reverted, or None for
// any other transaction.
func (r *HashableReceipt) ContractAddress() utils.Option[common.Address] {
	return r.contractAddress
}

// EffectiveGasPrice returns a copy of the price per unit of gas the transaction paid, in wei.
func (r *HashableReceipt) EffectiveGasPrice() *big.Int {
	if r.effectiveGasPrice == nil {
		return new(big.Int)
	}
	return new(big.Int).Set(r.effectiveGasPrice)
}

// Logs returns the logs the transaction emitted, in emission order. The caller must not mutate them.
func (r *HashableReceipt) Logs() []HashableLog {
	return r.logs
}

// Address returns the account that emitted the log.
func (l *HashableLog) Address() common.Address {
	return l.address
}

// Topics returns the log's topics. The caller must not mutate them.
func (l *HashableLog) Topics() []common.Hash {
	return l.topics
}

// Data returns the log's data. The caller must not mutate it.
func (l *HashableLog) Data() []byte {
	return l.data
}

// ConvertEthReceiptToHashableReceipt converts a go-ethereum receipt to a HashableReceipt. It returns an error if
// receipt or one of its logs is nil, the status is not 0 or 1, a log has more than 4 topics, or the effective gas
// price is one NewHashableReceipt() rejects. The result shares each log's topics and data with receipt.
func ConvertEthReceiptToHashableReceipt(
	// The receipt to convert.
	receipt *ethtypes.Receipt,
	// The account that sent the transaction.
	from common.Address,
	// The transaction's recipient. None for a contract creation.
	to utils.Option[common.Address],
) (HashableReceipt, error) {
	if receipt == nil {
		return HashableReceipt{}, fmt.Errorf("receipt is nil")
	}
	if receipt.Status > 1 {
		return HashableReceipt{}, fmt.Errorf("receipt of tx %s has status %d, want 0 or 1",
			receipt.TxHash, receipt.Status)
	}
	contractAddress := utils.None[common.Address]()
	if receipt.ContractAddress != (common.Address{}) {
		contractAddress = utils.Some(receipt.ContractAddress)
	}
	logs := make([]HashableLog, len(receipt.Logs))
	for i, log := range receipt.Logs {
		if log == nil {
			return HashableReceipt{}, fmt.Errorf("log %d of tx %s is nil", i, receipt.TxHash)
		}
		var err error
		if logs[i], err = NewHashableLog(log.Address, log.Topics, log.Data); err != nil {
			return HashableReceipt{}, fmt.Errorf("log %d of tx %s: %w", i, receipt.TxHash, err)
		}
	}
	hashable, err := NewHashableReceipt(
		receipt.Status == ethtypes.ReceiptStatusSuccessful,
		receipt.TxHash,
		receipt.GasUsed,
		receipt.Type,
		from,
		to,
		contractAddress,
		receipt.EffectiveGasPrice,
		logs,
	)
	if err != nil {
		return HashableReceipt{}, fmt.Errorf("converting receipt: %w", err)
	}
	return hashable, nil
}
