package receipthash

import (
	"bytes"
	"encoding/binary"
	"fmt"
	"math/big"

	"github.com/ethereum/go-ethereum/common"

	"github.com/sei-protocol/sei-chain/sei-tendermint/libs/utils"
)

// SerializeReceipt() encodes a receipt as
//
//	[version:1][status:1][txHash:32][gasUsed:uvarint][logCount:uvarint][txType:1][from:20]
//	[to:optionalAddress][contractAddress:optionalAddress][effectiveGasPrice:12 BE]
//	logCount × log
//
// and each log as
//
//	[address:20][topicCount:1][topicCount × topic:32][dataLen:uvarint][data]
//
// An optionalAddress is a 0 byte for an absent address, or a 1 byte followed by the 20-byte address. Every uvarint is
// unsigned LEB128 in its fewest bytes.
//
// SerializeReceipts() encodes a block's receipts as
//
//	[version:1][count:uvarint] count × ([length:uvarint][SerializeReceipt() bytes])

// receiptSerializationVersion is the version of the encoding SerializeReceipt() writes.
const receiptSerializationVersion uint8 = 1

// receiptsSerializationVersion is the version of the encoding SerializeReceipts() writes.
const receiptsSerializationVersion uint8 = 1

// effectiveGasPriceLen is the number of bytes a receipt's effective gas price takes in its serialization.
const effectiveGasPriceLen = 12

// minSerializedLogSize is the fewest bytes a serialized log takes: its address, its topic count and its data length.
const minSerializedLogSize = common.AddressLength + 1 + 1

// minSerializedReceiptSize is the fewest bytes SerializeReceipt() writes: those of a receipt with no logs and no
// recipient or contract address.
const minSerializedReceiptSize = 1 + 1 + common.HashLength + 1 + 1 + 1 + common.AddressLength + 1 + 1 +
	effectiveGasPriceLen

// SerializeReceipt encodes a receipt.
func SerializeReceipt(receipt HashableReceipt) []byte {
	return AppendReceipt(make([]byte, 0, MaxSerializedReceiptSize(&receipt)), &receipt)
}

// MaxSerializedReceiptSize returns a bound on the size of what SerializeReceipt() returns for receipt.
func MaxSerializedReceiptSize(receipt *HashableReceipt) int {
	size := minSerializedReceiptSize + 2*common.AddressLength + 2*binary.MaxVarintLen64
	for _, log := range receipt.logs {
		size += common.AddressLength + 1 + len(log.topics)*common.HashLength + binary.MaxVarintLen64 + len(log.data)
	}
	return size
}

// AppendReceipt appends what SerializeReceipt() returns for receipt to data and returns the extended slice.
func AppendReceipt(data []byte, receipt *HashableReceipt) []byte {
	data = append(data, receiptSerializationVersion)
	data = appendReceiptFields(data, receipt, uint64(len(receipt.logs)))
	for _, log := range receipt.logs {
		data = append(data, log.address[:]...)
		data = append(data, uint8(len(log.topics))) //nolint:gosec // G115 - NewHashableLog() bounds the count
		for _, topic := range log.topics {
			data = append(data, topic[:]...)
		}
		data = binary.AppendUvarint(data, uint64(len(log.data)))
		data = append(data, log.data...)
	}
	return data
}

// appendReceiptFields appends the fields SerializeReceipt() writes ahead of a receipt's logs to dst and returns the
// extended slice.
func appendReceiptFields(
	// The bytes to append to.
	dst []byte,
	// The receipt. Its logs are not read, since some callers pass a receipt without its logs.
	receipt *HashableReceipt,
	// The number of logs the receipt's transaction emitted.
	logCount uint64,
) []byte {
	var status byte
	if receipt.succeeded {
		status = 1
	}
	dst = append(dst, status)
	dst = append(dst, receipt.txHash[:]...)
	dst = binary.AppendUvarint(dst, receipt.gasUsed)
	dst = binary.AppendUvarint(dst, logCount)
	dst = append(dst, receipt.txType)
	dst = append(dst, receipt.from[:]...)
	dst = appendOptionalAddress(dst, receipt.to)
	dst = appendOptionalAddress(dst, receipt.contractAddress)
	var effectiveGasPrice [effectiveGasPriceLen]byte
	if receipt.effectiveGasPrice != nil {
		receipt.effectiveGasPrice.FillBytes(effectiveGasPrice[:])
	}
	return append(dst, effectiveGasPrice[:]...)
}

// appendOptionalAddress appends a 0 byte for an absent address, or a 1 byte followed by the address, to dst and
// returns the extended slice.
func appendOptionalAddress(dst []byte, address utils.Option[common.Address]) []byte {
	value, ok := address.Get()
	if !ok {
		return append(dst, 0)
	}
	dst = append(dst, 1)
	return append(dst, value[:]...)
}

// DeserializeReceipt decodes a receipt written by SerializeReceipt(). It does not retain data.
func DeserializeReceipt(data []byte) (HashableReceipt, error) {
	version, data, err := readByte(data)
	if err != nil {
		return HashableReceipt{}, fmt.Errorf("deserializing receipt: reading the version: %w", err)
	}
	if version != receiptSerializationVersion {
		return HashableReceipt{}, fmt.Errorf("deserializing receipt: unsupported version %d, want %d",
			version, receiptSerializationVersion)
	}
	receipt, logCount, data, err := readReceiptFields(data)
	if err != nil {
		return HashableReceipt{}, fmt.Errorf("deserializing receipt: %w", err)
	}
	if logCount > uint64(len(data)/minSerializedLogSize) {
		return HashableReceipt{}, fmt.Errorf("deserializing receipt: %d logs cannot fit in the %d bytes left",
			logCount, len(data))
	}
	receipt.logs = make([]HashableLog, logCount)
	for i := range receipt.logs {
		if receipt.logs[i], data, err = readLog(data); err != nil {
			return HashableReceipt{}, fmt.Errorf("deserializing receipt: log %d: %w", i, err)
		}
	}
	if len(data) != 0 {
		return HashableReceipt{}, fmt.Errorf("deserializing receipt: %d bytes follow the receipt", len(data))
	}
	return receipt, nil
}

// readReceiptFields reads the fields appendReceiptFields() writes from the start of data. It returns them as a
// receipt without logs, the number of logs that follow, and the bytes after the fields.
func readReceiptFields(data []byte) (HashableReceipt, uint64, []byte, error) {
	status, data, err := readByte(data)
	if err != nil {
		return HashableReceipt{}, 0, nil, fmt.Errorf("reading the status: %w", err)
	}
	if status > 1 {
		return HashableReceipt{}, 0, nil, fmt.Errorf("status is %d, want 0 or 1", status)
	}
	txHash, data, err := readBytes(data, common.HashLength)
	if err != nil {
		return HashableReceipt{}, 0, nil, fmt.Errorf("reading the tx hash: %w", err)
	}
	gasUsed, data, err := readUvarint(data)
	if err != nil {
		return HashableReceipt{}, 0, nil, fmt.Errorf("reading the gas used: %w", err)
	}
	logCount, data, err := readUvarint(data)
	if err != nil {
		return HashableReceipt{}, 0, nil, fmt.Errorf("reading the log count: %w", err)
	}
	txType, data, err := readByte(data)
	if err != nil {
		return HashableReceipt{}, 0, nil, fmt.Errorf("reading the tx type: %w", err)
	}
	from, data, err := readBytes(data, common.AddressLength)
	if err != nil {
		return HashableReceipt{}, 0, nil, fmt.Errorf("reading the sender: %w", err)
	}
	to, data, err := readOptionalAddress(data)
	if err != nil {
		return HashableReceipt{}, 0, nil, fmt.Errorf("reading the recipient: %w", err)
	}
	contractAddress, data, err := readOptionalAddress(data)
	if err != nil {
		return HashableReceipt{}, 0, nil, fmt.Errorf("reading the contract address: %w", err)
	}
	effectiveGasPrice, data, err := readBytes(data, effectiveGasPriceLen)
	if err != nil {
		return HashableReceipt{}, 0, nil, fmt.Errorf("reading the effective gas price: %w", err)
	}
	receipt, err := NewHashableReceipt(
		status == 1,
		common.Hash(txHash),
		gasUsed,
		txType,
		common.Address(from),
		to,
		contractAddress,
		new(big.Int).SetBytes(effectiveGasPrice),
		nil,
	)
	if err != nil {
		return HashableReceipt{}, 0, nil, fmt.Errorf("building the receipt: %w", err)
	}
	return receipt, logCount, data, nil
}

// readOptionalAddress reads an address appendOptionalAddress() wrote from the start of data, returning it and the
// bytes after it.
func readOptionalAddress(data []byte) (utils.Option[common.Address], []byte, error) {
	present, data, err := readByte(data)
	if err != nil {
		return utils.None[common.Address](), nil, fmt.Errorf("reading whether the address is present: %w", err)
	}
	switch present {
	case 0:
		return utils.None[common.Address](), data, nil
	case 1:
		address, data, err := readBytes(data, common.AddressLength)
		if err != nil {
			return utils.None[common.Address](), nil, fmt.Errorf("reading the address: %w", err)
		}
		return utils.Some(common.Address(address)), data, nil
	default:
		return utils.None[common.Address](), nil, fmt.Errorf("address presence byte is %d, want 0 or 1",
			present)
	}
}

// readLog reads one log SerializeReceipt() wrote from the start of data, returning it and the bytes after it. The log
// does not alias data.
func readLog(data []byte) (HashableLog, []byte, error) {
	address, data, err := readBytes(data, common.AddressLength)
	if err != nil {
		return HashableLog{}, nil, fmt.Errorf("reading the address: %w", err)
	}
	topicCount, data, err := readByte(data)
	if err != nil {
		return HashableLog{}, nil, fmt.Errorf("reading the topic count: %w", err)
	}
	if topicCount > maxLogTopics {
		// Checked before the topics are read, so a corrupt count cannot size the allocation.
		return HashableLog{}, nil, fmt.Errorf("log has %d topics, more than %d", topicCount, maxLogTopics)
	}
	topics := make([]common.Hash, topicCount)
	for i := range topics {
		var topic []byte
		if topic, data, err = readBytes(data, common.HashLength); err != nil {
			return HashableLog{}, nil, fmt.Errorf("reading topic %d: %w", i, err)
		}
		topics[i] = common.Hash(topic)
	}
	dataLength, data, err := readUvarint(data)
	if err != nil {
		return HashableLog{}, nil, fmt.Errorf("reading the data length: %w", err)
	}
	logData, data, err := readBytes(data, dataLength)
	if err != nil {
		return HashableLog{}, nil, fmt.Errorf("reading the data: %w", err)
	}
	log, err := NewHashableLog(common.Address(address), topics, bytes.Clone(logData))
	if err != nil {
		return HashableLog{}, nil, fmt.Errorf("building the log: %w", err)
	}
	return log, data, nil
}

// SerializeReceipts encodes a block's receipts as SerializeReceipt() encodes each one.
func SerializeReceipts(receipts []HashableReceipt) []byte {
	data := []byte{receiptsSerializationVersion}
	data = binary.AppendUvarint(data, uint64(len(receipts)))
	for _, receipt := range receipts {
		serialized := SerializeReceipt(receipt)
		data = binary.AppendUvarint(data, uint64(len(serialized)))
		data = append(data, serialized...)
	}
	return data
}

// DeserializeReceipts decodes receipts written by SerializeReceipts(), as DeserializeReceipt() decodes each one. It
// does not retain data.
func DeserializeReceipts(data []byte) ([]HashableReceipt, error) {
	version, data, err := readByte(data)
	if err != nil {
		return nil, fmt.Errorf("deserializing receipts: reading the version: %w", err)
	}
	if version != receiptsSerializationVersion {
		return nil, fmt.Errorf("deserializing receipts: unsupported version %d, want %d",
			version, receiptsSerializationVersion)
	}
	count, data, err := readUvarint(data)
	if err != nil {
		return nil, fmt.Errorf("deserializing receipts: reading the receipt count: %w", err)
	}
	if count > uint64(len(data)/(1+minSerializedReceiptSize)) {
		// Each receipt takes the byte of its length and at least minSerializedReceiptSize bytes.
		return nil, fmt.Errorf("deserializing receipts: %d receipts cannot fit in the %d bytes left",
			count, len(data))
	}
	receipts := make([]HashableReceipt, count)
	for i := range receipts {
		var length uint64
		if length, data, err = readUvarint(data); err != nil {
			return nil, fmt.Errorf("deserializing receipts: reading the length of receipt %d: %w", i, err)
		}
		var serialized []byte
		if serialized, data, err = readBytes(data, length); err != nil {
			return nil, fmt.Errorf("deserializing receipts: reading receipt %d: %w", i, err)
		}
		if receipts[i], err = DeserializeReceipt(serialized); err != nil {
			return nil, fmt.Errorf("deserializing receipts: receipt %d: %w", i, err)
		}
	}
	if len(data) != 0 {
		return nil, fmt.Errorf("deserializing receipts: %d bytes follow the receipts", len(data))
	}
	return receipts, nil
}

// readByte returns the first byte of data and the bytes after it.
func readByte(data []byte) (byte, []byte, error) {
	if len(data) < 1 {
		return 0, nil, fmt.Errorf("input ends before a byte")
	}
	return data[0], data[1:], nil
}

// readBytes returns the first length bytes of data and the bytes after them. The first result aliases data.
func readBytes(data []byte, length uint64) ([]byte, []byte, error) {
	if uint64(len(data)) < length {
		return nil, nil, fmt.Errorf("input ends %d bytes into a %d byte field", len(data), length)
	}
	return data[:length], data[length:], nil
}

// readUvarint returns the unsigned LEB128 integer at the start of data and the bytes after it. It refuses an integer
// not written in its fewest bytes.
func readUvarint(data []byte) (uint64, []byte, error) {
	value, length := binary.Uvarint(data)
	if length <= 0 {
		return 0, nil, fmt.Errorf("input does not start with a varint")
	}
	var minimal [binary.MaxVarintLen64]byte
	if binary.PutUvarint(minimal[:], value) != length {
		return 0, nil, fmt.Errorf("varint %d is not in its shortest form", value)
	}
	return value, data[length:], nil
}
