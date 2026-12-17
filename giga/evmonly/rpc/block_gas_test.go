package rpc

import (
	"context"
	"errors"
	"math/big"
	"testing"
	"time"

	receiptfixture "github.com/sei-protocol/sei-chain/sei-db/receipt_db/testutil"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
	ethrpc "github.com/ethereum/go-ethereum/rpc"
	"github.com/stretchr/testify/require"

	"github.com/sei-protocol/sei-chain/giga/evmonly"
	sdk "github.com/sei-protocol/sei-chain/sei-cosmos/types"
	receiptdb "github.com/sei-protocol/sei-chain/sei-db/receipt_db"
	receipttypes "github.com/sei-protocol/sei-chain/sei-db/receipt_db/types"
	abevm "github.com/sei-protocol/sei-chain/sei-tendermint/autobahn/evm"
	"github.com/sei-protocol/sei-chain/sei-tendermint/libs/utils"
	"github.com/sei-protocol/sei-chain/sei-tendermint/rpc/coretypes"
	evmtypes "github.com/sei-protocol/sei-chain/x/evm/types"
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
			tx1, raw1 := testSignedTransaction(t)
			tx2, raw2 := secondSignedTransaction(t)
			store := evmonly.NewMemoryReceiptStore()
			var records []receipttypes.ReceiptRecord
			if tc.first {
				records = append(records, receipttypes.ReceiptRecord{TxHash: tx1.Hash(), Receipt: &evmtypes.Receipt{
					TxHashHex: tx1.Hash().Hex(), BlockNumber: 9, GasUsed: 21_000, CumulativeGasUsed: 21_000,
				}})
			}
			if tc.lastHeight != 0 {
				records = append(records, receipttypes.ReceiptRecord{TxHash: tx2.Hash(), Receipt: &evmtypes.Receipt{
					TxHashHex: tx2.Hash().Hex(), BlockNumber: tc.lastHeight, TransactionIndex: 1, GasUsed: 22_500, CumulativeGasUsed: 43_500,
				}})
			}
			require.NoError(t, receiptfixture.SetReceipts(store, sdk.Context{}.WithContext(t.Context()).WithBlockHeight(9), records))
			trailing := raw2
			if tc.replayFirst {
				trailing = raw1
			}
			blockHash := common.HexToHash("0x9")
			block := &abevm.EvmBlock{
				EvmBlockHeader: abevm.EvmBlockHeader{
					Height:    9,
					Timestamp: utils.OrPanic1(abevm.EvmTimestampFromTime(time.Unix(1_700_000_000, 0))),
				},

				Txs: []abevm.RawTx{raw1, raw2, trailing},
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
		blockReceipts: func(uint64) (utils.Option[[]receipttypes.ReceiptRecord], error) {
			return utils.None[[]receipttypes.ReceiptRecord](), readErr
		},
	}
	block := &abevm.EvmBlock{
		EvmBlockHeader: abevm.EvmBlockHeader{
			Height:    9,
			Timestamp: utils.OrPanic1(abevm.EvmTimestampFromTime(time.Unix(1_700_000_000, 0))),
		},
		Txs: []abevm.RawTx{raw, trailing},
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
		latest   int64
		earliest int64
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
				EvmBlockHeader: abevm.EvmBlockHeader{
					Height:    9,
					Timestamp: utils.OrPanic1(abevm.EvmTimestampFromTime(time.Unix(1_700_000_000, 0))),
				},
				Txs: make([]abevm.RawTx, 100),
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
			gas, _, err := blockTotals(t.Context(), backend, block.Height)
			require.NoError(t, err)
			require.Zero(t, gas)
		})
	}
}
