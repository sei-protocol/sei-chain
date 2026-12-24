package bootstrap

import (
	"testing"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/eth/filters"
	"github.com/stretchr/testify/require"

	receiptdb "github.com/sei-protocol/sei-chain/sei-db/receipt_db"
	tmutils "github.com/sei-protocol/sei-chain/sei-tendermint/libs/utils"
)

func TestSubmitOnlyChainReaderHoldsNothing(t *testing.T) {
	r := (&GigaStorageManager{}).SubmitOnlyChainReader()
	ctx := t.Context()
	require.Zero(t, r.LatestReceiptVersion())
	require.Zero(t, r.ReceiptHead().Load())
	require.Zero(t, r.EarliestBlock(ctx))

	block, err := r.BlockByNumber(ctx, tmutils.None[int64]())
	require.NoError(t, err)
	require.False(t, block.IsPresent())
	receipts, err := r.GetBlockReceipts(ctx, 1)
	require.NoError(t, err)
	require.False(t, receipts.IsPresent())
	tx, err := r.TransactionByHash(ctx, common.Hash{1})
	require.NoError(t, err)
	require.False(t, tx.IsPresent())
	receipt, err := r.TransactionReceipt(ctx, common.Hash{1})
	require.NoError(t, err)
	require.False(t, receipt.IsPresent())
	_, err = r.GetBlockStats(ctx, 1)
	require.ErrorIs(t, err, receiptdb.ErrNotFound)
	_, err = r.FilterLogs(ctx, 1, 1, filters.FilterCriteria{}, nil)
	require.Error(t, err)
}
