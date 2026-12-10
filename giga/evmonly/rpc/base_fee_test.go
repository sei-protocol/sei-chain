package rpc

import (
	"context"
	"errors"
	"math/big"
	"testing"

	tmutils "github.com/sei-protocol/sei-chain/sei-tendermint/libs/utils"

	"github.com/sei-protocol/sei-chain/giga/evmonly"
	abevm "github.com/sei-protocol/sei-chain/sei-tendermint/autobahn/evm"
	"github.com/stretchr/testify/require"

	receiptdb "github.com/sei-protocol/sei-chain/sei-db/receipt_db"

	receipttypes "github.com/sei-protocol/sei-chain/sei-db/receipt_db/types"
)

// A block's base fee is the one its stats recorded; without one, the latest committed block's,
// or the next block's past it.
func TestBlockBaseFee(t *testing.T) {
	store := evmonly.NewMemoryReceiptStore()
	setBlockBaseFee(t, store, 1, 7)
	require.NoError(t, store.SetReceipts(t.Context(), 2, tmutils.None[*big.Int](), nil))
	backend := &testBackend{
		blockNumber: func() uint64 { return 2 },
		baseFee:     func() *big.Int { return big.NewInt(8) },
		nextBaseFee: func() *big.Int { return big.NewInt(9) },
	}

	for height, want := range map[abevm.EvmHeight]int64{1: 7, 2: 8, 3: 9} {
		got, err := blockBaseFee(t.Context(), backend, store, height)
		require.NoError(t, err)
		require.Equal(t, big.NewInt(want), got, "block %d", height)
	}
}

type failingBlockStatsStore struct {
	receiptdb.GigaReceiptStore
}

func (failingBlockStatsStore) GetBlockStats(context.Context, abevm.EvmHeight) (receipttypes.BlockStats, error) {
	return receipttypes.BlockStats{}, errors.New("disk failed")
}

func TestBlockBaseFeeReturnsAStoreError(t *testing.T) {
	_, err := blockBaseFee(t.Context(), &testBackend{}, failingBlockStatsStore{}, 1)

	require.ErrorContains(t, err, "disk failed")
}
