package rpc

import (
	"context"
	"math/big"
	"testing"
	"time"

	receiptfixture "github.com/sei-protocol/sei-chain/sei-db/receipt_db/testutil"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
	ethtypes "github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/export"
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

type countingReceiptStore struct {
	receiptdb.GigaReceiptStore
	reads int
}

func (s *countingReceiptStore) GetReceipt(ctx context.Context, hash common.Hash) (*evmtypes.Receipt, error) {
	s.reads++
	return s.GigaReceiptStore.GetReceipt(ctx, hash)
}

func TestStaleReceiptRPCsKeepStoredPositions(t *testing.T) {
	tx, raw := testSignedTransaction(t)
	const index = 99
	memory := evmonly.NewMemoryReceiptStore()
	require.NoError(t, receiptfixture.SetReceipts(memory, sdk.Context{}.WithContext(t.Context()), []receipttypes.ReceiptRecord{{
		TxHash: tx.Hash(), Receipt: &evmtypes.Receipt{
			BlockNumber: 9, TransactionIndex: index, CumulativeGasUsed: 42_000,
			Status: uint32(ethtypes.ReceiptStatusFailed), VmError: "nonce too low",
		},
	}}))
	store := &countingReceiptStore{GigaReceiptStore: memory}
	block := &abevm.EvmBlock{
		EvmBlockHeader: abevm.EvmBlockHeader{
			Height:    9,
			Timestamp: utils.OrPanic1(abevm.EvmTimestampFromTime(time.Unix(1_700_000_000, 0))),
		},

		Txs: make([]abevm.RawTx, index+1),
	}

	for i := range block.Txs {
		block.Txs[i] = raw
	}
	backend := fixedGasLimitBackend(t, 100_000, func(context.Context, *coretypes.RequestBlockInfo) (*abevm.EvmBlock, error) {
		return block, nil
	})
	backend.minGasPrice = func() *big.Int { return big.NewInt(1_000_000_000) }
	backend.store = store
	txs := &txAPI{backend: backend}
	gotReceipt, err := txs.GetTransactionReceipt(t.Context(), tx.Hash())
	require.NoError(t, err)
	require.Equal(t, 1, store.reads)
	require.Equal(t, hexutil.Uint64(index), gotReceipt["transactionIndex"])
	require.Equal(t, hexutil.Uint64(ethtypes.ReceiptStatusFailed), gotReceipt["status"])
	require.Equal(t, hexutil.Uint64(0), gotReceipt["gasUsed"])

	store.reads = 0
	gotTx, err := txs.GetTransactionByHash(t.Context(), tx.Hash())
	require.NoError(t, err)
	require.Equal(t, 1, store.reads)
	require.Equal(t, hexutil.Uint64(index), *gotTx.TransactionIndex)

	store.reads = 0
	gotBlock, err := (&blockAPI{backend: backend}).GetBlockByNumber(t.Context(), 9, false)
	require.NoError(t, err)
	// Block gas comes from the stored block stats, which count the stale
	// transaction's zero gas rather than its cumulative total.
	require.Zero(t, store.reads)
	require.Len(t, gotBlock["transactions"], index+1)
	require.Equal(t, hexutil.Uint64(0), gotBlock["gasUsed"])

	fullBlock, err := (&blockAPI{backend: backend}).GetBlockByNumber(t.Context(), 9, true)
	require.NoError(t, err)
	transactions := fullBlock["transactions"].([]any)
	require.Len(t, transactions, index+1)
	for i, transaction := range transactions {
		require.Equal(t, hexutil.Uint64(i), *transaction.(*export.RPCTransaction).TransactionIndex)
	}

	store.reads = 0
	history, err := (&infoAPI{backend: backend}).FeeHistory(t.Context(), 1, 9, nil)
	require.NoError(t, err)
	require.Zero(t, store.reads)
	require.Equal(t, []float64{0}, history.GasUsedRatio)
}

func TestFeeHistoryRecomputeSkipsReceiptsKeptFromOtherBlocks(t *testing.T) {
	tx, raw := testSignedTransaction(t)
	memory := evmonly.NewMemoryReceiptStore()
	require.NoError(t, receiptfixture.SetReceipts(memory, sdk.Context{}.WithContext(t.Context()), []receipttypes.ReceiptRecord{{
		TxHash: tx.Hash(), Receipt: &evmtypes.Receipt{
			BlockNumber: 9, TransactionIndex: 0, GasUsed: 21_000, CumulativeGasUsed: 21_000, EffectiveGasPrice: 7,
		},
		Reward: big.NewInt(7),
	}}))
	// Block 10 replays the transaction twice and has no receipts of its own.
	require.NoError(t, memory.SetLatestVersion(10))
	store := &statslessCountingStore{GigaReceiptStore: memory}
	block := &abevm.EvmBlock{
		EvmBlockHeader: abevm.EvmBlockHeader{
			Height:    10,
			Timestamp: utils.OrPanic1(abevm.EvmTimestampFromTime(time.Unix(1_700_000_000, 0))),
		},

		Txs: []abevm.RawTx{raw, raw},
	}

	backend := fixedGasLimitBackend(t, 100_000, func(context.Context, *coretypes.RequestBlockInfo) (*abevm.EvmBlock, error) {
		return block, nil
	})
	backend.minGasPrice = func() *big.Int { return big.NewInt(1) }
	backend.store = store

	history, err := (&infoAPI{backend: backend}).FeeHistory(t.Context(), 1, 10, []float64{50})
	require.NoError(t, err)
	require.Equal(t, []float64{0}, history.GasUsedRatio)
	require.Len(t, history.Reward, 1)
	require.NotContains(t, toBigInts(history.Reward[0]), big.NewInt(7))
}
