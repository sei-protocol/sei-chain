package littidx

import (
	"context"
	"path/filepath"
	"testing"

	receiptfixture "github.com/sei-protocol/sei-chain/sei-db/receipt_db/testutil"

	abevm "github.com/sei-protocol/sei-chain/sei-tendermint/autobahn/evm"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/eth/filters"
	"github.com/sei-protocol/sei-chain/sei-db/db_engine/pebbledb"
	dbtypes "github.com/sei-protocol/sei-chain/sei-db/db_engine/types"
	receipttypes "github.com/sei-protocol/sei-chain/sei-db/receipt_db/types"
	"github.com/stretchr/testify/require"
)

var (
	crashAddr  = common.HexToAddress("0xc0de")
	crashTopic = common.HexToHash("0xdead")
)

// crashRecord is the record writeLittIdxReceipts writes for block.
func crashRecord(block uint64) receipttypes.ReceiptRecord {
	txHash := common.BytesToHash([]byte{byte(block)})
	return receipttypes.ReceiptRecord{TxHash: txHash, Receipt: makeTestReceipt(txHash, block, 0, crashAddr,
		[]common.Hash{crashTopic})}
}

// withIndex runs edit against the closed store's index at dir.
func withIndex(t *testing.T, dir string, edit func(index dbtypes.KeyValueDB)) {
	t.Helper()
	indexCfg := pebbledb.DefaultConfig()
	indexCfg.DataDir = filepath.Join(dir, littIndexDirName)
	index, err := pebbledb.Open(context.Background(), &indexCfg)
	require.NoError(t, err)
	edit(index)
	require.NoError(t, index.Close())
}

// openStore opens the store at dir, closing it when the test ends.
func openStore(t *testing.T, dir string) *littReceiptStore {
	t.Helper()
	store, err := NewReceiptStore(littIdxCfg(dir))
	require.NoError(t, err)
	t.Cleanup(func() { _ = store.Close() })
	return store.(*littReceiptStore)
}

func requireStoredRange(t *testing.T, dir string, lowest, highest uint64) {
	t.Helper()
	ok, gotLowest, gotHighest, err := GetRange(littIdxCfg(dir))
	require.NoError(t, err)
	require.True(t, ok)
	require.Equal(t, lowest, gotLowest)
	require.Equal(t, highest, gotHighest)
}

// replayAndRequireEachBlockOnce writes blocks [from, through], then checks that every block in
// [1, through] has block stats and is returned exactly once by GetReceipt, FilterLogs and GetBlockReceipts.
func replayAndRequireEachBlockOnce(t *testing.T, s *littReceiptStore, from, through uint64) {
	t.Helper()
	ctx, _ := newTestContext()
	for block := from; block <= through; block++ {
		//nolint:gosec // small test heights
		require.NoError(t, receiptfixture.SetReceipts(s, ctx.WithBlockHeight(int64(block)),
			[]receipttypes.ReceiptRecord{crashRecord(block)}))
	}
	requireReceiptVersion(t, s, int64(through)) //nolint:gosec // small test heights

	var want []uint64
	for block := uint64(1); block <= through; block++ {
		want = append(want, block)
		got, err := s.GetReceipt(ctx.Context(), crashRecord(block).TxHash)
		require.NoErrorf(t, err, "block %d", block)
		require.Equal(t, block, got.BlockNumber)
		_, err = s.GetBlockStats(ctx.Context(), abevm.EvmHeight(block))
		require.NoErrorf(t, err, "block %d's stats", block)
	}

	logs, err := s.FilterLogs(ctx.Context(), 1, abevm.EvmHeight(through), filters.FilterCriteria{Addresses: []common.Address{crashAddr}}, nil)
	require.NoError(t, err)
	logBlocks := make([]uint64, 0, len(logs))
	for _, lg := range logs {
		logBlocks = append(logBlocks, lg.BlockNumber)
	}
	require.Equal(t, want, logBlocks)

	for block := uint64(1); block <= through; block++ {
		found, err := s.GetBlockReceipts(abevm.EvmHeight(block))
		require.NoErrorf(t, err, "block %d", block)
		records, ok := found.Get()
		require.Truef(t, ok, "block %d must be stored", block)
		require.Lenf(t, records, 1, "block %d must hold its receipt once", block)
		require.Equal(t, crashRecord(block).TxHash, records[0].TxHash)
	}
}

// When the index lost commits that litt kept, recovery deletes those receipts from litt. Otherwise
// replaying the blocks would write each one a second time.
func TestRecoveryRollsLittBackToTheIndexHead(t *testing.T) {
	dir := t.TempDir()
	writeLittIdxReceipts(t, dir, 6)
	require.NoError(t, LoseIndexAbove(dir, 4))

	head, err := GetLatestBlock(littIdxCfg(dir))
	require.NoError(t, err)
	require.Equal(t, uint64(4), head)

	require.NoError(t, PruneAfter(littIdxCfg(dir), head))
	requireStoredRange(t, dir, 1, 4)

	s := openStore(t, dir)
	require.Equal(t, abevm.EvmHeight(4), s.LatestVersion())
	replayAndRequireEachBlockOnce(t, s, 5, 6)
}

// When litt lost writes that the index kept, recovery rolls the index back to the litt head. Otherwise
// those blocks would never be replayed.
func TestRecoveryRollsTheIndexBackToTheLittHead(t *testing.T) {
	dir := t.TempDir()
	writeLittIdxReceipts(t, dir, 6)
	require.NoError(t, LoseLittAbove(dir, 4))

	head, err := GetLatestBlock(littIdxCfg(dir))
	require.NoError(t, err)
	require.Equal(t, uint64(4), head, "the head is the lower of the litt and index heads")

	require.NoError(t, PruneAfter(littIdxCfg(dir), head))
	s := openStore(t, dir)
	require.Equal(t, abevm.EvmHeight(4), s.LatestVersion())
	replayAndRequireEachBlockOnce(t, s, 5, 6)
}

// When litt lost blocks at or above the retention floor, recovery still rolls the index back to the
// litt head instead of refusing to start, and replay restores the lost blocks.
func TestRecoveryRollsTheIndexBackBelowTheRetentionFloor(t *testing.T) {
	dir := t.TempDir()
	writeLittIdxReceipts(t, dir, 6)
	s := openStore(t, dir)
	require.NoError(t, s.pruneBlocksBelow(6))
	require.NoError(t, s.Close())
	require.NoError(t, LoseLittAbove(dir, 5))

	head, err := GetLatestBlock(littIdxCfg(dir))
	require.NoError(t, err)
	require.Equal(t, uint64(5), head)
	require.NoError(t, PruneAfter(littIdxCfg(dir), head))

	s = openStore(t, dir)
	require.Equal(t, abevm.EvmHeight(5), s.LatestVersion())
	require.Equal(t, abevm.EvmHeight(6), s.EarliestVersion(), "the floor names the block after the rollback target")
	ctx, _ := newTestContext()
	require.NoError(t, receiptfixture.SetReceipts(s, ctx.WithBlockHeight(6), []receipttypes.ReceiptRecord{crashRecord(6)}))
	requireReceiptVersion(t, s, 6)
	got, err := s.GetReceipt(ctx.Context(), crashRecord(6).TxHash)
	require.NoError(t, err)
	require.Equal(t, uint64(6), got.BlockNumber)
}

// PruneAfter rolls the index back to the litt head even when highestBlockToKeep is above both heads.
func TestPruneAfterAboveBothHeadsRollsTheIndexBack(t *testing.T) {
	dir := t.TempDir()
	writeLittIdxReceipts(t, dir, 6)
	require.NoError(t, LoseLittAbove(dir, 4))

	require.NoError(t, PruneAfter(littIdxCfg(dir), 100))
	require.Equal(t, abevm.EvmHeight(4), openStore(t, dir).LatestVersion())
}

// With no index head, PruneAfter still deletes the litt receipts above highestBlockToKeep, which a replay
// would otherwise write a second time.
func TestPruneAfterRollsLittBackWhenTheIndexHasNoHead(t *testing.T) {
	dir := t.TempDir()
	writeLittIdxReceipts(t, dir, 6)
	withIndex(t, dir, func(index dbtypes.KeyValueDB) {
		require.NoError(t, rollBackIndex(index, 0))
		require.NoError(t, index.Delete(receiptLatestVersionKey, dbtypes.WriteOptions{}))
	})

	head, err := GetLatestBlock(littIdxCfg(dir))
	require.NoError(t, err)
	require.Zero(t, head)

	require.NoError(t, PruneAfter(littIdxCfg(dir), 3))
	requireStoredRange(t, dir, 1, 3)
}

// A rollback cannot fix an index head with no receipts in litt, so PruneAfter returns an error instead
// of letting the store open with an index that lists missing receipts.
func TestPruneAfterRefusesAnIndexHeadWithEmptyLitt(t *testing.T) {
	dir := t.TempDir()
	writeLittIdxReceipts(t, dir, 3)
	require.NoError(t, LoseLittAbove(dir, 0))

	require.ErrorContains(t, PruneAfter(littIdxCfg(dir), 3), "no receipts are present on disk")
}

// When litt loses a store's only block, PruneAfter returns an error instead of letting the store open with a
// floor and head that promise that block. That block is the store's first write, or the first block written
// after a rollback below the floor.
func TestPruneAfterRefusesAFloorBlockMissingFromLitt(t *testing.T) {
	writeBlocks := func(t *testing.T, dir string, from, through uint64) {
		t.Helper()
		s := openStore(t, dir)
		ctx, _ := newTestContext()
		for block := from; block <= through; block++ {
			//nolint:gosec // small test heights
			require.NoError(t, receiptfixture.SetReceipts(s, ctx.WithBlockHeight(int64(block)),
				[]receipttypes.ReceiptRecord{crashRecord(block)}))
		}
		require.NoError(t, s.Close())
	}

	t.Run("first write", func(t *testing.T) {
		dir := t.TempDir()
		writeBlocks(t, dir, 5, 5)
		require.NoError(t, LoseLittAbove(dir, 4))

		require.ErrorContains(t, PruneAfter(littIdxCfg(dir), 5), "no receipts are present on disk")
	})

	t.Run("first write after a rollback", func(t *testing.T) {
		dir := t.TempDir()
		writeBlocks(t, dir, 3, 5)
		require.NoError(t, PruneAfter(littIdxCfg(dir), 1))
		writeBlocks(t, dir, 2, 2)
		require.NoError(t, LoseLittAbove(dir, 1))

		require.ErrorContains(t, PruneAfter(littIdxCfg(dir), 2), "no receipts are present on disk")
	})
}

// A rollback to 0 interrupted after discarding every receipt but before rewinding the index leaves no receipts
// beside the old latest version. Nothing at or below 0 has to survive, so the rerun completes it.
func TestPruneAfterToZeroCompletesAfterAnInterruption(t *testing.T) {
	dir := t.TempDir()
	writeLittIdxReceipts(t, dir, 5)
	require.NoError(t, LoseLittAbove(dir, 0))

	require.NoError(t, PruneAfter(littIdxCfg(dir), 0))

	s := openStore(t, dir)
	require.Zero(t, s.LatestVersion())
	replayAndRequireEachBlockOnce(t, s, 1, 2)
}

// A rollback below the retention floor interrupted after discarding every receipt but before rewinding the index
// leaves no receipts beside the old latest version. Every receipt at or below the target was pruned, so the rerun
// completes it.
func TestPruneAfterBelowTheRetentionFloorCompletesAfterAnInterruption(t *testing.T) {
	dir := t.TempDir()
	writeLittIdxReceipts(t, dir, 10)
	s := openStore(t, dir)
	require.NoError(t, s.pruneBlocksBelow(6))
	require.NoError(t, s.Close())
	require.NoError(t, LoseLittAbove(dir, 0))

	require.NoError(t, PruneAfter(littIdxCfg(dir), 3))

	s = openStore(t, dir)
	require.Equal(t, abevm.EvmHeight(3), s.LatestVersion())
	require.Equal(t, abevm.EvmHeight(4), s.EarliestVersion())
}

// A write for a block below the head is refused, so the newest block in LittDB is always the highest one.
func TestWriteRefusesABlockBelowTheHead(t *testing.T) {
	cfg := littIdxCfg(t.TempDir())
	cfg.AsyncWriteBuffer = 0
	ctx, _ := newTestContext()
	store, err := NewReceiptStore(cfg)
	require.NoError(t, err)
	t.Cleanup(func() { _ = store.Close() })

	require.NoError(t, receiptfixture.SetReceipts(store, ctx.WithBlockHeight(1), []receipttypes.ReceiptRecord{crashRecord(1)}))
	require.NoError(t, receiptfixture.SetReceipts(store, ctx.WithBlockHeight(2), []receipttypes.ReceiptRecord{crashRecord(2)}))

	late := makeTestReceipt(common.HexToHash("0x1a7e"), 1, 1, crashAddr, []common.Hash{crashTopic})
	err = receiptfixture.SetReceipts(store, ctx.WithBlockHeight(1), []receipttypes.ReceiptRecord{{TxHash: common.HexToHash("0x1a7e"), Receipt: late}})
	require.ErrorContains(t, err, "below the store's head 2")
}

// A write to a block above the head that is already in LittDB is refused, leaving the head and LittDB
// unchanged.
func TestWriteRefusesAnOrphanedBlockAboveTheHead(t *testing.T) {
	cfg := littIdxCfg(t.TempDir())
	cfg.AsyncWriteBuffer = 0
	ctx, _ := newTestContext()
	store, err := NewReceiptStore(cfg)
	require.NoError(t, err)
	t.Cleanup(func() { _ = store.Close() })
	s := store.(*littReceiptStore)

	require.NoError(t, receiptfixture.SetReceipts(s, ctx.WithBlockHeight(1), []receipttypes.ReceiptRecord{crashRecord(1)}))
	require.NoError(t, s.receipts.Put(littBlockKey(2), []byte{}))

	err = receiptfixture.SetReceipts(s, ctx.WithBlockHeight(2), []receipttypes.ReceiptRecord{crashRecord(2)})
	require.ErrorContains(t, err, "above the store's head 1")
	require.Equal(t, abevm.EvmHeight(1), s.LatestVersion())

	exists, err := s.receipts.Exists(blockTxHashesKey(2))
	require.NoError(t, err)
	require.False(t, exists, "a refused write must not write the block")
}
