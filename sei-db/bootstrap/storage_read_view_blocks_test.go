package bootstrap_test

import (
	"math/big"
	"testing"
	"time"

	"github.com/ethereum/go-ethereum/common"
	ethtypes "github.com/ethereum/go-ethereum/core/types"
	"github.com/stretchr/testify/require"

	"github.com/sei-protocol/sei-chain/giga/evmonly"
	sdk "github.com/sei-protocol/sei-chain/sei-cosmos/types"
	"github.com/sei-protocol/sei-chain/sei-db/archive"
	"github.com/sei-protocol/sei-chain/sei-db/bootstrap"
	"github.com/sei-protocol/sei-chain/sei-db/controller"
	receiptdb "github.com/sei-protocol/sei-chain/sei-db/receipt_db"
	receipttypes "github.com/sei-protocol/sei-chain/sei-db/receipt_db/types"
	"github.com/sei-protocol/sei-chain/sei-tendermint/autobahn/blockstore"
	abevm "github.com/sei-protocol/sei-chain/sei-tendermint/autobahn/evm"
	"github.com/sei-protocol/sei-chain/sei-tendermint/libs/utils"
)

// newBlockReadView returns a read view over [first, last] of blocks and receipts that reads history for the blocks
// they no longer hold. history may be nil. The view is closed when the test ends.
func newBlockReadView(
	t *testing.T,
	first uint64,
	last uint64,
	blocks *blockstore.Store,
	receipts receiptdb.GigaReceiptStore,
	history archive.ArchivalReader,
) bootstrap.StorageReadView {
	t.Helper()
	counter := controller.NewViewReferenceCounter(time.Hour, first)
	serial, reserved := counter.Reserve(t.Name(), time.Now())
	require.Equal(t, first, reserved)
	view := bootstrap.NewStorageReadView(first, last, serial, counter, nil, receipts, blocks, history)
	t.Cleanup(func() { require.NoError(t, view.Close()) })
	return view
}

func TestBlockViewServesTheBlocksInItsRange(t *testing.T) {
	blocks := blockstore.NewTestStore(t)
	receipts := evmonly.NewMemoryReceiptStore()
	tx := transfer(0)
	raw := encoded(tx)
	below := writeBlock(t, blocks, 1)
	held := writeBlock(t, blocks, 2, raw)
	writeBlock(t, blocks, 3)
	above := writeBlock(t, blocks, 4)
	storeReceipts(t, receipts, 1)
	storeReceipts(t, receipts, 2, storedReceipt(t, tx))
	storeReceipts(t, receipts, 3)
	view := newBlockReadView(t, 2, 3, blocks, receipts, nil).BlockView()
	want := evmBlockOf(held, raw)

	byNumber, err := view.BlockByNumber(t.Context(), 2)
	require.NoError(t, err)
	require.Equal(t, want, byNumber)
	byHash, err := view.BlockByHash(t.Context(), common.Hash(held.Header().Hash()))
	require.NoError(t, err)
	require.Equal(t, utils.Some(want), byHash)

	for _, height := range []uint64{0, 1, 4} {
		_, err := view.BlockByNumber(t.Context(), height)
		require.Error(t, err, "block %d", height)
	}
	for name, hash := range map[string]common.Hash{
		"below the range": common.Hash(below.Header().Hash()),
		"above the range": common.Hash(above.Header().Hash()),
		"unknown":         {0xee},
		"zero":            {},
	} {
		found, err := view.BlockByHash(t.Context(), hash)
		require.NoError(t, err, name)
		require.False(t, found.IsPresent(), name)
	}
}

func TestBlockViewReadsTheBlocksItsStoresNoLongerHoldFromTheArchive(t *testing.T) {
	blocks := blockstore.NewTestStore(t)
	receipts := evmonly.NewMemoryReceiptStore()
	// The block store starts at block 2, as it does once it has pruned block 1.
	writeBlock(t, blocks, 2)
	storeReceipts(t, receipts, 1)
	storeReceipts(t, receipts, 2)
	raw := encoded(transfer(7))
	archived := &archive.Block{Number: 1, Hash: common.Hash{0xa1},
		UnixNano: 1_700_000_000_123_456_789, GasUsed: 21_000, BaseFee: big.NewInt(7), Txs: [][]byte{raw}}
	aboveRange := &archive.Block{Number: 3, Hash: common.Hash{0xa3}}
	history := &testArchive{first: 1, head: 3, blocks: []*archive.Block{archived, aboveRange}}
	view := newBlockReadView(t, 1, 2, blocks, receipts, history).BlockView()
	want := &abevm.EvmBlock{
		Hash:      archived.Hash,
		Height:    1,
		Time:      time.Unix(0, 1_700_000_000_123_456_789),
		Execution: utils.None[abevm.BlockExecution](),
		Txs:       []abevm.RawTx{raw},
	}

	found, err := view.BlockByNumber(t.Context(), 1)
	require.NoError(t, err)
	require.Equal(t, want, found)
	byHash, err := view.BlockByHash(t.Context(), archived.Hash)
	require.NoError(t, err)
	require.Equal(t, utils.Some(want), byHash)
	outside, err := view.BlockByHash(t.Context(), aboveRange.Hash)
	require.NoError(t, err)
	require.False(t, outside.IsPresent(), "an archived block above the range")

	_, err = newBlockReadView(t, 1, 2, blocks, receipts, nil).BlockView().BlockByNumber(t.Context(), 1)
	require.Error(t, err, "a block in range neither holds")
}

func TestReceiptViewServesTheReceiptsInItsRange(t *testing.T) {
	receipts := evmonly.NewMemoryReceiptStore()
	early, held, unknown := transfer(1), transfer(2), transfer(9)
	storeReceipts(t, receipts, 1, emittingReceipt(t, 1, contractA))
	storeReceipts(t, receipts, 2, emittingReceipt(t, 2, contractA))
	storeReceipts(t, receipts, 3)
	view := newBlockReadView(t, 2, 3, blockstore.NewTestStore(t), receipts, nil).ReceiptView()

	stored, err := view.BlockReceipts(t.Context(), 2)
	require.NoError(t, err)
	require.Len(t, stored, 1)
	_, err = view.BlockBloom(t.Context(), 2)
	require.NoError(t, err)
	wantStats, err := receipts.GetBlockStats(sdk.Context{}.WithContext(t.Context()), 2)
	require.NoError(t, err)
	stats, err := view.BlockStats(t.Context(), 2)
	require.NoError(t, err)
	require.Equal(t, wantStats, stats)
	statsRange, err := view.BlockStatsRange(t.Context(), 2, 3, nil)
	require.NoError(t, err)
	require.Len(t, statsRange, 2)
	logs, err := view.FilterLogs(t.Context(), 2, 3, everyLog, nil)
	require.NoError(t, err)
	require.Equal(t, []uint64{2}, blocksOf(logs))
	found, err := view.TransactionReceipt(t.Context(), held.Hash())
	require.NoError(t, err)
	require.Equal(t, uint64(2), found.OrPanic("held receipt").BlockNumber)

	for _, height := range []uint64{1, 4} {
		_, err := view.BlockReceipts(t.Context(), height)
		require.Error(t, err, "block %d", height)
		_, err = view.BlockBloom(t.Context(), height)
		require.Error(t, err, "block %d", height)
		_, err = view.BlockStats(t.Context(), height)
		require.Error(t, err, "block %d", height)
	}
	for _, span := range [][2]uint64{{1, 3}, {2, 4}, {3, 2}} {
		_, err := view.BlockStatsRange(t.Context(), span[0], span[1], nil)
		require.Error(t, err, "blocks %v", span)
		_, err = view.FilterLogs(t.Context(), span[0], span[1], everyLog, nil)
		require.Error(t, err, "blocks %v", span)
	}
	for name, hash := range map[string]common.Hash{"below the range": early.Hash(), "unknown": unknown.Hash()} {
		found, err := view.TransactionReceipt(t.Context(), hash)
		require.NoError(t, err, name)
		require.False(t, found.IsPresent(), name)
	}
}

func TestReadViewAnswersNothingAtBlockZero(t *testing.T) {
	receipts := evmonly.NewMemoryReceiptStore()
	storeReceipts(t, receipts, 1, emittingReceipt(t, 1, contractA))
	view := newBlockReadView(t, 0, 1, blockstore.NewTestStore(t), receipts, nil)

	stored, err := view.ReceiptView().BlockReceipts(t.Context(), 0)
	require.NoError(t, err)
	require.Empty(t, stored)
	bloom, err := view.ReceiptView().BlockBloom(t.Context(), 0)
	require.NoError(t, err)
	require.Equal(t, ethtypes.Bloom{}, bloom)
	stats, err := view.ReceiptView().BlockStats(t.Context(), 0)
	require.NoError(t, err)
	require.Equal(t, receipttypes.BlockStats{}, stats)
	statsRange, err := view.ReceiptView().BlockStatsRange(t.Context(), 0, 1, nil)
	require.NoError(t, err)
	require.Equal(t, receipttypes.BlockStats{}, statsRange[0])
	require.Contains(t, statsRange, uint64(1))
	logs, err := view.ReceiptView().FilterLogs(t.Context(), 0, 0, everyLog, nil)
	require.NoError(t, err)
	require.Empty(t, logs)
	logs, err = view.ReceiptView().FilterLogs(t.Context(), 0, 1, everyLog, nil)
	require.NoError(t, err)
	require.Equal(t, []uint64{1}, blocksOf(logs))

	_, err = view.BlockView().BlockByNumber(t.Context(), 0)
	require.Error(t, err)
	found, err := view.BlockView().BlockByHash(t.Context(), common.Hash{})
	require.NoError(t, err)
	require.False(t, found.IsPresent())
}

func TestReceiptViewReadsTheBlocksBelowTheReceiptStoresFloorFromTheArchive(t *testing.T) {
	_, store, archived := newLogFixture(t, 9)
	archiveTx(archived, transfer(1), 1, archivedBlockHash, 0)
	archiveTx(archived, transfer(4), 4, archivedBlockHash, 0)
	view := newBlockReadView(t, 3, 8, blockstore.NewTestStore(t), store, archived).ReceiptView()

	logs, err := view.FilterLogs(t.Context(), 3, 8, everyLog, nil)
	require.NoError(t, err)
	require.Equal(t, []uint64{3, 3, 5, 6, 8, 8}, blocksOf(logs), "the archive's blocks, then the receipt store's")
	archivedReceipts, err := view.BlockReceipts(t.Context(), 4)
	require.NoError(t, err)
	require.Len(t, archivedReceipts, 1)
	inRange, err := view.TransactionReceipt(t.Context(), transfer(4).Hash())
	require.NoError(t, err)
	require.Equal(t, uint64(4), inRange.OrPanic("archived receipt").BlockNumber)
	belowRange, err := view.TransactionReceipt(t.Context(), transfer(1).Hash())
	require.NoError(t, err)
	require.False(t, belowRange.IsPresent(), "an archived receipt whose block is below the range")
}
