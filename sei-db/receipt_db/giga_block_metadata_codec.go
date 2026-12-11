package receiptdb

import (
	"encoding/binary"
	"fmt"

	"github.com/ethereum/go-ethereum/common"
	ethtypes "github.com/ethereum/go-ethereum/core/types"
	abevm "github.com/sei-protocol/sei-chain/sei-tendermint/autobahn/evm"
	"github.com/sei-protocol/sei-chain/sei-tendermint/autobahn/types"
)

// Metadata v1 uses fixed-width fields, with all integers in big-endian order:
// [version:1][height:8][timestamp:8][parentHash:32][baseFee:32]
// [gasLimit:8][gasUsed:8][logsBloom:256][roadHeight:8][hash:32][moreInRoadBlock:1].
const (
	blockMetadataVersion          byte = 1
	blockMetadataHeightOffset          = 1
	blockMetadataTimestampOffset       = blockMetadataHeightOffset + 8
	blockMetadataParentHashOffset      = blockMetadataTimestampOffset + 8
	blockMetadataBaseFeeOffset         = blockMetadataParentHashOffset + common.HashLength
	blockMetadataGasLimitOffset        = blockMetadataBaseFeeOffset + 32
	blockMetadataGasUsedOffset         = blockMetadataGasLimitOffset + 8
	blockMetadataLogsBloomOffset       = blockMetadataGasUsedOffset + 8
	blockMetadataRoadHeightOffset      = blockMetadataLogsBloomOffset + ethtypes.BloomByteLength
	blockMetadataHashOffset            = blockMetadataRoadHeightOffset + 8
	blockMetadataLen                   = blockMetadataMoreOffset + 1
	blockMetadataMoreOffset            = blockMetadataHashOffset + common.HashLength
)

// MarshalBinary encodes a block's metadata, including its full-precision timestamp.
func (b BlockMetadata) MarshalBinary() ([]byte, error) {
	if err := b.Validate(); err != nil {
		return nil, err
	}
	raw := make([]byte, blockMetadataLen)
	raw[0] = blockMetadataVersion
	binary.BigEndian.PutUint64(raw[blockMetadataHeightOffset:], uint64(b.Height))
	binary.BigEndian.PutUint64(raw[blockMetadataTimestampOffset:], uint64(b.Timestamp))
	copy(raw[blockMetadataParentHashOffset:], b.ParentHash[:])
	baseFee := b.BaseFee.Bytes32()
	copy(raw[blockMetadataBaseFeeOffset:], baseFee[:])
	binary.BigEndian.PutUint64(raw[blockMetadataGasLimitOffset:], b.GasLimit)
	binary.BigEndian.PutUint64(raw[blockMetadataGasUsedOffset:], b.GasUsed)
	copy(raw[blockMetadataLogsBloomOffset:], b.LogsBloom[:])
	binary.BigEndian.PutUint64(raw[blockMetadataRoadHeightOffset:], uint64(b.RoadHeight))
	copy(raw[blockMetadataHashOffset:], b.Hash[:])
	if b.MoreInRoadBlock {
		raw[blockMetadataMoreOffset] = 1
	}
	return raw, nil
}

// DecodeBlockMetadata decodes and validates a stored block's metadata.
func DecodeBlockMetadata(raw []byte) (BlockMetadata, error) {
	if len(raw) != blockMetadataLen {
		return BlockMetadata{}, fmt.Errorf("EVM block metadata has %d bytes, want %d", len(raw), blockMetadataLen)
	}
	if raw[0] != blockMetadataVersion {
		return BlockMetadata{}, fmt.Errorf("unsupported EVM block metadata version %d", raw[0])
	}
	var block BlockMetadata
	block.Height = abevm.EvmHeight(binary.BigEndian.Uint64(raw[blockMetadataHeightOffset:]))
	block.Timestamp = abevm.EvmTimestamp(binary.BigEndian.Uint64(raw[blockMetadataTimestampOffset:]))
	copy(block.ParentHash[:], raw[blockMetadataParentHashOffset:blockMetadataBaseFeeOffset])
	block.BaseFee.SetBytes32(raw[blockMetadataBaseFeeOffset:blockMetadataGasLimitOffset])
	block.GasLimit = binary.BigEndian.Uint64(raw[blockMetadataGasLimitOffset:])
	block.GasUsed = binary.BigEndian.Uint64(raw[blockMetadataGasUsedOffset:])
	copy(block.LogsBloom[:], raw[blockMetadataLogsBloomOffset:blockMetadataRoadHeightOffset])
	block.RoadHeight = types.RoadHeight(binary.BigEndian.Uint64(raw[blockMetadataRoadHeightOffset:]))
	copy(block.Hash[:], raw[blockMetadataHashOffset:blockMetadataMoreOffset])
	switch raw[blockMetadataMoreOffset] {
	case 0:
	case 1:
		block.MoreInRoadBlock = true
	default:
		return BlockMetadata{}, fmt.Errorf("invalid EVM block metadata continuation flag %d", raw[blockMetadataMoreOffset])
	}
	if err := block.Validate(); err != nil {
		return BlockMetadata{}, err
	}
	return block, nil
}
