package receipthash

import (
	"fmt"
	"math"
	"math/big"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
	ethtypes "github.com/ethereum/go-ethereum/core/types"

	"github.com/sei-protocol/sei-chain/sei-tendermint/libs/utils"
	evmtypes "github.com/sei-protocol/sei-chain/x/evm/types"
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

	// The contract the transaction created. None unless it created one.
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
	// The contract the transaction created. None unless it created one.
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

// ContractAddress returns the contract the transaction created, or None unless it created one.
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

// ConvertToHashableReceipt converts a receipt to a HashableReceipt. It returns an error if receipt is nil, a hash or
// address is not 0x-prefixed hex of its length, the status is not 0 or 1, the tx type does not fit in a byte, or a log
// is nil or has more than 4 topics. The result shares each log's data with receipt.
func ConvertToHashableReceipt(receipt *evmtypes.Receipt) (HashableReceipt, error) {
	if receipt == nil {
		return HashableReceipt{}, fmt.Errorf("receipt is nil")
	}
	if receipt.Status > 1 {
		return HashableReceipt{}, fmt.Errorf("status is %d, want 0 or 1", receipt.Status)
	}
	if receipt.TxType > math.MaxUint8 {
		return HashableReceipt{}, fmt.Errorf("tx type %d does not fit in a byte", receipt.TxType)
	}
	txHash, err := parseHash(receipt.TxHashHex)
	if err != nil {
		return HashableReceipt{}, fmt.Errorf("parsing the tx hash: %w", err)
	}
	from, err := parseAddress(receipt.From)
	if err != nil {
		return HashableReceipt{}, fmt.Errorf("parsing the sender: %w", err)
	}
	to, err := parseOptionalAddress(receipt.To)
	if err != nil {
		return HashableReceipt{}, fmt.Errorf("parsing the recipient: %w", err)
	}
	contractAddress, err := parseOptionalAddress(receipt.ContractAddress)
	if err != nil {
		return HashableReceipt{}, fmt.Errorf("parsing the contract address: %w", err)
	}
	logs := make([]HashableLog, len(receipt.Logs))
	for i, log := range receipt.Logs {
		if logs[i], err = convertToHashableLog(log); err != nil {
			return HashableReceipt{}, fmt.Errorf("log %d: %w", i, err)
		}
	}
	hashable, err := NewHashableReceipt(
		receipt.Status == 1,
		txHash,
		receipt.GasUsed,
		uint8(receipt.TxType), //nolint:gosec // G115 - bounded to a byte above
		from,
		to,
		contractAddress,
		new(big.Int).SetUint64(receipt.EffectiveGasPrice),
		logs,
	)
	if err != nil {
		return HashableReceipt{}, fmt.Errorf("converting receipt: %w", err)
	}
	return hashable, nil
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

// convertToHashableLog returns the fields of a log that the receipt hash commits to. It returns an error if log is
// nil, its address or a topic is not 0x-prefixed hex of its length, or it has more than 4 topics. The result shares
// log's data.
func convertToHashableLog(log *evmtypes.Log) (HashableLog, error) {
	if log == nil {
		return HashableLog{}, fmt.Errorf("log is nil")
	}
	address, err := parseAddress(log.Address)
	if err != nil {
		return HashableLog{}, fmt.Errorf("parsing the address: %w", err)
	}
	topics := make([]common.Hash, len(log.Topics))
	for i, topic := range log.Topics {
		if topics[i], err = parseHash(topic); err != nil {
			return HashableLog{}, fmt.Errorf("parsing topic %d: %w", i, err)
		}
	}
	hashable, err := NewHashableLog(address, topics, log.Data)
	if err != nil {
		return HashableLog{}, fmt.Errorf("converting log: %w", err)
	}
	return hashable, nil
}

// parseHash parses a 0x-prefixed hex string of exactly 32 bytes.
func parseHash(encoded string) (common.Hash, error) {
	decoded, err := hexutil.Decode(encoded)
	if err != nil {
		return common.Hash{}, fmt.Errorf("decoding %q: %w", encoded, err)
	}
	if len(decoded) != common.HashLength {
		return common.Hash{}, fmt.Errorf("%q is %d bytes, want %d", encoded, len(decoded), common.HashLength)
	}
	return common.Hash(decoded), nil
}

// parseAddress parses a 0x-prefixed hex string of exactly 20 bytes.
func parseAddress(encoded string) (common.Address, error) {
	decoded, err := hexutil.Decode(encoded)
	if err != nil {
		return common.Address{}, fmt.Errorf("decoding %q: %w", encoded, err)
	}
	if len(decoded) != common.AddressLength {
		return common.Address{}, fmt.Errorf("%q is %d bytes, want %d",
			encoded, len(decoded), common.AddressLength)
	}
	return common.Address(decoded), nil
}

// parseOptionalAddress parses an address as parseAddress() does, returning None for an empty string.
func parseOptionalAddress(encoded string) (utils.Option[common.Address], error) {
	if encoded == "" {
		return utils.None[common.Address](), nil
	}
	address, err := parseAddress(encoded)
	if err != nil {
		return utils.None[common.Address](), fmt.Errorf("parsing address: %w", err)
	}
	return utils.Some(address), nil
}
