package littidx_test

import (
	"fmt"
	"slices"
	"testing"
	"time"

	receiptdb "github.com/sei-protocol/sei-chain/sei-db/receipt_db"

	"github.com/ethereum/go-ethereum/common"
	ethtypes "github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/eth/filters"
	storetypes "github.com/sei-protocol/sei-chain/sei-cosmos/store/types"
	"github.com/sei-protocol/sei-chain/sei-cosmos/testutil"
	sdk "github.com/sei-protocol/sei-chain/sei-cosmos/types"
	dbconfig "github.com/sei-protocol/sei-chain/sei-db/config"
	"github.com/sei-protocol/sei-chain/sei-db/receipt_db/littidx"
	"github.com/sei-protocol/sei-chain/sei-db/receipt_db/logfilter"
	receipttypes "github.com/sei-protocol/sei-chain/sei-db/receipt_db/types"
	"github.com/sei-protocol/sei-chain/x/evm/types"
	"github.com/stretchr/testify/require"
)

// TestLittIdxSynchronousWriteBuffer pins the AsyncWriteBuffer <= 0 case: the write is applied on the
// caller, so the block is queryable the moment SetReceipts returns.
func TestLittIdxSynchronousWriteBuffer(t *testing.T) {
	storeKey := storetypes.NewKVStoreKey("evm")
	tkey := storetypes.NewTransientStoreKey("evm_transient")
	ctx := testutil.DefaultContext(storeKey, tkey).WithBlockHeight(1)
	cfg := dbconfig.DefaultReceiptStoreConfig()
	cfg.DBDirectory = t.TempDir()
	cfg.KeepRecent = 0
	cfg.AsyncWriteBuffer = 0

	store, err := littidx.NewReceiptStore(cfg)
	require.NoError(t, err)
	t.Cleanup(func() { _ = store.Close() })

	addr := common.HexToAddress("0xabc")
	record := litReceipt(1, 0, addr, common.HexToHash("0xdead"))
	require.NoError(t, store.SetReceipts(ctx, []receipttypes.ReceiptRecord{record}))

	require.Equal(t, int64(1), store.LatestVersion())
	got, err := store.GetReceipt(ctx, record.TxHash)
	require.NoError(t, err)
	stored := got.OrPanic("stored receipt")
	require.Equal(t, record.TxHash, stored.Receipt.TxHash())
}

// setupLittIdxSync is setupLittIdx with the write buffer off, so a write is applied on the caller
// and a refusal comes back from SetReceipts rather than latching for the next one.
func setupLittIdxSync(t *testing.T) (receiptdb.GigaReceiptStore, sdk.Context) {
	t.Helper()
	storeKey := storetypes.NewKVStoreKey("evm")
	tkey := storetypes.NewTransientStoreKey("evm_transient")
	ctx := testutil.DefaultContext(storeKey, tkey).WithBlockHeight(1)
	cfg := dbconfig.DefaultReceiptStoreConfig()
	cfg.DBDirectory = t.TempDir()
	cfg.KeepRecent = 0
	cfg.AsyncWriteBuffer = 0

	store, err := littidx.NewReceiptStore(cfg)
	require.NoError(t, err)
	t.Cleanup(func() { _ = store.Close() })
	return store, ctx
}

// Every block must reach the store, so a walk can position at any of them. A writer that jumps a
// height is a bug, and the store says so rather than leaving a block with no key.
func TestLittIdxRefusesSkippedBlock(t *testing.T) {
	store, ctx := setupLittIdxSync(t)
	addr := common.HexToAddress("0xabc")
	topic := common.HexToHash("0xdead")

	require.NoError(t, store.SetReceipts(ctx.WithBlockHeight(1),
		[]receipttypes.ReceiptRecord{litReceipt(1, 0, addr, topic)}))

	err := store.SetReceipts(ctx.WithBlockHeight(3), []receipttypes.ReceiptRecord{litReceipt(3, 0, addr, topic)})
	require.ErrorContains(t, err, "skips block 2")
	require.Equal(t, int64(1), store.LatestVersion(), "a refused write must not move the head")
}

// A block's first write establishes where the store's history begins, so it may land at any height.
func TestLittIdxFirstWriteMayStartAboveGenesis(t *testing.T) {
	store, ctx := setupLittIdxSync(t)
	addr := common.HexToAddress("0xabc")
	topic := common.HexToHash("0xdead")

	require.NoError(t, store.SetReceipts(ctx.WithBlockHeight(5000),
		[]receipttypes.ReceiptRecord{litReceipt(5000, 0, addr, topic)}))
	require.Equal(t, int64(5000), store.LatestVersion())
}

// A block's receipts must arrive in one SetReceipts call. A second write of the block is refused, and the
// first write's receipts, hashes and stats stay as they were.
func TestLittIdxRefusesASecondWriteOfABlock(t *testing.T) {
	store, ctx := setupLittIdxSync(t)
	addr := common.HexToAddress("0xabc")
	topic := common.HexToHash("0xdead")
	first := litReceipt(1, 0, addr, topic)
	require.NoError(t, store.SetReceipts(ctx.WithBlockHeight(1), []receipttypes.ReceiptRecord{first}))

	err := store.SetReceipts(ctx.WithBlockHeight(1), []receipttypes.ReceiptRecord{litReceipt(1, 1, addr, topic)})
	require.ErrorContains(t, err, "receipt block 1 was already written")
	require.Equal(t, int64(1), store.LatestVersion())

	hashes, err := store.GetBlockTxHashes(1)
	require.NoError(t, err)
	require.Equal(t, []common.Hash{first.TxHash}, hashes.OrPanic("stored block"))
	found, err := store.GetBlockReceipts(1)
	require.NoError(t, err)
	records := found.OrPanic("stored block")
	require.Len(t, records, 1)
	require.Equal(t, littidx.IndexedReceiptOf(t, first.Receipt), records[0])
	refused, err := store.GetReceipt(ctx, litTxHash(1, 1))
	require.NoError(t, err)
	require.False(t, refused.IsPresent())
	stats, err := store.GetBlockStats(ctx, 1)
	require.NoError(t, err)
	require.Equal(t, uint32(1), stats.TxCount)
}

// TestLittIdxWriteBufferBoundsLag pins that the buffer is the back-pressure point: with room for one
// block, a writer cannot get further than the buffer ahead of what has been applied.
func TestLittIdxWriteBufferBoundsLag(t *testing.T) {
	storeKey := storetypes.NewKVStoreKey("evm")
	tkey := storetypes.NewTransientStoreKey("evm_transient")
	ctx := testutil.DefaultContext(storeKey, tkey).WithBlockHeight(1)
	cfg := dbconfig.DefaultReceiptStoreConfig()
	cfg.DBDirectory = t.TempDir()
	cfg.KeepRecent = 0
	cfg.AsyncWriteBuffer = 1

	store, err := littidx.NewReceiptStore(cfg)
	require.NoError(t, err)
	t.Cleanup(func() { _ = store.Close() })

	addr := common.HexToAddress("0xabc")
	const blocks = 8
	for block := uint64(1); block <= blocks; block++ {
		record := litReceipt(block, 0, addr, common.HexToHash("0xdead"))
		height := int64(block) //nolint:gosec // small test heights
		require.NoError(t, store.SetReceipts(ctx.WithBlockHeight(height), []receipttypes.ReceiptRecord{record}))
		// One queued block, the one being staged and the one whose index commit is in flight is as far
		// as the store may trail.
		require.GreaterOrEqual(t, store.LatestVersion(), int64(block)-3) //nolint:gosec // small test heights
	}

	require.Eventually(t, func() bool { return store.LatestVersion() == blocks },
		5*time.Second, time.Millisecond)
}

// TestLittIdxPipelinedIndexCommitsKeepEveryBlock pins that pipelined index commits accept consecutive
// blocks, publish every one, and leave their logs queryable once the store closes and reopens.
func TestLittIdxPipelinedIndexCommitsKeepEveryBlock(t *testing.T) {
	storeKey := storetypes.NewKVStoreKey("evm")
	tkey := storetypes.NewTransientStoreKey("evm_transient")
	ctx := testutil.DefaultContext(storeKey, tkey).WithBlockHeight(1)
	cfg := dbconfig.DefaultReceiptStoreConfig()
	cfg.DBDirectory = t.TempDir()
	cfg.KeepRecent = 0
	cfg.AsyncWriteBuffer = 4

	store, err := littidx.NewReceiptStore(cfg)
	require.NoError(t, err)
	addr := common.HexToAddress("0xabc")
	topic := common.HexToHash("0xbeef")
	const blocks = 40
	for block := uint64(1); block <= blocks; block++ {
		height := int64(block) //nolint:gosec // small test heights
		require.NoError(t, store.SetReceipts(ctx.WithBlockHeight(height),
			[]receipttypes.ReceiptRecord{litReceipt(block, 0, addr, topic)}))
	}
	require.Eventually(t, func() bool { return store.LatestVersion() == blocks },
		5*time.Second, time.Millisecond)
	require.NoError(t, store.Close())

	reopened, err := littidx.NewReceiptStore(cfg)
	require.NoError(t, err)
	t.Cleanup(func() { _ = reopened.Close() })
	require.Equal(t, int64(blocks), reopened.LatestVersion())
	logs, err := reopened.FilterLogs(ctx, 1, blocks, filters.FilterCriteria{Addresses: []common.Address{addr}}, nil)
	require.NoError(t, err)
	require.Len(t, logs, blocks)
}

func setupLittIdx(t *testing.T, dir string) (receiptdb.GigaReceiptStore, sdk.Context) {
	t.Helper()
	return setupLittIdxPar(t, dir, dbconfig.DefaultReceiptLogFilterParallelism)
}

// setupLittIdxPar is setupLittIdx with an explicit getLogs parallelism degree.
func setupLittIdxPar(t *testing.T, dir string, parallelism int) (receiptdb.GigaReceiptStore, sdk.Context) {
	t.Helper()
	storeKey := storetypes.NewKVStoreKey("evm")
	tkey := storetypes.NewTransientStoreKey("evm_transient")
	ctx := testutil.DefaultContext(storeKey, tkey).WithBlockHeight(1)
	cfg := dbconfig.DefaultReceiptStoreConfig()
	cfg.DBDirectory = dir
	cfg.KeepRecent = 0
	cfg.LogFilterParallelism = parallelism
	store, err := littidx.NewReceiptStore(cfg)
	require.NoError(t, err)
	return store, ctx
}

func litTxHash(block uint64, txIndex uint32) common.Hash {
	var h common.Hash
	copy(h[:], fmt.Sprintf("tx-%d-%d", block, txIndex))
	return h
}

// litSender is the account that sends every transaction of a test receipt.
var litSender = common.HexToAddress("0x5e5de4")

// litReceipt builds a receipt with one log carrying the given address and topics. Its cumulative gas used and log
// index are those of the receipt at txIndex in a block of such receipts.
func litReceipt(block uint64, txIndex uint32, addr common.Address, topics ...common.Hash) receipttypes.ReceiptRecord {
	topicHex := make([]string, 0, len(topics))
	for _, topic := range topics {
		topicHex = append(topicHex, topic.Hex())
	}
	bloom := ethtypes.CreateBloom(&ethtypes.Receipt{Logs: []*ethtypes.Log{{Address: addr, Topics: topics}}})
	txHash := litTxHash(block, txIndex)
	return receipttypes.ReceiptRecord{
		TxHash: txHash,
		Receipt: &types.Receipt{
			TxHashHex:         txHash.Hex(),
			BlockNumber:       block,
			TransactionIndex:  txIndex,
			GasUsed:           21000,
			CumulativeGasUsed: uint64(txIndex+1) * 21000,
			From:              litSender.Hex(),
			LogsBloom:         bloom[:],
			Logs: []*types.Log{
				{Address: addr.Hex(), Topics: topicHex, Data: []byte{0xde, 0xad}, Index: txIndex},
			},
		},
	}
}

func writeLitBlock(
	t *testing.T,
	store receiptdb.GigaReceiptStore,
	ctx sdk.Context,
	block uint64,
	records ...receipttypes.ReceiptRecord,
) {
	t.Helper()
	height := int64(block) //nolint:gosec // small test heights
	require.NoError(t, store.SetReceipts(ctx.WithBlockHeight(height), records))
	if len(records) == 0 {
		return
	}
	// A write puts its bodies in LittDB before it commits its log index, so a readable receipt does not
	// mean a queryable one. Waiting for the last record's log covers both stages.
	last := records[len(records)-1].TxHash
	require.Eventually(t, func() bool {
		//nolint:gosec // small test heights
		logs, err := store.FilterLogs(ctx, block, block, filters.FilterCriteria{}, nil)
		if err != nil {
			return false
		}
		return slices.ContainsFunc(logs, func(l *ethtypes.Log) bool { return l.TxHash == last })
	}, 5*time.Second, time.Millisecond)
}

func TestLittIdxReadWrite(t *testing.T) {
	store, ctx := setupLittIdx(t, t.TempDir())
	defer func() { _ = store.Close() }()

	addr := common.HexToAddress("0xabcd")
	topic := common.HexToHash("0x1111")
	writeLitBlock(t, store, ctx, 1, litReceipt(1, 0, addr, topic), litReceipt(1, 1, addr, topic))
	writeLitBlock(t, store, ctx, 2, litReceipt(2, 0, addr, topic))

	for _, e := range []struct {
		block   uint64
		txIndex uint32
	}{{1, 0}, {1, 1}, {2, 0}} {
		found, err := store.GetReceipt(ctx, litTxHash(e.block, e.txIndex))
		require.NoError(t, err)
		rcpt := found.OrPanic("stored receipt")
		require.Equal(t, e.block, rcpt.BlockNumber)
		require.Equal(t, e.txIndex, rcpt.TransactionIndex)
	}

	unknown, err := store.GetReceipt(ctx, litTxHash(9, 9))
	require.NoError(t, err)
	require.False(t, unknown.IsPresent())
	require.Equal(t, int64(2), store.LatestVersion())
}

// TestLittIdxWriteCache reads a block back through every read path while it is still in LittDB's write cache.
func TestLittIdxWriteCache(t *testing.T) {
	storeKey := storetypes.NewKVStoreKey("evm")
	tkey := storetypes.NewTransientStoreKey("evm_transient")
	ctx := testutil.DefaultContext(storeKey, tkey).WithBlockHeight(1)
	cfg := dbconfig.DefaultReceiptStoreConfig()
	cfg.DBDirectory = t.TempDir()
	cfg.KeepRecent = 0
	cfg.LittWriteCacheSize = 1 << 20

	store, err := littidx.NewReceiptStore(cfg)
	require.NoError(t, err)
	t.Cleanup(func() { _ = store.Close() })

	addr := common.HexToAddress("0xabcd")
	topic := common.HexToHash("0x1111")
	records := []receipttypes.ReceiptRecord{litReceipt(1, 0, addr, topic), litReceipt(1, 1, addr, topic)}
	writeLitBlock(t, store, ctx, 1, records...)

	for _, record := range records {
		got, err := store.GetReceipt(ctx, record.TxHash)
		require.NoError(t, err)
		require.Equal(t, littidx.IndexedReceiptOf(t, record.Receipt), got.OrPanic("stored receipt"))
	}

	hashes, err := store.GetBlockTxHashes(1)
	require.NoError(t, err)
	require.Equal(t, []common.Hash{records[0].TxHash, records[1].TxHash}, hashes.OrPanic("stored block"))

	found, err := store.GetBlockReceipts(1)
	require.NoError(t, err)
	blockReceipts := found.OrPanic("stored block")
	require.Len(t, blockReceipts, len(records))
	for i, record := range records {
		require.Equal(t, littidx.IndexedReceiptOf(t, record.Receipt), blockReceipts[i])
	}

	unfiltered, err := store.FilterLogs(ctx, 1, 1, filters.FilterCriteria{}, nil)
	require.NoError(t, err)
	require.Len(t, unfiltered, len(records))
	for i, record := range records {
		require.Equal(t, record.TxHash, unfiltered[i].TxHash)
	}
	filtered, err := store.FilterLogs(ctx, 1, 1, filters.FilterCriteria{Addresses: []common.Address{addr}}, nil)
	require.NoError(t, err)
	require.Equal(t, unfiltered, filtered)
}

func TestLittIdxFilterLogs(t *testing.T) {
	store, ctx := setupLittIdx(t, t.TempDir())
	defer func() { _ = store.Close() }()

	addr1 := common.HexToAddress("0x4444444444444444444444444444444444444444")
	addr2 := common.HexToAddress("0x5555555555555555555555555555555555555555")
	transfer := common.HexToHash("0x1111aa")
	approve := common.HexToHash("0x2222bb")
	alice := common.HexToHash("0x3333cc")
	bob := common.HexToHash("0x4444dd")

	writeLitBlock(t, store, ctx, 1,
		litReceipt(1, 0, addr1, transfer, alice), litReceipt(1, 1, addr1, transfer, bob))
	writeLitBlock(t, store, ctx, 2, litReceipt(2, 0, addr2, approve, alice))
	writeLitBlock(t, store, ctx, 3, litReceipt(3, 0, addr1, approve, bob))

	// Address OR: either address matches.
	logs, err := store.FilterLogs(ctx, 1, 3, filters.FilterCriteria{Addresses: []common.Address{addr1, addr2}}, nil)
	require.NoError(t, err)
	require.Len(t, logs, 4)

	// AND across topic positions: transfer at 0 AND alice at 1.
	logs, err = store.FilterLogs(ctx, 1, 3,
		filters.FilterCriteria{Topics: [][]common.Hash{{transfer}, {alice}}}, nil)
	require.NoError(t, err)
	require.Len(t, logs, 1)
	require.Equal(t, uint64(1), logs[0].BlockNumber)
	require.Equal(t, uint(0), logs[0].TxIndex)

	// OR within a topic position: alice or bob at position 1.
	logs, err = store.FilterLogs(ctx, 1, 3,
		filters.FilterCriteria{Topics: [][]common.Hash{{transfer}, {alice, bob}}}, nil)
	require.NoError(t, err)
	require.Len(t, logs, 2)

	// Wildcard position 0 (empty), bob at position 1.
	logs, err = store.FilterLogs(ctx, 1, 3, filters.FilterCriteria{Topics: [][]common.Hash{{}, {bob}}}, nil)
	require.NoError(t, err)
	require.Len(t, logs, 2)

	// Range bound: only block 2.
	logs, err = store.FilterLogs(ctx, 2, 2, filters.FilterCriteria{}, nil)
	require.NoError(t, err)
	require.Len(t, logs, 1)
	require.Equal(t, uint64(2), logs[0].BlockNumber)

	// No match.
	logs, err = store.FilterLogs(ctx, 1, 3,
		filters.FilterCriteria{Addresses: []common.Address{common.HexToAddress("0x9")}}, nil)
	require.NoError(t, err)
	require.Empty(t, logs)
}

// TestLittIdxFilterLogsLimit: FilterLogs aborts with ErrTooManyLogs once the
// matched logs exceed a positive limit, and returns the full result when the
// match count is at or below it.
func TestLittIdxFilterLogsLimit(t *testing.T) {
	store, ctx := setupLittIdx(t, t.TempDir())
	defer func() { _ = store.Close() }()

	addr := common.HexToAddress("0x4444444444444444444444444444444444444444")
	topic := common.HexToHash("0x1111aa")
	// 3 blocks x 2 logs = 6 matching logs.
	for block := uint64(1); block <= 3; block++ {
		writeLitBlock(t, store, ctx, block,
			litReceipt(block, 0, addr, topic),
			litReceipt(block, 1, addr, topic),
		)
	}
	crit := filters.FilterCriteria{Addresses: []common.Address{addr}}

	// Exactly at the limit: no error, all logs returned.
	logs, err := store.FilterLogs(ctx, 1, 3, crit, logfilter.NewLogBudget(6, 0))
	require.NoError(t, err)
	require.Len(t, logs, 6)

	// Over the limit: ErrTooManyLogs.
	_, err = store.FilterLogs(ctx, 1, 3, crit, logfilter.NewLogBudget(5, 0))
	require.ErrorIs(t, err, logfilter.ErrTooManyLogs)

	// nil budget disables the cap.
	logs, err = store.FilterLogs(ctx, 1, 3, crit, nil)
	require.NoError(t, err)
	require.Len(t, logs, 6)
}

// TestLittIdxMultiLogReceipt: a receipt with several logs is numbered with
// contiguous block-wide log indices.
func TestLittIdxMultiLogReceipt(t *testing.T) {
	store, ctx := setupLittIdx(t, t.TempDir())
	defer func() { _ = store.Close() }()

	addr := common.HexToAddress("0xbeef")
	topic := common.HexToHash("0xfeed")
	// Every log carries addr and topic, so the bloom over one of them is the receipt's.
	bloom := ethtypes.CreateBloom(&ethtypes.Receipt{
		Logs: []*ethtypes.Log{{Address: addr, Topics: []common.Hash{topic}}},
	})
	rec := receipttypes.ReceiptRecord{
		TxHash: litTxHash(7, 0),
		Receipt: &types.Receipt{
			TxHashHex: litTxHash(7, 0).Hex(), BlockNumber: 7, TransactionIndex: 0, From: litSender.Hex(),
			LogsBloom: bloom[:],
			Logs: []*types.Log{
				{Address: addr.Hex(), Topics: []string{topic.Hex()}, Index: 0},
				{Address: addr.Hex(), Topics: []string{topic.Hex()}, Index: 1},
				{Address: addr.Hex(), Topics: []string{topic.Hex()}, Index: 2},
			},
		},
	}
	writeLitBlock(t, store, ctx, 7, rec)

	logs, err := store.FilterLogs(ctx, 7, 7, filters.FilterCriteria{Addresses: []common.Address{addr}}, nil)
	require.NoError(t, err)
	require.Len(t, logs, 3)
	for i, lg := range logs {
		require.Equal(t, uint(i), lg.Index) //nolint:gosec // small test indices
	}
}

// TestLittIdxBlockWideLogIndex verifies logs are numbered block-wide rather than
// per-transaction, both by the tag index and by a filterless query, which reads the
// block's value instead.
func TestLittIdxBlockWideLogIndex(t *testing.T) {
	store, ctx := setupLittIdx(t, t.TempDir())
	defer func() { _ = store.Close() }()

	addr := common.HexToAddress("0xabc")
	topic := common.HexToHash("0xdef")
	// Every log carries addr and topic, so the bloom over one of them is each receipt's.
	bloom := ethtypes.CreateBloom(&ethtypes.Receipt{
		Logs: []*ethtypes.Log{{Address: addr, Topics: []common.Hash{topic}}},
	})
	// mk stores a transaction whose first log has block-wide index first, numbering its logs as the executor does.
	mk := func(txIndex uint32, first uint32, nLogs int) receipttypes.ReceiptRecord {
		logs := make([]*types.Log, nLogs)
		for i := range logs {
			logIndex := first + uint32(i) //nolint:gosec // small test indices
			logs[i] = &types.Log{Address: addr.Hex(), Topics: []string{topic.Hex()}, Index: logIndex}
		}
		txHash := litTxHash(8, txIndex)
		return receipttypes.ReceiptRecord{
			TxHash: txHash,
			Receipt: &types.Receipt{
				TxHashHex:        txHash.Hex(),
				BlockNumber:      8,
				TransactionIndex: txIndex,
				From:             litSender.Hex(),
				LogsBloom:        bloom[:],
				Logs:             logs,
			},
		}
	}
	// tx0: 2 logs, tx1: 1 log, tx2: 3 logs -> contiguous block-wide indices 0..5.
	writeLitBlock(t, store, ctx, 8, mk(0, 0, 2), mk(1, 2, 1), mk(2, 3, 3))

	logs, err := store.FilterLogs(ctx, 8, 8, filters.FilterCriteria{Addresses: []common.Address{addr}}, nil)
	require.NoError(t, err)
	require.Len(t, logs, 6)
	for i, lg := range logs {
		require.Equal(t, uint(i), lg.Index, "log %d block-wide index", i) //nolint:gosec // small test indices
	}
	// Index ranges map back to the owning transaction in tx order.
	require.Equal(t, []uint{0, 0, 1, 2, 2, 2}, []uint{
		logs[0].TxIndex, logs[1].TxIndex, logs[2].TxIndex, logs[3].TxIndex, logs[4].TxIndex, logs[5].TxIndex,
	})

	unfiltered, err := store.FilterLogs(ctx, 8, 8, filters.FilterCriteria{}, nil)
	require.NoError(t, err)
	require.Equal(t, logs, unfiltered)
}

func TestLittIdxReopen(t *testing.T) {
	dir := t.TempDir()
	store, ctx := setupLittIdx(t, dir)

	addr := common.HexToAddress("0xc0de")
	topic := common.HexToHash("0xdead")
	for block := uint64(1); block <= 5; block++ {
		writeLitBlock(t, store, ctx, block, litReceipt(block, 0, addr, topic))
	}
	require.NoError(t, store.Close())

	store, ctx = setupLittIdx(t, dir)
	defer func() { _ = store.Close() }()
	require.Equal(t, int64(5), store.LatestVersion())

	rcpt, err := store.GetReceipt(ctx, litTxHash(3, 0))
	require.NoError(t, err)
	require.Equal(t, uint64(3), rcpt.OrPanic("stored receipt").BlockNumber)

	logs, err := store.FilterLogs(ctx, 1, 5, filters.FilterCriteria{Addresses: []common.Address{addr}}, nil)
	require.NoError(t, err)
	require.Len(t, logs, 5)
}

// A store first written above block 1, as when receipts are enabled on an existing home, reports
// its first written block as its earliest, and keeps reporting it after a reopen.
func TestLittIdxFirstWriteSetsEarliestVersion(t *testing.T) {
	dir := t.TempDir()
	store, ctx := setupLittIdx(t, dir)
	require.Zero(t, store.EarliestVersion(), "an empty store has no history")

	addr := common.HexToAddress("0xc0de")
	topic := common.HexToHash("0xdead")
	const first = 5241
	for block := uint64(first); block < first+3; block++ {
		writeLitBlock(t, store, ctx, block, litReceipt(block, 0, addr, topic))
	}
	require.Equal(t, int64(first), store.EarliestVersion())
	require.NoError(t, store.Close())

	store, _ = setupLittIdx(t, dir)
	defer func() { _ = store.Close() }()
	require.Equal(t, int64(first), store.EarliestVersion())
	require.Equal(t, int64(first+2), store.LatestVersion())
}

func TestLittIdxPrune(t *testing.T) {
	dir := t.TempDir()
	store, ctx := setupLittIdx(t, dir)
	defer func() { _ = store.Close() }()

	addr := common.HexToAddress("0x6666")
	topic := common.HexToHash("0xeeee")
	for block := uint64(1); block <= 10; block++ {
		writeLitBlock(t, store, ctx, block, litReceipt(block, 0, addr, topic))
	}

	require.NoError(t, littidx.PruneLittIdx(store, 6))
	require.Equal(t, int64(6), store.EarliestVersion())

	// Pruned blocks are invisible (tag entries deleted, read floor enforced).
	for block := uint64(1); block <= 5; block++ {
		pruned, err := store.GetReceipt(ctx, litTxHash(block, 0))
		require.NoError(t, err)
		require.False(t, pruned.IsPresent(), "block %d should be pruned", block)
	}
	logs, err := store.FilterLogs(ctx, 1, 5, filters.FilterCriteria{Addresses: []common.Address{addr}}, nil)
	require.NoError(t, err)
	require.Empty(t, logs)

	// Retained blocks unaffected.
	for block := uint64(6); block <= 10; block++ {
		rcpt, err := store.GetReceipt(ctx, litTxHash(block, 0))
		require.NoError(t, err)
		require.Equal(t, block, rcpt.OrPanic("retained receipt").BlockNumber)
	}
	logs, err = store.FilterLogs(ctx, 1, 10, filters.FilterCriteria{Addresses: []common.Address{addr}}, nil)
	require.NoError(t, err)
	require.Len(t, logs, 5)
}

// TestLittIdxFilterLogsParallelOrder verifies the parallel block fan-out returns
// logs in strict (block, txIndex) order and yields identical results whether run
// sequentially (parallelism 1) or in parallel.
func TestLittIdxFilterLogsParallelOrder(t *testing.T) {
	addr := common.HexToAddress("0xfeed")
	topic := common.HexToHash("0x2222")
	const blocks, txPerBlock = 25, 3

	want := make([]string, 0, blocks*txPerBlock)
	for b := uint64(1); b <= blocks; b++ {
		for tx := uint32(0); tx < txPerBlock; tx++ {
			want = append(want, fmt.Sprintf("%d-%d", b, tx))
		}
	}

	for _, parallelism := range []int{1, 8} {
		store, ctx := setupLittIdxPar(t, t.TempDir(), parallelism)
		for b := uint64(1); b <= blocks; b++ {
			recs := make([]receipttypes.ReceiptRecord, 0, txPerBlock)
			for tx := uint32(0); tx < txPerBlock; tx++ {
				recs = append(recs, litReceipt(b, tx, addr, topic))
			}
			writeLitBlock(t, store, ctx, b, recs...)
		}

		logs, err := store.FilterLogs(ctx, 1, blocks,
			filters.FilterCriteria{Addresses: []common.Address{addr}}, nil)
		require.NoError(t, err)
		got := make([]string, len(logs))
		for i, lg := range logs {
			got[i] = fmt.Sprintf("%d-%d", lg.BlockNumber, lg.TxIndex)
		}
		require.Equal(t, want, got, "parallelism=%d should return logs in (block, txIndex) order", parallelism)
		require.NoError(t, store.Close())
	}
}

func TestLittIdxRefusesABlockThatRepeatsATxHash(t *testing.T) {
	store, ctx := setupLittIdxSync(t)
	addr := common.HexToAddress("0xabc")
	first := litReceipt(1, 0, addr)
	repeat := litReceipt(1, 1, addr)
	repeat.TxHash = first.TxHash
	repeat.Receipt.TxHashHex = first.TxHash.Hex()

	err := store.SetReceipts(ctx, []receipttypes.ReceiptRecord{first, repeat})
	require.ErrorContains(t, err, "duplicate key")
	require.Equal(t, int64(0), store.LatestVersion())
}
