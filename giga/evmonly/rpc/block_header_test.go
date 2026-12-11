package rpc

import (
	"context"
	"encoding/json"
	"math/big"
	"testing"
	"time"

	"github.com/holiman/uint256"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
	ethtypes "github.com/ethereum/go-ethereum/core/types"
	"github.com/stretchr/testify/require"

	abevm "github.com/sei-protocol/sei-chain/sei-tendermint/autobahn/evm"
	"github.com/sei-protocol/sei-chain/sei-tendermint/rpc/coretypes"
)

func TestServedHeaderMatchesEVMBlockHash(t *testing.T) {
	blockTime := time.Unix(1_700_000_000, 123_456_789)
	block, _, _, store := multiTxBlock(t, 9, common.Hash{1}, blockTime, 7)
	block.ParentHash = common.Hash{2}
	backend := fixedGasLimitBackend(t, 35_000_000, func(context.Context, *coretypes.RequestBlockInfo) (*abevm.EvmBlock, error) {
		return block, nil
	})
	api := &blockAPI{backend: backend, store: fixtureStore(backend, store)}
	gasUsed, bloom, err := blockTotals(t.Context(), store, block)
	require.NoError(t, err)
	baseFee := big.NewInt(7)
	backend.baseFee = func() *big.Int { return baseFee }
	block.GasLimit = backend.EvmGasLimit()
	block.GasUsed = gasUsed
	block.LogsBloom = bloom
	block.BaseFee = *uint256.MustFromBig(baseFee)
	block.Hash = block.EvmBlockHeader.Hash()

	for _, fullTx := range []bool{false, true} {
		encoded, err := api.encodeBlock(t.Context(), block, fullTx)
		require.NoError(t, err)
		assertHeaderHash(t, encoded, block.Hash)
		require.Equal(t, hexutil.Uint64(blockTime.UnixMilli()), encoded["milliTimestamp"])
		require.Equal(t, hexutil.Uint64(block.Timestamp), encoded["nanoTimestamp"])
		require.Equal(t, hexutil.Bytes{}, encoded["extraData"])
	}

	header := encodeHeader(block)
	assertHeaderHash(t, header, block.Hash)
}

func assertHeaderHash(t *testing.T, fields map[string]any, want common.Hash) {
	t.Helper()
	encoded, err := json.Marshal(fields)
	require.NoError(t, err)
	var header ethtypes.Header
	require.NoError(t, json.Unmarshal(encoded, &header))
	var extensions struct {
		NanoTimestamp hexutil.Uint64 `json:"nanoTimestamp"`
	}
	require.NoError(t, json.Unmarshal(encoded, &extensions))
	fee, overflow := uint256.FromBig(header.BaseFee)
	require.False(t, overflow)
	native := abevm.EvmBlockHeader{
		Height: abevm.EvmHeight(header.Number.Uint64()), Timestamp: abevm.EvmTimestamp(extensions.NanoTimestamp),
		ParentHash: header.ParentHash, BaseFee: *fee,
		GasLimit: header.GasLimit, GasUsed: header.GasUsed, LogsBloom: header.Bloom,
	}
	require.Equal(t, want, native.Hash())
	require.Equal(t, native.Timestamp.Unix(), header.Time)
	require.Equal(t, hexutil.Uint64(native.Timestamp.UnixMilli()), fields["milliTimestamp"])
	require.Equal(t, want, fields["hash"])
}
