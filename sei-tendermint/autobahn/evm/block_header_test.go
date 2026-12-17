package evm

import (
	"math"
	"testing"
	"time"

	"github.com/sei-protocol/sei-chain/sei-tendermint/libs/utils"

	"github.com/holiman/uint256"

	"github.com/ethereum/go-ethereum/common"
	ethtypes "github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/rlp"
	"github.com/sei-protocol/sei-chain/sei-tendermint/libs/utils/require"
)

func TestEVMBlockHashDistinguishesBlocksWithEqualTimestamps(t *testing.T) {
	block := testBlockHeaderRef()
	block.Timestamp = utils.OrPanic1(EvmTimestampFromTime(time.Unix(1_700_000_000, 123_456_789)))
	first := block.Hash()

	block.Height++
	block.ParentHash = first
	second := block.Hash()
	require.NotEqual(t, first, second)
}

func TestEVMBlockHashCommitsHeaderFields(t *testing.T) {
	for _, field := range []string{"number", "parent", "timestamp", "base fee", "gas limit", "gas used", "bloom", "transaction root"} {
		t.Run(field, func(t *testing.T) {
			block := testBlockHeaderRef()
			first := block.Hash()
			gasLimit := uint64(testHeaderGasLimit)
			var gasUsed uint64
			var bloom ethtypes.Bloom
			switch field {
			case "number":
				block.Height++
			case "parent":
				block.ParentHash = common.Hash{1}
			case "timestamp":
				block.Timestamp++
			case "base fee":
				block.BaseFee.AddUint64(&block.BaseFee, 1)
			case "gas limit":
				gasLimit++
			case "gas used":
				gasUsed++
			case "bloom":
				bloom[0] = 1
			case "transaction root":
				block.TxRoot = common.Hash{1}
			}
			block.GasLimit = gasLimit
			block.GasUsed = gasUsed
			block.LogsBloom = bloom
			require.NotEqual(t, first, block.Hash())
		})
	}
}

const testHeaderGasLimit = 30_000_000

func testBlockHeaderRef() EvmBlockHeader {
	return EvmBlockHeader{GasLimit: testHeaderGasLimit, Height: 1, Timestamp: utils.OrPanic1(EvmTimestampFromTime(time.Unix(1, 0)))}
}

func TestEvmTimestampConversions(t *testing.T) {
	for _, want := range []EvmTimestamp{0, 1, 1_700_000_000_123_456_789, math.MaxInt64} {
		got, err := EvmTimestampFromTime(want.ToTime())
		require.NoError(t, err)
		require.Equal(t, want, got)
		zoned, err := EvmTimestampFromTime(want.ToTime().In(time.FixedZone("test", 3600)))
		require.NoError(t, err)
		require.Equal(t, want, zoned)
	}
	for _, invalid := range []time.Time{time.Unix(-1, 999_999_999), EvmTimestamp(math.MaxInt64).ToTime().Add(time.Nanosecond)} {
		_, err := EvmTimestampFromTime(invalid)
		require.Error(t, err)
	}
}

func TestEvmTimestampAddNanoseconds(t *testing.T) {
	got, err := EvmTimestamp(math.MaxInt64 - 1).AddNanoseconds(1)
	require.NoError(t, err)
	require.Equal(t, EvmTimestamp(math.MaxInt64), got)
	_, err = got.AddNanoseconds(1)
	require.Error(t, err)
	_, err = EvmTimestamp(1).AddNanoseconds(math.MaxUint64)
	require.Error(t, err)
}

func TestEvmTimestampRLP(t *testing.T) {
	for _, nanos := range []uint64{0, 127, 128, math.MaxInt64} {
		want := utils.OrPanic1(rlp.EncodeToBytes(nanos))
		got, err := rlp.EncodeToBytes(EvmTimestamp(nanos)) //nolint:gosec // The test values fit in int64.
		require.NoError(t, err)
		require.Equal(t, want, got)
		var decoded EvmTimestamp
		require.NoError(t, rlp.DecodeBytes(want, &decoded))
		require.Equal(t, nanos, decoded.UnixNano())
	}
	var decoded EvmTimestamp
	overflow := utils.OrPanic1(rlp.EncodeToBytes(uint64(math.MaxInt64) + 1))
	require.Error(t, rlp.DecodeBytes(overflow, &decoded))
	_, err := rlp.EncodeToBytes(EvmTimestamp(-1))
	require.Error(t, err)
}

func TestEvmBlockHeaderHashChangeDetector(t *testing.T) {
	maximum := EvmBlockHeader{Height: math.MaxUint64, Timestamp: math.MaxInt64, GasLimit: math.MaxUint64, GasUsed: math.MaxUint64}
	maximum.BaseFee.SetAllOne()
	for i := range maximum.ParentHash {
		maximum.ParentHash[i] = 0xff
	}
	for i := range maximum.LogsBloom {
		maximum.LogsBloom[i] = 0xff
	}
	// Fixed hashes pin the consensus encoding: height, nanoseconds, parent hash,
	// base fee, gas limit, gas used, bloom, transaction root. Encoding changes require protocol review.
	for _, tc := range []struct {
		name   string
		header EvmBlockHeader
		hash   string
	}{
		{name: "zero", hash: "0x4ed4b7d348014b389d593b72be1106eaa30f9041b5c0ac05529b76b9b03c9f7c"},
		{
			name: "representative",
			header: EvmBlockHeader{
				Height: 17, Timestamp: 1_700_000_000_123_456_789, ParentHash: common.Hash{1}, BaseFee: *uint256.NewInt(1_000_000_000),
				GasLimit: 30_000_000, GasUsed: 43_500, LogsBloom: ethtypes.Bloom{2},
			},
			hash: "0x8a7ae0d9255d006afbaafcec5f11aaf29ef8569e71a5dcf941908da4366c9cc4",
		},
		{
			name: "rlp boundaries",
			header: EvmBlockHeader{
				Height: 127, Timestamp: 128, ParentHash: common.Hash{0: 0x12, 31: 0x34}, BaseFee: *uint256.NewInt(129),
				GasLimit: 65_536, GasUsed: 255, LogsBloom: ethtypes.Bloom{0: 0x56, 255: 0x78},
			},
			hash: "0x65aafe4b77ce2ec963b7119b6b5fcab2c42e53e1c44b6773ac9fa006d63fb4f0",
		},
		{name: "maximum", header: maximum, hash: "0xee09523081621150efc131fd2921e7128f90c19ae864c05b8423d21469ff2a15"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			require.Equal(t, common.HexToHash(tc.hash), tc.header.Hash())
		})
	}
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
