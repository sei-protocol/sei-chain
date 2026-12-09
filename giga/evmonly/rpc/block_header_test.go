package rpc

import (
	"context"
	"encoding/json"
	"math/big"
	"testing"
	"time"

	"github.com/sei-protocol/sei-chain/sei-tendermint/libs/utils"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
	ethtypes "github.com/ethereum/go-ethereum/core/types"
	"github.com/stretchr/testify/require"

	"github.com/sei-protocol/sei-chain/giga/evmonly"
	abevm "github.com/sei-protocol/sei-chain/sei-tendermint/autobahn/evm"
	"github.com/sei-protocol/sei-chain/sei-tendermint/rpc/coretypes"
)

func TestServedHeaderMatchesEVMBlockHash(t *testing.T) {
	blockTime := time.Unix(1_700_000_000, 123_456_789)
	block, _, _, store := multiTxBlock(t, 9, common.Hash{1}, blockTime)
	block.ParentHash = common.Hash{2}
	backend := fixedGasLimitBackend(t, 35_000_000, func(context.Context, *coretypes.RequestBlockInfo) (*abevm.EvmBlock, error) {
		return block, nil
	})
	api := &blockAPI{backend: backend, store: store}
	gasUsed, bloom, err := blockTotals(t.Context(), store, block)
	require.NoError(t, err)
	baseFee := big.NewInt(7)
	backend.baseFee = func() *big.Int { return baseFee }
	block.Hash = abevm.EVMBlockHash(abevm.BlockRef{
		Height:     9,
		UnixNano:   uint64(blockTime.UnixNano()),
		ParentHash: block.ParentHash,
		BaseFee:    utils.Some(baseFee),
		PrevRandao: evmonly.PrevRandao(blockTime),
	}, backend.EvmGasLimit(), gasUsed, bloom)

	for _, fullTx := range []bool{false, true} {
		encoded, err := api.encodeBlock(t.Context(), block, fullTx)
		require.NoError(t, err)
		assertHeaderHash(t, encoded, block.Hash)
		require.Equal(t, hexutil.Uint64(blockTime.UnixMilli()), encoded["milliTimestamp"])
		require.Equal(t, hexutil.Bytes{}, encoded["extraData"])
	}

	header, err := encodeHeader(t.Context(), backend, store, block, gasUsed, bloom)
	require.NoError(t, err)
	assertHeaderHash(t, header, block.Hash)
}

func assertHeaderHash(t *testing.T, fields map[string]any, want common.Hash) {
	t.Helper()
	encoded, err := json.Marshal(fields)
	require.NoError(t, err)
	var header ethtypes.Header
	require.NoError(t, json.Unmarshal(encoded, &header))
	require.Equal(t, want, header.Hash())
	require.Equal(t, want, fields["hash"])
}
