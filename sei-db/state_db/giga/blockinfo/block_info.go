// Package blockinfo defines the keys and value encodings of the block-level data a giga block records in
// state about itself: its base fee, its gas use, its gas limit and the base fees scheduled after it.
package blockinfo

import (
	"encoding/binary"
	"errors"
	"fmt"
	"math/big"

	gigatypes "github.com/sei-protocol/sei-chain/sei-db/state_db/giga/types"
)

// BlockInfoModule is the state module that holds the block info keys.
const BlockInfoModule = "block_info"

// The key, within BlockInfoModule, of the base fee the block ran at.
var BaseFeeKey = []byte("base_fee")

// The key, within BlockInfoModule, of the gas the block used.
var GasUsedKey = []byte("gas_used")

// The key, within BlockInfoModule, of the block's gas limit.
var GasLimitKey = []byte("gas_limit")

// The key, within BlockInfoModule, of the base fees scheduled for the blocks after the block.
var ScheduledBaseFeesKey = []byte("scheduled_base_fees")

// The version every block info value starts with.
const blockInfoSerializationVersion = byte(0)

// The length of a serialized base fee, after the version byte.
const baseFeeLength = 32

// The length of a serialized gas amount, after the version byte.
const gasLength = 8

// BlockInfo is the block-level data a block records in state about itself.
type BlockInfo struct {
	// The base fee the block ran at.
	BaseFee *big.Int
	// The gas the block used.
	GasUsed uint64
	// The block's gas limit.
	GasLimit uint64
	// The base fees set for the blocks after this one, in height order, starting with the next block.
	ScheduledBaseFees []*big.Int
}

// MiscChanges returns the writes that record the block info in state. It errors if a base fee is nil, negative
// or wider than 256 bits.
func (b *BlockInfo) MiscChanges() ([]gigatypes.MiscChange, error) {
	baseFee, err := SerializeBaseFee(b.BaseFee)
	if err != nil {
		return nil, fmt.Errorf("serialize the base fee: %w", err)
	}
	scheduled, err := SerializeScheduledBaseFees(b.ScheduledBaseFees)
	if err != nil {
		return nil, fmt.Errorf("serialize the scheduled base fees: %w", err)
	}
	return []gigatypes.MiscChange{
		{Module: BlockInfoModule, Key: BaseFeeKey, Value: baseFee},
		{Module: BlockInfoModule, Key: GasUsedKey, Value: SerializeGas(b.GasUsed)},
		{Module: BlockInfoModule, Key: GasLimitKey, Value: SerializeGas(b.GasLimit)},
		{Module: BlockInfoModule, Key: ScheduledBaseFeesKey, Value: scheduled},
	}, nil
}

// SerializeBaseFee returns the stored form of a base fee. It errors if the fee is nil, negative or wider than 256
// bits.
func SerializeBaseFee(baseFee *big.Int) ([]byte, error) {
	data := make([]byte, 1, 1+baseFeeLength)
	data[0] = blockInfoSerializationVersion
	data, err := appendBaseFee(data, baseFee)
	if err != nil {
		return nil, fmt.Errorf("append the base fee: %w", err)
	}
	return data, nil
}

// DeserializeBaseFee parses a base fee SerializeBaseFee() produced.
func DeserializeBaseFee(data []byte) (*big.Int, error) {
	payload, err := blockInfoPayload(data)
	if err != nil {
		return nil, fmt.Errorf("read the base fee: %w", err)
	}
	if len(payload) != baseFeeLength {
		return nil, fmt.Errorf("base fee is %d bytes, want %d", len(payload), baseFeeLength)
	}
	return new(big.Int).SetBytes(payload), nil
}

// SerializeGas returns the stored form of a gas amount, as the gas used or gas limit values hold it.
func SerializeGas(gas uint64) []byte {
	data := make([]byte, 1, 1+gasLength)
	data[0] = blockInfoSerializationVersion
	return binary.BigEndian.AppendUint64(data, gas)
}

// DeserializeGas parses a gas amount SerializeGas() produced.
func DeserializeGas(data []byte) (uint64, error) {
	payload, err := blockInfoPayload(data)
	if err != nil {
		return 0, fmt.Errorf("read the gas amount: %w", err)
	}
	if len(payload) != gasLength {
		return 0, fmt.Errorf("gas amount is %d bytes, want %d", len(payload), gasLength)
	}
	return binary.BigEndian.Uint64(payload), nil
}

// SerializeScheduledBaseFees returns the stored form of a base fee schedule. It errors if a fee is nil, negative or
// wider than 256 bits.
func SerializeScheduledBaseFees(baseFees []*big.Int) ([]byte, error) {
	data := make([]byte, 1, 1+len(baseFees)*baseFeeLength)
	data[0] = blockInfoSerializationVersion
	for i, baseFee := range baseFees {
		var err error
		data, err = appendBaseFee(data, baseFee)
		if err != nil {
			return nil, fmt.Errorf("append scheduled base fee %d: %w", i, err)
		}
	}
	return data, nil
}

// DeserializeScheduledBaseFees parses a base fee schedule SerializeScheduledBaseFees() produced.
func DeserializeScheduledBaseFees(data []byte) ([]*big.Int, error) {
	payload, err := blockInfoPayload(data)
	if err != nil {
		return nil, fmt.Errorf("read the scheduled base fees: %w", err)
	}
	if len(payload)%baseFeeLength != 0 {
		return nil, fmt.Errorf("scheduled base fees are %d bytes, not a multiple of %d", len(payload),
			baseFeeLength)
	}
	baseFees := make([]*big.Int, len(payload)/baseFeeLength)
	for i := range baseFees {
		baseFees[i] = new(big.Int).SetBytes(payload[i*baseFeeLength : (i+1)*baseFeeLength])
	}
	return baseFees, nil
}

// appendBaseFee appends a base fee's 32 big-endian bytes to data.
func appendBaseFee(data []byte, baseFee *big.Int) ([]byte, error) {
	if baseFee == nil {
		return nil, errors.New("base fee is nil")
	}
	if baseFee.Sign() < 0 || baseFee.BitLen() > 8*baseFeeLength {
		return nil, fmt.Errorf("base fee %s does not fit in an unsigned 256-bit integer", baseFee)
	}
	var raw [baseFeeLength]byte
	baseFee.FillBytes(raw[:])
	return append(data, raw[:]...), nil
}

// blockInfoPayload checks a stored block info value's version and returns the bytes after it.
func blockInfoPayload(data []byte) ([]byte, error) {
	if len(data) == 0 {
		return nil, errors.New("value is empty")
	}
	if data[0] != blockInfoSerializationVersion {
		return nil, fmt.Errorf("unsupported serialization version %d", data[0])
	}
	return data[1:], nil
}
