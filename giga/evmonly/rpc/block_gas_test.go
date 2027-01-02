package rpc

import (
	"context"
	"errors"
	"maps"
	"math/big"
	"slices"
	"testing"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
	ethrpc "github.com/ethereum/go-ethereum/rpc"
	"github.com/stretchr/testify/require"

	"github.com/sei-protocol/sei-chain/giga/apphash/receipthash"
	"github.com/sei-protocol/sei-chain/giga/apphash/receipthash/receipttest"
	"github.com/sei-protocol/sei-chain/giga/evmonly"
	receiptdb "github.com/sei-protocol/sei-chain/sei-db/receipt_db"
	abevm "github.com/sei-protocol/sei-chain/sei-tendermint/autobahn/evm"
	"github.com/sei-protocol/sei-chain/sei-tendermint/libs/utils"
	"github.com/sei-protocol/sei-chain/sei-tendermint/rpc/coretypes"
)

func TestBlockGasRPCsCountReceiptsAtMatchingHeight(t *testing.T) {
	for _, tc := range []struct {
		name        string
		first       bool
		lastHeight  uint64
		replayFirst bool
		want        uint64
	}{
		{name: "last receipt matches", first: true, lastHeight: 9, want: 43_500},
		{name: "trailing replay of first transaction", first: true, lastHeight: 9, replayFirst: true, want: 43_500},
		{name: "trailing receipt missing", first: true, want: 21_000},
		{name: "trailing receipt from earlier block", first: true, lastHeight: 8, want: 21_000},
		{name: "trailing receipt from later block", first: true, lastHeight: 10, want: 21_000},
		{name: "no matching receipts", lastHeight: 8},
		{name: "all receipts missing"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, raw1, receipt1 := builtTransaction(t, receipttest.NewDummyReceiptBuilder(0))
			builder2 := receipttest.NewDummyReceiptBuilder(1)
			builder2.GasUsed = 22_500
			_, raw2, receipt2 := builtTransaction(t, builder2)
			store := evmonly.NewMemoryReceiptStore()
			byBlock := map[uint64][]receipthash.HashableReceipt{}
			if tc.first {
				byBlock[9] = append(byBlock[9], receipt1)
			}
			if tc.lastHeight != 0 {
				byBlock[tc.lastHeight] = append(byBlock[tc.lastHeight], receipt2)
			}
			if _, ok := byBlock[9]; !ok {
				byBlock[9] = nil
			}
			for _, height := range slices.Sorted(maps.Keys(byBlock)) {
				storeReceipts(t, store, height, byBlock[height]...)
			}
			trailing := raw2
			if tc.replayFirst {
				trailing = raw1
			}
			blockHash := common.HexToHash("0x9")
			block := &abevm.EvmBlock{
				Hash:   blockHash,
				Height: 9,
				Time:   time.Unix(1_700_000_000, 0),
				Txs:    []abevm.RawTx{raw1, raw2, trailing},
			}

			backend := fixedGasLimitBackend(t, 100_000, func(context.Context, *coretypes.RequestBlockInfo) (*abevm.EvmBlock, error) {
				return block, nil
			})
			backend.blockByHash = func(context.Context, *coretypes.RequestBlockByHash) (*abevm.EvmBlock, error) {
				return block, nil
			}
			backend.minGasPrice = func() *big.Int { return big.NewInt(1_000_000_000) }
			// Stored block stats and recomputation from block receipts must agree.
			for _, gasStore := range []receiptdb.GigaReceiptStore{store, &statslessCountingStore{GigaReceiptStore: store}} {
				backend.store = gasStore
				blocks := &blockAPI{backend: backend}
				for _, fullTx := range []bool{false, true} {
					byNumber, err := blocks.GetBlockByNumber(t.Context(), 9, fullTx)
					require.NoError(t, err)
					require.Equal(t, hexutil.Uint64(tc.want), byNumber["gasUsed"])
					byHash, err := blocks.GetBlockByHash(t.Context(), blockHash, fullTx)
					require.NoError(t, err)
					require.Equal(t, hexutil.Uint64(tc.want), byHash["gasUsed"])
				}
			}
			backend.store = store
			history, err := (&infoAPI{backend: backend}).FeeHistory(t.Context(), 1, ethrpc.BlockNumber(9), nil)
			require.NoError(t, err)
			require.Equal(t, []float64{float64(tc.want) / 100_000}, history.GasUsedRatio)
		})
	}
}

func TestBlockGasRPCsPropagateReceiptReadErrors(t *testing.T) {
	_, raw := testSignedTransaction(t)
	_, trailing := secondSignedTransaction(t)
	readErr := errors.New("receipt read failed")
	memory := evmonly.NewMemoryReceiptStore()
	require.NoError(t, memory.SetLatestVersion(9))
	store := stubBlockReceiptsStore{
		GigaReceiptStore: memory,
		blockReceipts: func(uint64) (utils.Option[[]receipthash.IndexedReceipt], error) {
			return utils.None[[]receipthash.IndexedReceipt](), readErr
		},
	}
	block := &abevm.EvmBlock{
		Height: 9,
		Time:   time.Unix(1_700_000_000, 0),
		Txs:    []abevm.RawTx{raw, trailing},
	}

	backend := fixedGasLimitBackend(t, 100_000, func(context.Context, *coretypes.RequestBlockInfo) (*abevm.EvmBlock, error) {
		return block, nil
	})
	backend.minGasPrice = func() *big.Int { return big.NewInt(1_000_000_000) }
	backend.store = store
	for _, fullTx := range []bool{false, true} {
		_, err := (&blockAPI{backend: backend}).GetBlockByNumber(t.Context(), 9, fullTx)
		require.ErrorIs(t, err, readErr)
	}
}

func TestBlockGasRPCsSkipUnavailableReceiptHeights(t *testing.T) {
	for _, tc := range []struct {
		name     string
		latest   uint64
		earliest uint64
	}{
		{name: "pending", latest: 8},
		{name: "pruned", latest: 10, earliest: 10},
	} {
		t.Run(tc.name, func(t *testing.T) {
			memory := evmonly.NewMemoryReceiptStore()
			require.NoError(t, memory.SetLatestVersion(tc.latest))
			require.NoError(t, memory.SetEarliestVersion(tc.earliest))
			store := &countingReceiptStore{GigaReceiptStore: memory}
			_, raw := testSignedTransaction(t)
			block := &abevm.EvmBlock{
				Height: 9,
				Time:   time.Unix(1_700_000_000, 0),
				Txs:    make([]abevm.RawTx, 100),
			}

			for i := range block.Txs {
				block.Txs[i] = raw
			}
			backend := fixedGasLimitBackend(t, 100_000, func(context.Context, *coretypes.RequestBlockInfo) (*abevm.EvmBlock, error) {
				return block, nil
			})
			backend.minGasPrice = func() *big.Int { return big.NewInt(1_000_000_000) }
			backend.store = store
			got, err := (&blockAPI{backend: backend}).GetBlockByNumber(t.Context(), 9, false)
			require.NoError(t, err)
			require.Equal(t, hexutil.Uint64(0), got["gasUsed"])
			require.Zero(t, store.reads)
			// Gas lookup also skips decoding transactions for unavailable heights.
			block.Txs[99] = abevm.RawTx("invalid transaction")
			totals, err := blockTotals(t.Context(), backend, block)
			require.NoError(t, err)
			require.Zero(t, totals.gasUsed)
		})
	}
}
