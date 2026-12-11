package rpc

import (
	"encoding/json"
	"math/big"
	"testing"
	"time"

	"github.com/ethereum/go-ethereum/common"
	ethtypes "github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/ethereum/go-ethereum/rlp"
	"github.com/holiman/uint256"

	abevm "github.com/sei-protocol/sei-chain/sei-tendermint/autobahn/evm"
	"github.com/sei-protocol/sei-chain/sei-tendermint/libs/utils"
	"github.com/sei-protocol/sei-chain/sei-tendermint/libs/utils/require"
)

func TestTraceBlockConversion(t *testing.T) {
	txs := []*ethtypes.Transaction{
		ethtypes.NewTx(&ethtypes.LegacyTx{Nonce: 2, Gas: 21_000, GasPrice: big.NewInt(7)}),
		ethtypes.NewTx(&ethtypes.DynamicFeeTx{ChainID: big.NewInt(1), Nonce: 1, Gas: 30_000, GasFeeCap: big.NewInt(9), GasTipCap: big.NewInt(2)}),
	}
	for _, count := range []int{0, len(txs)} {
		block := abevm.EvmBlock{EvmBlockHeader: traceHeaderFixture(), Hash: common.Hash{1}}
		for _, tx := range txs[:count] {
			raw, err := tx.MarshalBinary()
			require.NoError(t, err)
			block.Txs = append(block.Txs, raw)
		}
		converted, err := toEthBlock(block)
		require.NoError(t, err)
		require.Equal(t, block.Hash, converted.Hash())
		require.NotEqual(t, block.EvmBlockHeader.Hash(), converted.Hash())
		require.Len(t, converted.Transactions(), count)
		for i, tx := range converted.Transactions() {
			require.Equal(t, txs[i].Hash(), tx.Hash())
		}
	}
}

func TestTraceBlockConversionRejectsInvalidTransactions(t *testing.T) {
	valid, err := ethtypes.NewTx(&ethtypes.LegacyTx{GasPrice: big.NewInt(7)}).MarshalBinary()
	require.NoError(t, err)
	block := abevm.EvmBlock{EvmBlockHeader: traceHeaderFixture(), Txs: []abevm.RawTx{valid, abevm.RawTx("invalid")}}
	converted, err := toEthBlock(block)
	require.Error(t, err)
	require.Nil(t, converted)
}

func TestTraceBlockHeaderMatchesServedFields(t *testing.T) {
	block := traceHeaderFixture()
	block.Height = 17
	block.Timestamp = utils.OrPanic1(abevm.EvmTimestampFromTime(time.Unix(1_700_000_000, 123_456_789)))
	block.ParentHash = common.Hash{1}
	block.BaseFee = *uint256.NewInt(1_000_000_000)
	bloom := ethtypes.Bloom{2}
	block.GasUsed = 43_500
	block.LogsBloom = bloom

	converted, err := toEthBlock(abevm.EvmBlock{EvmBlockHeader: block})
	require.NoError(t, err)
	header := converted.Header()
	require.Equal(t, &ethtypes.Header{
		ParentHash: block.ParentHash,
		UncleHash:  ethtypes.EmptyUncleHash,
		Bloom:      bloom,
		Difficulty: new(big.Int),
		Number:     big.NewInt(17),
		GasLimit:   traceGasLimit,
		GasUsed:    43_500,
		Time:       1_700_000_000,
		MixDigest:  block.PrevRandao(),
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
	require.Equal(t, crypto.Keccak256Hash(raw), header.Hash())
	require.Equal(t, header.Hash(), decoded.Hash())

	// Header consumers own their mutable big integers.
	header.BaseFee.SetUint64(1)
	header.Number.SetUint64(1)
	require.Equal(t, uint64(1_000_000_000), block.BaseFee.Uint64())
	require.Equal(t, abevm.EvmHeight(17), block.Height)
	require.Equal(t, time.Unix(1_700_000_000, 123_456_789).UTC(), block.Timestamp.ToTime())
}

func TestTraceBlockHeaderIncludesZeroBaseFee(t *testing.T) {
	block := traceHeaderFixture()
	converted, err := toEthBlock(abevm.EvmBlock{EvmBlockHeader: block})
	require.NoError(t, err)
	header := converted.Header()
	require.NotNil(t, header.BaseFee)
	require.Zero(t, header.BaseFee.Sign())
}

func traceHeaderFixture() abevm.EvmBlockHeader {
	return abevm.EvmBlockHeader{Height: 1, Timestamp: 1_000_000_000, GasLimit: traceGasLimit}
}
