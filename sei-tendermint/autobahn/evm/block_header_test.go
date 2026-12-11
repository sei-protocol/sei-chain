package evm

import (
	"math"
	"testing"
	"time"

	"github.com/sei-protocol/sei-chain/sei-tendermint/libs/utils"

	"github.com/holiman/uint256"

	"github.com/ethereum/go-ethereum/common"
	ethtypes "github.com/ethereum/go-ethereum/core/types"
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
	for _, field := range []string{"number", "parent", "timestamp", "base fee", "gas limit", "gas used", "bloom"} {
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
	for _, want := range []EvmTimestamp{0, 1, 1_700_000_000_123_456_789, math.MaxInt64, math.MaxUint64} {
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

func TestEvmBlockHeaderHashChangeDetector(t *testing.T) {
	maximum := EvmBlockHeader{Height: math.MaxUint64, Timestamp: math.MaxUint64, GasLimit: math.MaxUint64, GasUsed: math.MaxUint64}
	maximum.BaseFee.SetAllOne()
	for i := range maximum.ParentHash {
		maximum.ParentHash[i] = 0xff
	}
	for i := range maximum.LogsBloom {
		maximum.LogsBloom[i] = 0xff
	}
	// Fixed hashes pin the consensus encoding: height, nanoseconds, parent hash,
	// base fee, gas limit, gas used, bloom. Encoding changes require protocol review.
	for _, tc := range []struct {
		name   string
		header EvmBlockHeader
		hash   string
	}{
		{name: "zero", hash: "0x13ca3b1479b05b6706079ede8964fe42330184c0baf7a4f9168bdac63f738327"},
		{
			name: "representative",
			header: EvmBlockHeader{
				Height: 17, Timestamp: 1_700_000_000_123_456_789, ParentHash: common.Hash{1}, BaseFee: *uint256.NewInt(1_000_000_000),
				GasLimit: 30_000_000, GasUsed: 43_500, LogsBloom: ethtypes.Bloom{2},
			},
			hash: "0xcc098b29b21063b3b9c57cd5f187fe82cbf6dfa45977dfb37fd29a09c1796ff3",
		},
		{
			name: "rlp boundaries",
			header: EvmBlockHeader{
				Height: 127, Timestamp: 128, ParentHash: common.Hash{0: 0x12, 31: 0x34}, BaseFee: *uint256.NewInt(129),
				GasLimit: 65_536, GasUsed: 255, LogsBloom: ethtypes.Bloom{0: 0x56, 255: 0x78},
			},
			hash: "0xa7ee8d34cbbb75462b8bc08a7f5ceaea85e3ad2516242d9feeccbbae2dbd9bf7",
		},
		{name: "maximum", header: maximum, hash: "0xb3193e00b23adce171f987dfb70ba216ab48efcf2d6777319cca62bc99749597"},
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
