package littidx

import (
	"fmt"
	"math"
	"math/big"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"

	"github.com/sei-protocol/sei-chain/giga/apphash/receipthash"
	"github.com/sei-protocol/sei-chain/sei-tendermint/libs/utils"
	evmtypes "github.com/sei-protocol/sei-chain/x/evm/types"
)

// convertToHashableReceipt converts the receipt proto of a record written before version 2 to a
// receipthash.HashableReceipt. It returns an error if receipt is nil, a hash or address is not 0x-prefixed hex of its
// length, the status is not 0 or 1, the tx type does not fit in a byte, or a log is nil or has more than 4 topics. The
// result shares each log's data with receipt.
func convertToHashableReceipt(receipt *evmtypes.Receipt) (receipthash.HashableReceipt, error) {
	if receipt == nil {
		return receipthash.HashableReceipt{}, fmt.Errorf("receipt is nil")
	}
	if receipt.Status > 1 {
		return receipthash.HashableReceipt{}, fmt.Errorf("status is %d, want 0 or 1", receipt.Status)
	}
	if receipt.TxType > math.MaxUint8 {
		return receipthash.HashableReceipt{}, fmt.Errorf("tx type %d does not fit in a byte", receipt.TxType)
	}
	txHash, err := parseHash(receipt.TxHashHex)
	if err != nil {
		return receipthash.HashableReceipt{}, fmt.Errorf("parsing the tx hash: %w", err)
	}
	from, err := parseAddress(receipt.From)
	if err != nil {
		return receipthash.HashableReceipt{}, fmt.Errorf("parsing the sender: %w", err)
	}
	to, err := parseOptionalAddress(receipt.To)
	if err != nil {
		return receipthash.HashableReceipt{}, fmt.Errorf("parsing the recipient: %w", err)
	}
	contractAddress, err := parseOptionalAddress(receipt.ContractAddress)
	if err != nil {
		return receipthash.HashableReceipt{}, fmt.Errorf("parsing the contract address: %w", err)
	}
	logs := make([]receipthash.HashableLog, len(receipt.Logs))
	for i, log := range receipt.Logs {
		if logs[i], err = convertToHashableLog(log); err != nil {
			return receipthash.HashableReceipt{}, fmt.Errorf("log %d: %w", i, err)
		}
	}
	hashable, err := receipthash.NewHashableReceipt(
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
		return receipthash.HashableReceipt{}, fmt.Errorf("converting receipt: %w", err)
	}
	return hashable, nil
}

// convertToHashableLog returns the fields of a log that the receipt hash commits to. It returns an error if log is
// nil, its address or a topic is not 0x-prefixed hex of its length, or it has more than 4 topics. The result shares
// log's data.
func convertToHashableLog(log *evmtypes.Log) (receipthash.HashableLog, error) {
	if log == nil {
		return receipthash.HashableLog{}, fmt.Errorf("log is nil")
	}
	address, err := parseAddress(log.Address)
	if err != nil {
		return receipthash.HashableLog{}, fmt.Errorf("parsing the address: %w", err)
	}
	topics := make([]common.Hash, len(log.Topics))
	for i, topic := range log.Topics {
		if topics[i], err = parseHash(topic); err != nil {
			return receipthash.HashableLog{}, fmt.Errorf("parsing topic %d: %w", i, err)
		}
	}
	hashable, err := receipthash.NewHashableLog(address, topics, log.Data)
	if err != nil {
		return receipthash.HashableLog{}, fmt.Errorf("converting log: %w", err)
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
