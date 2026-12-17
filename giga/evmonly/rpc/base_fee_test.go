package rpc

import (
	"context"
	"errors"
	"math/big"
	"testing"

	receiptfixture "github.com/sei-protocol/sei-chain/sei-db/receipt_db/testutil"

	"github.com/stretchr/testify/require"

	"github.com/sei-protocol/sei-chain/giga/evmonly"
	sdk "github.com/sei-protocol/sei-chain/sei-cosmos/types"
	receiptdb "github.com/sei-protocol/sei-chain/sei-db/receipt_db"
	receipttypes "github.com/sei-protocol/sei-chain/sei-db/receipt_db/types"
	abevm "github.com/sei-protocol/sei-chain/sei-tendermint/autobahn/evm"
)

// A block's base fee is the one its stats recorded; without one, the latest committed block's,
// or the next block's past it.
func TestBlockBaseFee(t *testing.T) {
	store := evmonly.NewMemoryReceiptStore()
	setBlockBaseFee(t, store, 1, 7)
	require.NoError(t, receiptfixture.SetReceipts(store, sdk.Context{}.WithContext(t.Context()).WithBlockHeight(2), nil))
	backend := &testBackend{
		blockNumber: func() uint64 { return 2 },
		baseFee:     func() *big.Int { return big.NewInt(8) },
		nextBaseFee: func() *big.Int { return big.NewInt(9) },
		store:       store,
	}

	for height, want := range map[abevm.EvmHeight]int64{1: 7, 2: 8, 3: 9} {
		got, err := blockBaseFee(t.Context(), backend, height)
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
	_, err := blockBaseFee(t.Context(), &testBackend{store: failingBlockStatsStore{}}, 1)

	require.ErrorContains(t, err, "disk failed")
}
