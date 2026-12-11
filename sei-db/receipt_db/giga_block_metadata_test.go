package receiptdb

import (
	"bytes"
	"encoding/binary"
	"encoding/hex"
	"math"
	"strings"
	"testing"
	"time"

	"github.com/ethereum/go-ethereum/common"

	"github.com/sei-protocol/sei-chain/sei-tendermint/libs/utils"

	"github.com/holiman/uint256"

	abevm "github.com/sei-protocol/sei-chain/sei-tendermint/autobahn/evm"

	atypes "github.com/sei-protocol/sei-chain/sei-tendermint/autobahn/types"
	"github.com/sei-protocol/sei-chain/sei-tendermint/libs/utils/require"
)

func TestBlockMetadataRejectsCorruptEncoding(t *testing.T) {
	block := BlockMetadata{EvmBlockHeader: abevm.EvmBlockHeader{GasLimit: 100_000, Height: 8, Timestamp: utils.OrPanic1(abevm.EvmTimestampFromTime(time.Unix(1_700_000_000, 123_456_789).UTC())), BaseFee: *uint256.NewInt(7)}, RoadHeight: 3}
	raw, err := block.MarshalBinary()
	require.NoError(t, err)
	for _, tc := range []struct {
		name   string
		change func([]byte)
	}{
		{"version", func(raw []byte) { raw[0]++ }},
		{"height", func(raw []byte) { binary.BigEndian.PutUint64(raw[blockMetadataHeightOffset:], 0) }},
		{"gas limit", func(raw []byte) { binary.BigEndian.PutUint64(raw[blockMetadataGasLimitOffset:], 0) }},
		{"gas used", func(raw []byte) { binary.BigEndian.PutUint64(raw[blockMetadataGasUsedOffset:], 100_001) }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			invalid := bytes.Clone(raw)
			tc.change(invalid)
			_, err := DecodeBlockMetadata(invalid)
			require.Error(t, err)
		})
	}
	for _, invalid := range [][]byte{nil, raw[:len(raw)-1], append(raw, 0)} {
		_, err := DecodeBlockMetadata(invalid)
		require.Error(t, err)
	}
}

func TestBlockMetadataRoadHeightRange(t *testing.T) {
	for _, road := range []atypes.RoadHeight{0, 1, math.MaxInt64 + 1, math.MaxUint64} {
		block := BlockMetadata{EvmBlockHeader: abevm.EvmBlockHeader{GasLimit: 100_000, Height: 1, Timestamp: utils.OrPanic1(abevm.EvmTimestampFromTime(time.Unix(1_700_000_000, 0).UTC()))}, RoadHeight: road}
		raw, err := block.MarshalBinary()
		require.NoError(t, err)
		decoded, err := DecodeBlockMetadata(raw)
		require.NoError(t, err)
		require.Equal(t, road, decoded.RoadHeight)
		require.Equal(t, abevm.EvmHeight(1), decoded.Height)
	}
}

func TestBlockMetadataBaseFeeBounds(t *testing.T) {
	for _, fee := range []uint256.Int{{}, *new(uint256.Int).SetAllOne()} {
		block := BlockMetadata{EvmBlockHeader: abevm.EvmBlockHeader{GasLimit: 100_000, Height: 1, Timestamp: utils.OrPanic1(abevm.EvmTimestampFromTime(time.Unix(1_700_000_000, 0).UTC())), BaseFee: fee}}
		raw, err := block.MarshalBinary()
		require.NoError(t, err)
		decoded, err := DecodeBlockMetadata(raw)
		require.NoError(t, err)
		require.Equal(t, fee, decoded.BaseFee)

	}
}

func TestBlockMetadataTimestampRange(t *testing.T) {
	for _, timestamp := range []abevm.EvmTimestamp{0, math.MaxInt64 + 1, math.MaxUint64} {
		block := BlockMetadata{EvmBlockHeader: abevm.EvmBlockHeader{Height: 1, Timestamp: timestamp, GasLimit: 100_000}}
		raw, err := block.MarshalBinary()
		require.NoError(t, err)
		decoded, err := DecodeBlockMetadata(raw)
		require.NoError(t, err)
		require.Equal(t, block, decoded)
	}
}

func TestBlockMetadataPreservesServedHash(t *testing.T) {
	block := BlockMetadata{
		EvmBlockHeader: abevm.EvmBlockHeader{Height: 8, Timestamp: 123_456_789, GasLimit: 100_000},
		RoadHeight:     3,
		Hash:           common.Hash{0xab},
	}
	require.NotEqual(t, block.EvmBlockHeader.Hash(), block.Hash)
	encoded, err := block.MarshalBinary()
	require.NoError(t, err)
	decoded, err := DecodeBlockMetadata(encoded)
	require.NoError(t, err)
	require.Equal(t, block, decoded)
}

func TestBlockMetadataEncoding(t *testing.T) {
	encoded, err := hex.DecodeString("01" + "0102030405060708" + "1112131415161718" +
		strings.Repeat("21", 32) + strings.Repeat("31", 32) + "4142434445464748" +
		"0102030405060708" + strings.Repeat("51", 256) + "6162636465666768" + strings.Repeat("71", 32) + "01")
	require.NoError(t, err)
	var block BlockMetadata
	block.Height = 0x0102030405060708
	block.Timestamp = 0x1112131415161718
	copy(block.ParentHash[:], bytes.Repeat([]byte{0x21}, 32))
	block.BaseFee.SetBytes(bytes.Repeat([]byte{0x31}, 32))
	block.GasLimit = 0x4142434445464748
	block.GasUsed = 0x0102030405060708
	copy(block.LogsBloom[:], bytes.Repeat([]byte{0x51}, 256))
	block.RoadHeight = 0x6162636465666768
	copy(block.Hash[:], bytes.Repeat([]byte{0x71}, 32))
	block.MoreInRoadBlock = true
	got, err := block.MarshalBinary()
	require.NoError(t, err)
	require.Equal(t, encoded, got)
	decoded, err := DecodeBlockMetadata(encoded)
	require.NoError(t, err)
	require.Equal(t, block, decoded)
}
