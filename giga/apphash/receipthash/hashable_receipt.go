package receipthash

import (
	"fmt"
	"math"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"

	"github.com/sei-protocol/sei-chain/sei-tendermint/libs/utils"
	evmtypes "github.com/sei-protocol/sei-chain/x/evm/types"
)

// HashableReceipt holds the fields of a receipt that the receipt hash commits to.
type HashableReceipt struct {
	// Whether the transaction succeeded.
	Succeeded bool

	// The hash of the transaction.
	TxHash common.Hash

	// The transaction's position in the block, counting every transaction.
	BlockIndex uint32

	// The gas used by this transaction alone.
	GasUsed uint64

	// The transaction's EIP-2718 type.
	TxType uint8

	// The account that sent the transaction.
	From common.Address

	// The transaction's recipient. None for a contract creation.
	To utils.Option[common.Address]

	// The contract the transaction created. None unless it created one.
	ContractAddress utils.Option[common.Address]

	// The price per unit of gas the transaction paid, in wei.
	EffectiveGasPrice uint64

	// The text of the error the EVM stopped the transaction with. Empty when it stopped without one.
	VMError string

	// The logs the transaction emitted, in emission order.
	Logs []HashableLog
}

// HashableLog holds the fields of a log that the receipt hash commits to.
type HashableLog struct {
	// The account that emitted the log.
	Address common.Address

	// The log's topics. At most 4.
	Topics []common.Hash

	// The log's data.
	Data []byte
}

// ConvertToHashableReceipt converts a receipt to a HashableReceipt. It returns an error if a hash or address is not
// 0x-prefixed hex of its length, the status is not 0 or 1, or the tx type does not fit in a byte. The result shares
// each log's data with receipt.
func ConvertToHashableReceipt(receipt *evmtypes.Receipt) (HashableReceipt, error) {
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
		if logs[i], err = newHashableLog(log); err != nil {
			return HashableReceipt{}, fmt.Errorf("log %d: %w", i, err)
		}
	}
	return HashableReceipt{
		Succeeded:         receipt.Status == 1,
		TxHash:            txHash,
		BlockIndex:        receipt.TransactionIndex,
		GasUsed:           receipt.GasUsed,
		TxType:            uint8(receipt.TxType), //nolint:gosec // G115 - bounded to a byte above
		From:              from,
		To:                to,
		ContractAddress:   contractAddress,
		EffectiveGasPrice: receipt.EffectiveGasPrice,
		VMError:           receipt.VmError,
		Logs:              logs,
	}, nil
}

// ConvertFromHashableReceipt converts a HashableReceipt to a receipt, with each hash and address written as the
// executor writes it. The fields the receipt hash leaves out are zero. The result shares each log's data with
// hashable.
func ConvertFromHashableReceipt(hashable HashableReceipt) *evmtypes.Receipt {
	receipt := &evmtypes.Receipt{
		TxHashHex:         hashable.TxHash.Hex(),
		TransactionIndex:  hashable.BlockIndex,
		GasUsed:           hashable.GasUsed,
		TxType:            uint32(hashable.TxType),
		From:              hashable.From.Hex(),
		EffectiveGasPrice: hashable.EffectiveGasPrice,
		VmError:           hashable.VMError,
		Logs:              make([]*evmtypes.Log, len(hashable.Logs)),
	}
	if hashable.Succeeded {
		receipt.Status = 1
	}
	if to, ok := hashable.To.Get(); ok {
		receipt.To = to.Hex()
	}
	if contractAddress, ok := hashable.ContractAddress.Get(); ok {
		receipt.ContractAddress = contractAddress.Hex()
	}
	for i, log := range hashable.Logs {
		topics := make([]string, len(log.Topics))
		for j, topic := range log.Topics {
			topics[j] = topic.Hex()
		}
		receipt.Logs[i] = &evmtypes.Log{Address: log.Address.Hex(), Topics: topics, Data: log.Data}
	}
	return receipt
}

// newHashableLog returns the fields of a log that the receipt hash commits to. It returns an error if the address or a
// topic is not 0x-prefixed hex of its length. The result shares log's data.
func newHashableLog(log *evmtypes.Log) (HashableLog, error) {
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
	return HashableLog{Address: address, Topics: topics, Data: log.Data}, nil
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
