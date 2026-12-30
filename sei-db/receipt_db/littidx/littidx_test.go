package littidx_test

import (
	"fmt"
	"math/big"
	"slices"
	"testing"
	"time"

	"github.com/sei-protocol/sei-chain/giga/apphash/receipthash"
	receiptdb "github.com/sei-protocol/sei-chain/sei-db/receipt_db"
	"github.com/sei-protocol/sei-chain/sei-tendermint/libs/utils"

	"github.com/ethereum/go-ethereum/common"
	ethtypes "github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/eth/filters"
	storetypes "github.com/sei-protocol/sei-chain/sei-cosmos/store/types"
	"github.com/sei-protocol/sei-chain/sei-cosmos/testutil"
	sdk "github.com/sei-protocol/sei-chain/sei-cosmos/types"
	dbconfig "github.com/sei-protocol/sei-chain/sei-db/config"
	"github.com/sei-protocol/sei-chain/sei-db/receipt_db/littidx"
	"github.com/sei-protocol/sei-chain/sei-db/receipt_db/logfilter"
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

	store, err := littidx.NewReceiptStore(cfg, 0)
	require.NoError(t, err)
	t.Cleanup(func() { _ = store.Close() })

	addr := common.HexToAddress("0xabc")
	receipt := litReceipt(t, 1, 0, addr, common.HexToHash("0xdead"))
	require.NoError(t, store.SetReceipts(ctx, 1, nil, []receipthash.HashableReceipt{receipt}))

	require.Equal(t, uint64(1), store.LatestVersion())
	got, err := store.GetReceipt(ctx, receipt.TxHash())
	require.NoError(t, err)
	stored := got.OrPanic("stored receipt")
	require.Equal(t, receipt.TxHash(), stored.Receipt.TxHash())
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

	store, err := littidx.NewReceiptStore(cfg, 0)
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

	receipts := []receipthash.HashableReceipt{litReceipt(t, 1, 0, addr, topic)}
	require.NoError(t, store.SetReceipts(ctx, 1, nil, receipts))

	err := store.SetReceipts(ctx, 3, nil, []receipthash.HashableReceipt{litReceipt(t, 3, 0, addr, topic)})
	require.ErrorContains(t, err, "skips block 2")
	require.Equal(t, uint64(1), store.LatestVersion(), "a refused write must not move the head")
}

// A block's first write establishes where the store's history begins, so it may land at any height.
func TestLittIdxFirstWriteMayStartAboveGenesis(t *testing.T) {
	store, ctx := setupLittIdxSync(t)
	addr := common.HexToAddress("0xabc")
	topic := common.HexToHash("0xdead")

	receipts := []receipthash.HashableReceipt{litReceipt(t, 5000, 0, addr, topic)}
	require.NoError(t, store.SetReceipts(ctx, 5000, nil, receipts))
	require.Equal(t, uint64(5000), store.LatestVersion())
}

// A block's receipts must arrive in one SetReceipts call. A second write of the block is refused, and the
// first write's receipts, hashes and stats stay as they were.
func TestLittIdxRefusesASecondWriteOfABlock(t *testing.T) {
	store, ctx := setupLittIdxSync(t)
	addr := common.HexToAddress("0xabc")
	topic := common.HexToHash("0xdead")
	first := litReceipt(t, 1, 0, addr, topic)
	require.NoError(t, store.SetReceipts(ctx, 1, nil, []receipthash.HashableReceipt{first}))

	err := store.SetReceipts(ctx, 1, nil, []receipthash.HashableReceipt{litReceipt(t, 1, 1, addr, topic)})
	require.ErrorContains(t, err, "receipt block 1 was already written")
	require.Equal(t, uint64(1), store.LatestVersion())

	hashes, err := store.GetBlockTxHashes(1)
	require.NoError(t, err)
	require.Equal(t, []common.Hash{first.TxHash()}, hashes.OrPanic("stored block"))
	found, err := store.GetBlockReceipts(1)
	require.NoError(t, err)
	records := found.OrPanic("stored block")
	require.Len(t, records, 1)
	require.Equal(t, indexLitBlock(t, 1, first), records)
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

	store, err := littidx.NewReceiptStore(cfg, 0)
	require.NoError(t, err)
	t.Cleanup(func() { _ = store.Close() })

	addr := common.HexToAddress("0xabc")
	const blocks = 8
	for block := uint64(1); block <= blocks; block++ {
		receipt := litReceipt(t, block, 0, addr, common.HexToHash("0xdead"))
		require.NoError(t, store.SetReceipts(ctx, block, nil, []receipthash.HashableReceipt{receipt}))
		// One queued block, the one being staged and the one whose index commit is in flight is as far
		// as the store may trail.
		require.GreaterOrEqual(t, store.LatestVersion()+3, block)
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

	store, err := littidx.NewReceiptStore(cfg, 0)
	require.NoError(t, err)
	addr := common.HexToAddress("0xabc")
	topic := common.HexToHash("0xbeef")
	const blocks = 40
	for block := uint64(1); block <= blocks; block++ {
		receipts := []receipthash.HashableReceipt{litReceipt(t, block, 0, addr, topic)}
		require.NoError(t, store.SetReceipts(ctx, block, nil, receipts))
	}
	require.Eventually(t, func() bool { return store.LatestVersion() == blocks },
		5*time.Second, time.Millisecond)
	require.NoError(t, store.Close())

	reopened, err := littidx.NewReceiptStore(cfg, 0)
	require.NoError(t, err)
	t.Cleanup(func() { _ = reopened.Close() })
	require.Equal(t, uint64(blocks), reopened.LatestVersion())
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
	store, err := littidx.NewReceiptStore(cfg, 0)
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

// litReceipt returns the receipt of transaction txIndex of block, with one log carrying the given address and topics.
func litReceipt(
	t *testing.T,
	block uint64,
	txIndex uint32,
	addr common.Address,
	topics ...common.Hash,
) receipthash.HashableReceipt {
	t.Helper()
	return litReceiptWithLogs(t, litTxHash(block, txIndex), litLog(t, addr, topics...))
}

// litReceiptWithLogs returns the receipt of a successful call by litSender with hash txHash, emitting logs.
func litReceiptWithLogs(t *testing.T, txHash common.Hash, logs ...receipthash.HashableLog) receipthash.HashableReceipt {
	t.Helper()
	receipt, err := receipthash.NewHashableReceipt(true, txHash, 21000, 0, litSender,
		utils.Some(common.HexToAddress("0xc0")), utils.None[common.Address](), big.NewInt(1), logs)
	require.NoError(t, err)
	return receipt
}

// litLog returns a log emitted by addr with the given topics.
func litLog(t *testing.T, addr common.Address, topics ...common.Hash) receipthash.HashableLog {
	t.Helper()
	log, err := receipthash.NewHashableLog(addr, topics, []byte{0xde, 0xad})
	require.NoError(t, err)
	return log
}

// indexLitBlock returns receipts as the store reads them back once written as block.
func indexLitBlock(t *testing.T, block uint64, receipts ...receipthash.HashableReceipt) []receipthash.IndexedReceipt {
	t.Helper()
	indexed, err := receipthash.NewIndexedReceipts(block, receipts)
	require.NoError(t, err)
	return indexed
}

// writeLitBlock writes receipts as block and waits until the last one's logs are queryable.
func writeLitBlock(
	t *testing.T,
	store receiptdb.GigaReceiptStore,
	ctx sdk.Context,
	block uint64,
	receipts ...receipthash.HashableReceipt,
) {
	t.Helper()
	require.NoError(t, store.SetReceipts(ctx, block, nil, receipts))
	if len(receipts) == 0 {
		return
	}
	// A write puts its bodies in LittDB before it commits its log index, so a readable receipt does not
	// mean a queryable one. Waiting for the last receipt's log covers both stages.
	last := receipts[len(receipts)-1].TxHash()
	require.Eventually(t, func() bool {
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
	writeLitBlock(t, store, ctx, 1, litReceipt(t, 1, 0, addr, topic), litReceipt(t, 1, 1, addr, topic))
	writeLitBlock(t, store, ctx, 2, litReceipt(t, 2, 0, addr, topic))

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
	require.Equal(t, uint64(2), store.LatestVersion())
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

	store, err := littidx.NewReceiptStore(cfg, 0)
	require.NoError(t, err)
	t.Cleanup(func() { _ = store.Close() })

	addr := common.HexToAddress("0xabcd")
	topic := common.HexToHash("0x1111")
	receipts := []receipthash.HashableReceipt{litReceipt(t, 1, 0, addr, topic), litReceipt(t, 1, 1, addr, topic)}
	writeLitBlock(t, store, ctx, 1, receipts...)
	want := indexLitBlock(t, 1, receipts...)

	for _, receipt := range want {
		got, err := store.GetReceipt(ctx, receipt.Receipt.TxHash())
		require.NoError(t, err)
		require.Equal(t, receipt, got.OrPanic("stored receipt"))
	}

	hashes, err := store.GetBlockTxHashes(1)
	require.NoError(t, err)
	require.Equal(t, []common.Hash{receipts[0].TxHash(), receipts[1].TxHash()}, hashes.OrPanic("stored block"))

	found, err := store.GetBlockReceipts(1)
	require.NoError(t, err)
	require.Equal(t, want, found.OrPanic("stored block"))

	unfiltered, err := store.FilterLogs(ctx, 1, 1, filters.FilterCriteria{}, nil)
	require.NoError(t, err)
	require.Len(t, unfiltered, len(receipts))
	for i, receipt := range receipts {
		require.Equal(t, receipt.TxHash(), unfiltered[i].TxHash)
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
		litReceipt(t, 1, 0, addr1, transfer, alice), litReceipt(t, 1, 1, addr1, transfer, bob))
	writeLitBlock(t, store, ctx, 2, litReceipt(t, 2, 0, addr2, approve, alice))
	writeLitBlock(t, store, ctx, 3, litReceipt(t, 3, 0, addr1, approve, bob))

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

// A query matching few logs across large receipts stays far below the result ceilings, so the
// scan ceiling is the only thing that bounds the receipt bytes it decodes to find them.
func TestLittIdxFilterLogsScanLimit(t *testing.T) {
	store, ctx := setupLittIdx(t, t.TempDir())
	defer func() { _ = store.Close() }()

	matched := common.HexToAddress("0x4444444444444444444444444444444444444444")
	unmatched := common.HexToAddress("0x5555555555555555555555555555555555555555")
	topic := common.HexToHash("0x1111aa")
	// One receipt per block, holding a single matching log among many that do not match.
	for block := uint64(1); block <= 4; block++ {
		logs := []receipthash.HashableLog{litLog(t, matched, topic)}
		for range 200 {
			logs = append(logs, litLog(t, unmatched, topic))
		}
		writeLitBlock(t, store, ctx, block, litReceiptWithLogs(t, litTxHash(block, 0), logs...))
	}
	crit := filters.FilterCriteria{Addresses: []common.Address{matched}}

	// The result ceilings do not bind: four matched logs is far below them.
	logs, err := store.FilterLogs(ctx, 1, 4, crit, logfilter.NewLogBudget(10_000, logfilter.DefaultMaxLogBytes, 0))
	require.NoError(t, err)
	require.Len(t, logs, 4)

	// A scan ceiling below the receipts the same query reads refuses it.
	_, err = store.FilterLogs(ctx, 1, 4, crit, logfilter.NewLogBudget(10_000, logfilter.DefaultMaxLogBytes, 1024))
	require.ErrorIs(t, err, logfilter.ErrTooManyScannedBytes)
}

// TestLittIdxFilterLogsScanLimitSkipsReceiptsWithoutLogs: an unfiltered query does not charge
// receipts whose logs bloom is empty.
func TestLittIdxFilterLogsScanLimitSkipsReceiptsWithoutLogs(t *testing.T) {
	store, ctx := setupLittIdx(t, t.TempDir())
	defer func() { _ = store.Close() }()

	addr := common.HexToAddress("0x4444444444444444444444444444444444444444")
	topic := common.HexToHash("0x1111aa")
	for block := uint64(1); block <= 4; block++ {
		receipts := make([]receipthash.HashableReceipt, 0, 51)
		for txIndex := uint32(0); txIndex < 50; txIndex++ {
			receipts = append(receipts, litReceiptWithLogs(t, litTxHash(block, txIndex)))
		}
		receipts = append(receipts, litReceipt(t, block, 50, addr, topic))
		writeLitBlock(t, store, ctx, block, receipts...)
	}

	// Four log-bearing receipts fit in 4 KiB; the logless ones would not.
	logs, err := store.FilterLogs(ctx, 1, 4, filters.FilterCriteria{}, logfilter.NewLogBudget(10_000, logfilter.DefaultMaxLogBytes, 4*1024))
	require.NoError(t, err)
	require.Len(t, logs, 4)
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
			litReceipt(t, block, 0, addr, topic),
			litReceipt(t, block, 1, addr, topic),
		)
	}
	crit := filters.FilterCriteria{Addresses: []common.Address{addr}}

	// Exactly at the limit: no error, all logs returned.
	logs, err := store.FilterLogs(ctx, 1, 3, crit, logfilter.NewLogBudget(6, 0, 0))
	require.NoError(t, err)
	require.Len(t, logs, 6)

	// Over the limit: ErrTooManyLogs.
	_, err = store.FilterLogs(ctx, 1, 3, crit, logfilter.NewLogBudget(5, 0, 0))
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
	log := litLog(t, addr, topic)
	writeLitBlock(t, store, ctx, 7, litReceiptWithLogs(t, litTxHash(7, 0), log, log, log))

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
	log := litLog(t, addr, topic)
	// tx0: 2 logs, tx1: 1 log, tx2: 3 logs -> contiguous block-wide indices 0..5.
	writeLitBlock(t, store, ctx, 8,
		litReceiptWithLogs(t, litTxHash(8, 0), log, log),
		litReceiptWithLogs(t, litTxHash(8, 1), log),
		litReceiptWithLogs(t, litTxHash(8, 2), log, log, log))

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
		writeLitBlock(t, store, ctx, block, litReceipt(t, block, 0, addr, topic))
	}
	require.NoError(t, store.Close())

	store, ctx = setupLittIdx(t, dir)
	defer func() { _ = store.Close() }()
	require.Equal(t, uint64(5), store.LatestVersion())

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
		writeLitBlock(t, store, ctx, block, litReceipt(t, block, 0, addr, topic))
	}
	require.Equal(t, uint64(first), store.EarliestVersion())
	require.NoError(t, store.Close())

	store, _ = setupLittIdx(t, dir)
	defer func() { _ = store.Close() }()
	require.Equal(t, uint64(first), store.EarliestVersion())
	require.Equal(t, uint64(first+2), store.LatestVersion())
}

func TestLittIdxPrune(t *testing.T) {
	dir := t.TempDir()
	store, ctx := setupLittIdx(t, dir)
	defer func() { _ = store.Close() }()

	addr := common.HexToAddress("0x6666")
	topic := common.HexToHash("0xeeee")
	for block := uint64(1); block <= 10; block++ {
		writeLitBlock(t, store, ctx, block, litReceipt(t, block, 0, addr, topic))
	}

	require.NoError(t, littidx.PruneLittIdx(store, 6))
	require.Equal(t, uint64(6), store.EarliestVersion())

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
			recs := make([]receipthash.HashableReceipt, 0, txPerBlock)
			for tx := uint32(0); tx < txPerBlock; tx++ {
				recs = append(recs, litReceipt(t, b, tx, addr, topic))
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
	first := litReceipt(t, 1, 0, addr)
	repeat := litReceiptWithLogs(t, first.TxHash())

	err := store.SetReceipts(ctx, 1, nil, []receipthash.HashableReceipt{first, repeat})
	require.ErrorContains(t, err, "duplicate key")
	require.Equal(t, uint64(0), store.LatestVersion())
}
