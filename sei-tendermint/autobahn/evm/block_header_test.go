package evm

import (
	"math"
	"testing"
	"time"

	"github.com/sei-protocol/sei-chain/sei-tendermint/libs/utils"

	"github.com/holiman/uint256"

	"github.com/ethereum/go-ethereum/common"
	ethtypes "github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/ethereum/go-ethereum/rlp"
	"github.com/sei-protocol/sei-chain/sei-tendermint/libs/utils/require"
)

func TestEvmBlockHeaderHashUsesOnlyHeight(t *testing.T) {
	const height = 0x0102030405060708
	want := crypto.Keccak256Hash([]byte{1, 2, 3, 4, 5, 6, 7, 8})
	require.Equal(t, want, (EvmBlockHeader{Height: height}).Hash())

	header := EvmBlockHeader{
		Height: height, Timestamp: 1_700_000_000_123_456_789, ParentHash: common.Hash{1},
		BaseFee: *uint256.NewInt(7), GasLimit: 30_000_000, GasUsed: 21_000,
		LogsBloom: ethtypes.Bloom{2}, TxRoot: common.Hash{3},
	}
	require.Equal(t, want, header.Hash())
	header.Height++
	require.NotEqual(t, want, header.Hash())
}

const testHeaderGasLimit = 30_000_000

func testBlockHeaderRef() EvmBlockHeader {
	return EvmBlockHeader{GasLimit: testHeaderGasLimit, Height: 1, Timestamp: utils.OrPanic1(EvmTimestampFromTime(time.Unix(1, 0)))}
}

func TestEvmTimestampConversions(t *testing.T) {
	for _, want := range []EvmTimestamp{0, 1, 1_700_000_000_123_456_789, math.MaxInt64, math.MaxInt64 + 1, math.MaxUint64} {
		got, err := EvmTimestampFromTime(want.ToTime())
		require.NoError(t, err)
		require.Equal(t, want, got)
		zoned, err := EvmTimestampFromTime(want.ToTime().In(time.FixedZone("test", 3600)))
		require.NoError(t, err)
		require.Equal(t, want, zoned)
	}
	for _, invalid := range []time.Time{time.Unix(-1, 999_999_999), EvmTimestamp(math.MaxUint64).ToTime().Add(time.Nanosecond)} {
		_, err := EvmTimestampFromTime(invalid)
		require.Error(t, err)
	}
}

func TestEvmTimestampAddNanoseconds(t *testing.T) {
	got, err := EvmTimestamp(math.MaxUint64 - 1).AddNanoseconds(1)
	require.NoError(t, err)
	require.Equal(t, EvmTimestamp(math.MaxUint64), got)
	_, err = got.AddNanoseconds(1)
	require.Error(t, err)
	_, err = EvmTimestamp(1).AddNanoseconds(math.MaxUint64)
	require.Error(t, err)
}

func TestEvmTimestampRLP(t *testing.T) {
	for _, nanos := range []uint64{0, 127, 128, math.MaxInt64, math.MaxInt64 + 1, math.MaxUint64} {
		want := utils.OrPanic1(rlp.EncodeToBytes(nanos))
		got, err := rlp.EncodeToBytes(EvmTimestamp(nanos))
		require.NoError(t, err)
		require.Equal(t, want, got)
		var decoded EvmTimestamp
		require.NoError(t, rlp.DecodeBytes(want, &decoded))
		require.Equal(t, nanos, decoded.UnixNano())
	}
	var decoded EvmTimestamp
	overflow := []byte{0x89, 1, 0, 0, 0, 0, 0, 0, 0, 0}
	require.Error(t, rlp.DecodeBytes(overflow, &decoded))
}

func TestEvmBlockHeaderPrevRandao(t *testing.T) {
	header := testBlockHeaderRef()
	header.Timestamp = 1_700_000_001_250_000_000
	require.Equal(t, common.HexToHash("0x013f59ded399d312ae39256c2eaaaff7c53dc0d2c8df9bf11b0f8536b402b8d5"), header.PrevRandao())
	next := header
	next.Timestamp += 1_000_000
	require.NotEqual(t, header.PrevRandao(), next.PrevRandao())
	zoned := header
	zoned.Timestamp = utils.OrPanic1(EvmTimestampFromTime(header.Timestamp.ToTime().In(time.FixedZone("UTC+5", 5*60*60))))
	require.Equal(t, header.PrevRandao(), zoned.PrevRandao())
}
