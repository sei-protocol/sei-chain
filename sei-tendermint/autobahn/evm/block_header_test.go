package evm

import (
	"encoding/json"
	"math/big"
	"testing"
	"time"

	"github.com/ethereum/go-ethereum/common"
	ethtypes "github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/ethereum/go-ethereum/rlp"
	"github.com/sei-protocol/sei-chain/sei-tendermint/autobahn/types"
	"github.com/sei-protocol/sei-chain/sei-tendermint/libs/utils"
	"github.com/sei-protocol/sei-chain/sei-tendermint/libs/utils/require"
)

func TestEVMBlockHeaderMatchesServedFields(t *testing.T) {
	block := testBlockHeaderRef()
	block.Height = 17
	block.UnixNano = 1_700_000_000_123_456_789
	block.ParentHash = common.Hash{1}
	block.PrevRandao = common.Hash{3}
	block.BaseFee = utils.Some(big.NewInt(1_000_000_000))
	bloom := ethtypes.Bloom{2}

	header := EVMBlockHeader(block, testHeaderGasLimit, 43_500, bloom)
	require.Equal(t, &ethtypes.Header{
		ParentHash: block.ParentHash,
		UncleHash:  ethtypes.EmptyUncleHash,
		Bloom:      bloom,
		Difficulty: new(big.Int),
		Number:     big.NewInt(17),
		GasLimit:   testHeaderGasLimit,
		GasUsed:    43_500,
		Time:       1_700_000_000,
		MixDigest:  block.PrevRandao,
		BaseFee:    big.NewInt(1_000_000_000),
	}, header)

	encoded, err := json.Marshal(header)
	require.NoError(t, err)
	var decoded ethtypes.Header
	require.NoError(t, json.Unmarshal(encoded, &decoded))
	require.Equal(t, header.Hash(), decoded.Hash())

	raw, err := rlp.EncodeToBytes(header)
	require.NoError(t, err)
	require.NoError(t, rlp.DecodeBytes(raw, &decoded))
	require.Equal(t, crypto.Keccak256Hash(raw), EVMBlockHash(block, testHeaderGasLimit, 43_500, bloom))
	require.Equal(t, header.Hash(), decoded.Hash())

	// Header consumers own their mutable big integers.
	header.BaseFee.SetUint64(1)
	header.Number.SetUint64(1)
	require.Equal(t, int64(1_000_000_000), block.BaseFee.OrPanic("base fee").Int64())
	require.Equal(t, types.RoadHeight(17), block.Height)
	require.Equal(t, uint64(1_700_000_000_123_456_789), block.UnixNano)
}

func TestEVMBlockHashDistinguishesBlocksWithEqualTimestamps(t *testing.T) {
	block := testBlockHeaderRef()
	block.UnixNano = 1_700_000_000_123_456_789
	block.PrevRandao = common.Hash{3}
	first := EVMBlockHash(block, testHeaderGasLimit, 0, ethtypes.Bloom{})

	block.Height++
	block.ParentHash = first
	second := EVMBlockHash(block, testHeaderGasLimit, 0, ethtypes.Bloom{})
	require.NotEqual(t, first, second)
	require.Equal(t, first, EVMBlockHeader(block, testHeaderGasLimit, 0, ethtypes.Bloom{}).ParentHash)
}

func TestEVMBlockHeaderDistinguishesAbsentAndZeroBaseFee(t *testing.T) {
	block := testBlockHeaderRef()
	block.BaseFee = utils.None[*big.Int]()
	absent := EVMBlockHeader(block, testHeaderGasLimit, 0, ethtypes.Bloom{})
	require.Nil(t, absent.BaseFee)

	block.BaseFee = utils.Some(new(big.Int))
	zero := EVMBlockHeader(block, testHeaderGasLimit, 0, ethtypes.Bloom{})
	require.NotNil(t, zero.BaseFee)
	require.Zero(t, zero.BaseFee.Sign())
	require.NotEqual(t, absent.Hash(), zero.Hash())
}

func TestEVMBlockHashCommitsHeaderFields(t *testing.T) {
	for _, field := range []string{"number", "parent", "timestamp", "randao", "base fee", "gas limit", "gas used", "bloom"} {
		t.Run(field, func(t *testing.T) {
			block := testBlockHeaderRef()
			first := EVMBlockHash(block, testHeaderGasLimit, 0, ethtypes.Bloom{})
			gasLimit := uint64(testHeaderGasLimit)
			var gasUsed uint64
			var bloom ethtypes.Bloom
			switch field {
			case "number":
				block.Height++
			case "parent":
				block.ParentHash = common.Hash{1}
			case "timestamp":
				block.UnixNano += uint64(time.Second)
			case "randao":
				block.PrevRandao = common.Hash{1}
			case "base fee":
				fee := block.BaseFee.OrPanic("base fee")
				fee.Add(fee, big.NewInt(1))
			case "gas limit":
				gasLimit++
			case "gas used":
				gasUsed++
			case "bloom":
				bloom[0] = 1
			}
			require.NotEqual(t, first, EVMBlockHash(block, gasLimit, gasUsed, bloom))
		})
	}
}

const testHeaderGasLimit = 30_000_000

func testBlockHeaderRef() BlockRef {
	return BlockRef{
		Height:   1,
		UnixNano: uint64(time.Second),
		BaseFee:  utils.Some(new(big.Int)),
	}
}
